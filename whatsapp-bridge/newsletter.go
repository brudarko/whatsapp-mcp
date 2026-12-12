package main

// WhatsApp channels (newsletters).
//
// Channel posts are not delivered like chat messages: a linked device only
// sees them when it asks the server, and they are not end-to-end encrypted.
// The bridge therefore does not store them in messages.db; these endpoints
// fetch them live through whatsmeow:
//
//	GET  /api/newsletters                 channels this account follows or runs
//	GET  /api/newsletters/messages        recent posts of one channel
//	POST /api/newsletters/send            post text or media to a channel you admin
//
// Posting uses UploadNewsletter (plain, unencrypted upload) and passes the
// upload handle to SendMessage, as whatsmeow requires for channel media.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const (
	defaultNewsletterMessageCount = 20
	maxNewsletterMessageCount     = 100
	newsletterRequestTimeout      = 30 * time.Second
)

// NewsletterSummary is one channel as returned by GET /api/newsletters.
type NewsletterSummary struct {
	JID             string `json:"jid"`
	Name            string `json:"name"`
	Description     string `json:"description,omitempty"`
	Role            string `json:"role,omitempty"`
	CanPost         bool   `json:"can_post"`
	SubscriberCount int    `json:"subscriber_count"`
	InviteLink      string `json:"invite_link,omitempty"`
	Verified        bool   `json:"verified"`
	Muted           bool   `json:"muted"`
}

// NewsletterPost is one channel post as returned by GET /api/newsletters/messages.
type NewsletterPost struct {
	ServerID       int                  `json:"server_id"`
	MessageID      string               `json:"message_id"`
	Timestamp      time.Time            `json:"timestamp"`
	Type           string               `json:"type"`
	MediaType      string               `json:"media_type,omitempty"`
	Filename       string               `json:"filename,omitempty"`
	Text           string               `json:"text"`
	Views          int                  `json:"views"`
	ReactionsTotal int                  `json:"reactions_total"`
	TopReactions   []NewsletterReaction `json:"top_reactions,omitempty"`
}

// NewsletterReaction is one emoji and how many people used it.
type NewsletterReaction struct {
	Emoji string `json:"emoji"`
	Count int    `json:"count"`
}

const maxTopReactions = 5

// protoKindSuffix strips "Message"/"MessageV2" from proto field names.
var protoKindSuffix = regexp.MustCompile(`Message(V\d+)?$`)

// topReactions keeps the few most used emojis: big channels carry hundreds of
// distinct reactions per post, which would flood a client's context.
func topReactions(counts map[string]int) (int, []NewsletterReaction) {
	total := 0
	list := make([]NewsletterReaction, 0, len(counts))
	for emoji, n := range counts {
		total += n
		list = append(list, NewsletterReaction{Emoji: emoji, Count: n})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Count != list[j].Count {
			return list[i].Count > list[j].Count
		}
		return list[i].Emoji < list[j].Emoji
	})
	if len(list) > maxTopReactions {
		list = list[:maxTopReactions]
	}
	return total, list
}

// NewsletterSendRequest is the JSON body accepted by POST /api/newsletters/send.
type NewsletterSendRequest struct {
	JID       string `json:"jid"`
	Message   string `json:"message"`
	MediaPath string `json:"media_path,omitempty"`
}

func newsletterCanPost(role types.NewsletterRole) bool {
	return role == types.NewsletterRoleAdmin || role == types.NewsletterRoleOwner
}

func summarizeNewsletter(meta *types.NewsletterMetadata) NewsletterSummary {
	s := NewsletterSummary{
		JID:             meta.ID.String(),
		Name:            meta.ThreadMeta.Name.Text,
		Description:     meta.ThreadMeta.Description.Text,
		SubscriberCount: meta.ThreadMeta.SubscriberCount,
		Verified:        meta.ThreadMeta.VerificationState == types.NewsletterVerificationStateVerified,
	}
	if meta.ThreadMeta.InviteCode != "" {
		s.InviteLink = "https://whatsapp.com/channel/" + meta.ThreadMeta.InviteCode
	}
	if meta.ViewerMeta != nil {
		s.Role = string(meta.ViewerMeta.Role)
		s.CanPost = newsletterCanPost(meta.ViewerMeta.Role)
		s.Muted = meta.ViewerMeta.Mute == types.NewsletterMuteOn
	}
	return s
}

// newsletterMediaType names the media a channel post carries, if any.
func newsletterMediaType(msg *waProto.Message) (string, string) {
	if msg == nil {
		return "", ""
	}
	switch {
	case msg.GetImageMessage() != nil:
		return "image", ""
	case msg.GetVideoMessage() != nil:
		return "video", ""
	case msg.GetAudioMessage() != nil:
		return "audio", ""
	case msg.GetDocumentMessage() != nil:
		return "document", msg.GetDocumentMessage().GetFileName()
	case msg.GetStickerMessage() != nil:
		return "sticker", ""
	case msg.GetPtvMessage() != nil:
		return "video_note", ""
	case msg.GetPollCreationMessage() != nil, msg.GetPollCreationMessageV2() != nil, msg.GetPollCreationMessageV3() != nil:
		return "poll", ""
	}
	// Anything else (polls, events, wrapped messages): name the populated
	// proto field so the caller still learns what kind of post it is.
	kind := ""
	msg.ProtoReflect().Range(func(fd protoreflect.FieldDescriptor, _ protoreflect.Value) bool {
		if fd.Kind() == protoreflect.MessageKind && fd.Name() != "messageContextInfo" && fd.Name() != "extendedTextMessage" {
			kind = protoKindSuffix.ReplaceAllString(string(fd.Name()), "")
			return false
		}
		return true
	})
	return kind, ""
}

func summarizeNewsletterPost(m *types.NewsletterMessage) NewsletterPost {
	mediaType, filename := newsletterMediaType(m.Message)
	text := ""
	if m.Message != nil {
		text = extractTextContent(m.Message)
		if text == "" {
			// Polls and other types extractTextContent does not cover still
			// deserve a hint rather than an empty post.
			if poll := m.Message.GetPollCreationMessageV3(); poll != nil {
				text = poll.GetName()
			}
		}
	}
	total, top := topReactions(m.ReactionCounts)
	return NewsletterPost{
		ServerID:       int(m.MessageServerID),
		MessageID:      m.MessageID,
		Timestamp:      m.Timestamp,
		Type:           m.Type,
		MediaType:      mediaType,
		Filename:       filename,
		Text:           text,
		Views:          m.ViewsCount,
		ReactionsTotal: total,
		TopReactions:   top,
	}
}

func clampNewsletterCount(n int) int {
	switch {
	case n <= 0:
		return defaultNewsletterMessageCount
	case n > maxNewsletterMessageCount:
		return maxNewsletterMessageCount
	default:
		return n
	}
}

// parseNewsletterJID accepts a full channel JID (123@newsletter) or just its
// numeric part, and rejects anything that is not a channel.
func parseNewsletterJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.EmptyJID, errors.New("jid is required")
	}
	if !strings.Contains(raw, "@") {
		raw += "@" + types.NewsletterServer
	}
	jid, err := types.ParseJID(raw)
	if err != nil {
		return types.EmptyJID, fmt.Errorf("invalid jid: %w", err)
	}
	if jid.Server != types.NewsletterServer {
		return types.EmptyJID, fmt.Errorf("%s is not a channel JID (expected ...@%s)", raw, types.NewsletterServer)
	}
	return jid, nil
}

func writeNewsletterJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeNewsletterError(w http.ResponseWriter, status int, msg string) {
	writeNewsletterJSON(w, status, map[string]any{"success": false, "message": msg})
}

// buildNewsletterMediaMessage builds the proto for a channel media post.
// Channel media is unencrypted, so there is no MediaKey or FileEncSHA256.
func buildNewsletterMediaMessage(mediaPath, caption string, upload whatsmeow.UploadResponse) (*waProto.Message, error) {
	mediaType, mimeType, _ := classifyMediaPath(mediaPath)
	switch mediaType {
	case whatsmeow.MediaImage:
		return &waProto.Message{ImageMessage: &waProto.ImageMessage{
			Caption:    proto.String(caption),
			Mimetype:   proto.String(mimeType),
			URL:        proto.String(upload.URL),
			DirectPath: proto.String(upload.DirectPath),
			FileSHA256: upload.FileSHA256,
			FileLength: proto.Uint64(upload.FileLength),
		}}, nil
	case whatsmeow.MediaVideo:
		return &waProto.Message{VideoMessage: &waProto.VideoMessage{
			Caption:    proto.String(caption),
			Mimetype:   proto.String(mimeType),
			URL:        proto.String(upload.URL),
			DirectPath: proto.String(upload.DirectPath),
			FileSHA256: upload.FileSHA256,
			FileLength: proto.Uint64(upload.FileLength),
		}}, nil
	case whatsmeow.MediaDocument:
		name := outboundFileName(mediaPath)
		return &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
			Title:      proto.String(name),
			FileName:   proto.String(name),
			Caption:    proto.String(caption),
			Mimetype:   proto.String(mimeType),
			URL:        proto.String(upload.URL),
			DirectPath: proto.String(upload.DirectPath),
			FileSHA256: upload.FileSHA256,
			FileLength: proto.Uint64(upload.FileLength),
		}}, nil
	default:
		return nil, fmt.Errorf("media type of %s cannot be posted to a channel (use an image, video or document)", outboundFileName(mediaPath))
	}
}

func registerNewsletterEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, allowedMediaRoots []string) {
	registerNewsletterExtraEndpoints(mux, auth, client, allowedMediaRoots)

	mux.HandleFunc("/api/newsletters", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !client.IsConnected() {
			writeNewsletterError(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		defer cancel()
		metas, err := client.GetSubscribedNewsletters(ctx)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Failed to list channels: %v", err))
			return
		}
		channels := make([]NewsletterSummary, 0, len(metas))
		for _, meta := range metas {
			if meta != nil {
				channels = append(channels, summarizeNewsletter(meta))
			}
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "channels": channels})
	}))

	mux.HandleFunc("/api/newsletters/messages", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		jid, err := parseNewsletterJID(r.URL.Query().Get("jid"))
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		count, _ := strconv.Atoi(r.URL.Query().Get("count"))
		before, _ := strconv.Atoi(r.URL.Query().Get("before"))
		if !client.IsConnected() {
			writeNewsletterError(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		defer cancel()
		msgs, err := client.GetNewsletterMessages(ctx, jid, &whatsmeow.GetNewsletterMessagesParams{
			Count:  clampNewsletterCount(count),
			Before: types.MessageServerID(before),
		})
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Failed to read channel: %v", err))
			return
		}
		// whatsmeow returns oldest first; callers want the latest post first.
		posts := make([]NewsletterPost, 0, len(msgs))
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i] != nil {
				posts = append(posts, summarizeNewsletterPost(msgs[i]))
			}
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "jid": jid.String(), "messages": posts})
	}))

	mux.HandleFunc("/api/newsletters/send", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req NewsletterSendRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeNewsletterError(w, http.StatusBadRequest, "Invalid request format")
			return
		}
		jid, err := parseNewsletterJID(req.JID)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		if strings.TrimSpace(req.Message) == "" && req.MediaPath == "" {
			writeNewsletterError(w, http.StatusBadRequest, "message or media_path is required")
			return
		}
		if !client.IsConnected() {
			writeNewsletterError(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		defer cancel()

		// Fail with a clear reason instead of a server error when the account
		// only follows the channel.
		meta, err := client.GetNewsletterInfo(ctx, jid)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Failed to load channel: %v", err))
			return
		}
		if meta.ViewerMeta == nil || !newsletterCanPost(meta.ViewerMeta.Role) {
			writeNewsletterError(w, http.StatusForbidden, "This account is not an admin of the channel, so it cannot post there")
			return
		}

		fmt.Printf("→ /api/newsletters/send jid=%q message_len=%d has_media=%v\n", jid.String(), len(req.Message), req.MediaPath != "")

		var msg *waProto.Message
		var extra []whatsmeow.SendRequestExtra
		if req.MediaPath != "" {
			canonical, mpErr := validateMediaPath(req.MediaPath, allowedMediaRoots)
			if mpErr != nil {
				writeNewsletterError(w, http.StatusForbidden, fmt.Sprintf("media_path rejected: %v", mpErr))
				return
			}
			data, readErr := os.ReadFile(canonical)
			if readErr != nil {
				writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Error reading media file: %v", readErr))
				return
			}
			mediaType, _, _ := classifyMediaPath(canonical)
			upload, upErr := client.UploadNewsletter(ctx, data, mediaType)
			if upErr != nil {
				writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error uploading media: %v", upErr))
				return
			}
			msg, err = buildNewsletterMediaMessage(canonical, req.Message, upload)
			if err != nil {
				writeNewsletterError(w, http.StatusBadRequest, err.Error())
				return
			}
			extra = append(extra, whatsmeow.SendRequestExtra{MediaHandle: upload.Handle})
		} else {
			msg = &waProto.Message{Conversation: proto.String(req.Message)}
		}

		resp, err := client.SendMessage(ctx, jid, msg, extra...)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error posting to channel: %v", err))
			return
		}
		fmt.Printf("← /api/newsletters/send ok id=%s server_id=%d\n", resp.ID, resp.ServerID)
		writeNewsletterJSON(w, http.StatusOK, map[string]any{
			"success":    true,
			"message":    "Posted to channel " + summarizeNewsletter(meta).Name,
			"message_id": resp.ID,
			"server_id":  int(resp.ServerID),
			"timestamp":  resp.Timestamp,
		})
	}))
}

// newsletterDownloadable picks the downloadable media of a channel post and
// the extension its file should get.
func newsletterDownloadable(msg *waProto.Message) (whatsmeow.DownloadableMessage, string, string, string) {
	extFor := func(mimetype, fallback string) string {
		if exts, _ := mime.ExtensionsByType(strings.Split(mimetype, ";")[0]); len(exts) > 0 {
			return exts[len(exts)-1]
		}
		return fallback
	}
	switch {
	case msg.GetImageMessage() != nil:
		m := msg.GetImageMessage()
		return m, "image", extFor(m.GetMimetype(), ".jpg"), ""
	case msg.GetVideoMessage() != nil:
		m := msg.GetVideoMessage()
		return m, "video", extFor(m.GetMimetype(), ".mp4"), ""
	case msg.GetAudioMessage() != nil:
		m := msg.GetAudioMessage()
		return m, "audio", extFor(m.GetMimetype(), ".ogg"), ""
	case msg.GetDocumentMessage() != nil:
		m := msg.GetDocumentMessage()
		ext := strings.ToLower(filepath.Ext(m.GetFileName()))
		if ext == "" {
			ext = extFor(m.GetMimetype(), "")
		}
		return m, "document", ext, m.GetFileName()
	case msg.GetStickerMessage() != nil:
		m := msg.GetStickerMessage()
		return m, "sticker", ".webp", ""
	}
	return nil, "", "", ""
}

// fetchNewsletterPost loads one channel post by server ID.
func fetchNewsletterPost(ctx context.Context, client *whatsmeow.Client, jid types.JID, serverID int) (*types.NewsletterMessage, error) {
	msgs, err := client.GetNewsletterMessages(ctx, jid, &whatsmeow.GetNewsletterMessagesParams{
		Count:  1,
		Before: types.MessageServerID(serverID + 1),
	})
	if err != nil {
		return nil, err
	}
	for _, m := range msgs {
		if m != nil && int(m.MessageServerID) == serverID {
			return m, nil
		}
	}
	return nil, fmt.Errorf("post %d not found in channel", serverID)
}

func requireNewsletterAdmin(ctx context.Context, w http.ResponseWriter, client *whatsmeow.Client, jid types.JID) (*types.NewsletterMetadata, bool) {
	meta, err := client.GetNewsletterInfo(ctx, jid)
	if err != nil {
		writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Failed to load channel: %v", err))
		return nil, false
	}
	if meta.ViewerMeta == nil || !newsletterCanPost(meta.ViewerMeta.Role) {
		writeNewsletterError(w, http.StatusForbidden, "This account is not an admin of the channel")
		return nil, false
	}
	return meta, true
}

func registerNewsletterExtraEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, allowedMediaRoots []string) {
	type postRef struct {
		JID       string `json:"jid"`
		ServerID  int    `json:"server_id"`
		MessageID string `json:"message_id"`
		Reaction  string `json:"reaction"`
		Message   string `json:"message"`
	}
	begin := func(w http.ResponseWriter, r *http.Request, req *postRef) (types.JID, context.Context, context.CancelFunc, bool) {
		if !decodeJSON(w, r, req) || !requireConnected(w, client) {
			return types.EmptyJID, nil, nil, false
		}
		jid, err := parseNewsletterJID(req.JID)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return types.EmptyJID, nil, nil, false
		}
		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		return jid, ctx, cancel, true
	}

	mux.HandleFunc("/api/newsletters/react", auth(func(w http.ResponseWriter, r *http.Request) {
		var req postRef
		jid, ctx, cancel, ok := begin(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		if req.ServerID <= 0 {
			writeNewsletterError(w, http.StatusBadRequest, "server_id is required")
			return
		}
		if err := client.NewsletterSendReaction(ctx, jid, types.MessageServerID(req.ServerID), req.Reaction, ""); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error reacting: %v", err))
			return
		}
		msg := "Reacted " + req.Reaction
		if req.Reaction == "" {
			msg = "Reaction removed"
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "message": msg})
	}))

	mux.HandleFunc("/api/newsletters/media", auth(func(w http.ResponseWriter, r *http.Request) {
		var req postRef
		jid, ctx, cancel, ok := begin(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		if req.ServerID <= 0 {
			writeNewsletterError(w, http.StatusBadRequest, "server_id is required")
			return
		}
		post, err := fetchNewsletterPost(ctx, client, jid, req.ServerID)
		if err != nil {
			writeNewsletterError(w, http.StatusNotFound, err.Error())
			return
		}
		dl, mediaType, ext, origName := newsletterDownloadable(post.Message)
		if dl == nil {
			writeNewsletterError(w, http.StatusBadRequest, "This post has no downloadable media")
			return
		}
		chatDir, _, _, err := mediaDownloadStorePaths(jid.String(), mediaType, fmt.Sprintf("nl%d", req.ServerID), post.Timestamp)
		if err != nil {
			writeNewsletterError(w, http.StatusInternalServerError, err.Error())
			return
		}
		localPath := filepath.Join(chatDir, fmt.Sprintf("newsletter_%d_%s%s", req.ServerID, mediaType, ext))
		if _, statErr := os.Stat(localPath); statErr != nil {
			data, err := client.Download(ctx, dl)
			if err != nil {
				writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error downloading media: %v", err))
				return
			}
			if err := ensureOwnerOnlyDirectory(chatDir); err != nil {
				writeNewsletterError(w, http.StatusInternalServerError, err.Error())
				return
			}
			if err := os.WriteFile(localPath, data, 0o600); err != nil {
				writeNewsletterError(w, http.StatusInternalServerError, err.Error())
				return
			}
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{
			"success":    true,
			"path":       localPath,
			"media_type": mediaType,
			"filename":   origName,
			"caption":    extractTextContent(post.Message),
		})
	}))

	mux.HandleFunc("/api/newsletters/edit", auth(func(w http.ResponseWriter, r *http.Request) {
		var req postRef
		jid, ctx, cancel, ok := begin(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		if req.MessageID == "" || strings.TrimSpace(req.Message) == "" {
			writeNewsletterError(w, http.StatusBadRequest, "message_id and message are required")
			return
		}
		if _, ok := requireNewsletterAdmin(ctx, w, client, jid); !ok {
			return
		}
		edit := client.BuildEdit(jid, req.MessageID, &waProto.Message{Conversation: proto.String(req.Message)})
		if _, err := client.SendMessage(ctx, jid, edit); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error editing post: %v", err))
			return
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Post edited"})
	}))

	mux.HandleFunc("/api/newsletters/delete", auth(func(w http.ResponseWriter, r *http.Request) {
		var req postRef
		jid, ctx, cancel, ok := begin(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		if req.MessageID == "" {
			writeNewsletterError(w, http.StatusBadRequest, "message_id is required")
			return
		}
		if _, ok := requireNewsletterAdmin(ctx, w, client, jid); !ok {
			return
		}
		if _, err := client.SendMessage(ctx, jid, client.BuildRevoke(jid, types.EmptyJID, req.MessageID)); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error deleting post: %v", err))
			return
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Post deleted"})
	}))

	mux.HandleFunc("/api/newsletters/follow", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Channel string `json:"channel"`
			Follow  bool   `json:"follow"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		defer cancel()
		var meta *types.NewsletterMetadata
		var err error
		if code, isLink := newsletterInviteCode(req.Channel); isLink {
			meta, err = client.GetNewsletterInfoWithInvite(ctx, code)
		} else {
			var jid types.JID
			if jid, err = parseNewsletterJID(req.Channel); err == nil {
				meta, err = client.GetNewsletterInfo(ctx, jid)
			}
		}
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Channel not found: %v", err))
			return
		}
		if req.Follow {
			err = client.FollowNewsletter(ctx, meta.ID)
		} else {
			err = client.UnfollowNewsletter(ctx, meta.ID)
		}
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error updating subscription: %v", err))
			return
		}
		verb := "Following"
		if !req.Follow {
			verb = "Unfollowed"
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "message": verb + " " + meta.ThreadMeta.Name.Text, "channel": summarizeNewsletter(meta)})
	}))

	mux.HandleFunc("/api/newsletters/create", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			PicturePath string `json:"picture_path"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if strings.TrimSpace(req.Name) == "" {
			writeNewsletterError(w, http.StatusBadRequest, "name is required")
			return
		}
		params := whatsmeow.CreateNewsletterParams{Name: strings.TrimSpace(req.Name), Description: req.Description}
		if req.PicturePath != "" {
			path, err := validateMediaPath(req.PicturePath, allowedMediaRoots)
			if err != nil {
				writeNewsletterError(w, http.StatusForbidden, fmt.Sprintf("picture_path rejected: %v", err))
				return
			}
			if params.Picture, err = os.ReadFile(path); err != nil {
				writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Error reading picture: %v", err))
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), newsletterRequestTimeout)
		defer cancel()
		meta, err := client.CreateNewsletter(ctx, params)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error creating channel: %v", err))
			return
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{"success": true, "message": "Channel created", "channel": summarizeNewsletter(meta)})
	}))
}

// newsletterInviteCode extracts the code from a channel link
// (https://whatsapp.com/channel/CODE).
func newsletterInviteCode(s string) (string, bool) {
	s = strings.TrimSpace(s)
	const marker = "whatsapp.com/channel/"
	i := strings.Index(s, marker)
	if i < 0 {
		return "", false
	}
	code := strings.Trim(strings.SplitN(s[i+len(marker):], "?", 2)[0], "/")
	return code, code != ""
}
