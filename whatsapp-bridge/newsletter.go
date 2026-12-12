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
	"net/http"
	"os"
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
