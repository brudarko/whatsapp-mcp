package main

// Actions on existing messages and richer message types.
//
//	POST /api/messages/delete    delete for everyone (revoke) or only for me
//	POST /api/messages/edit      edit the text of a message this account sent
//	POST /api/messages/forward   forward a stored message to another chat
//	POST /api/messages/pin       pin / unpin a message for everyone in the chat
//	POST /api/messages/star      star / unstar a message (synced app state)
//	POST /api/send/location      send a location pin
//	POST /api/send/contact       send a contact card (vCard)
//	POST /api/send/sticker       send a WebP sticker
//	POST /api/polls/create       create a poll
//	POST /api/polls/vote         vote in a poll
//	GET  /api/polls/results      tally of a poll's votes
//
// Polls: votes arrive end-to-end encrypted with a key derived from the poll's
// message secret, which whatsmeow keeps for every poll it sees. The bridge
// records each poll's options in `polls` and each decrypted vote in
// `poll_votes`, so results are available for polls seen while it runs.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const actionRequestTimeout = 45 * time.Second

// sendOption adjusts an outgoing message after sendWhatsAppMessage builds it.
type sendOption func(*waProto.Message)

// withForwarded marks a message as forwarded, the way WhatsApp clients do.
func withForwarded() sendOption {
	return func(msg *waProto.Message) { markForwarded(msg) }
}

func markForwarded(msg *waProto.Message) {
	ctx := func(existing *waProto.ContextInfo) *waProto.ContextInfo {
		if existing == nil {
			existing = &waProto.ContextInfo{}
		}
		existing.IsForwarded = proto.Bool(true)
		existing.ForwardingScore = proto.Uint32(1)
		return existing
	}
	switch {
	case msg.Conversation != nil:
		msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{Text: msg.Conversation, ContextInfo: ctx(nil)}
		msg.Conversation = nil
	case msg.ExtendedTextMessage != nil:
		msg.ExtendedTextMessage.ContextInfo = ctx(msg.ExtendedTextMessage.ContextInfo)
	case msg.ImageMessage != nil:
		msg.ImageMessage.ContextInfo = ctx(msg.ImageMessage.ContextInfo)
	case msg.VideoMessage != nil:
		msg.VideoMessage.ContextInfo = ctx(msg.VideoMessage.ContextInfo)
	case msg.AudioMessage != nil:
		msg.AudioMessage.ContextInfo = ctx(msg.AudioMessage.ContextInfo)
	case msg.DocumentMessage != nil:
		msg.DocumentMessage.ContextInfo = ctx(msg.DocumentMessage.ContextInfo)
	}
}

// ---------------------------------------------------------------- storage

func ensurePollSchema(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS polls (
			message_id TEXT,
			chat_jid TEXT,
			raw_chat_jid TEXT,
			raw_sender_jid TEXT,
			is_from_me BOOLEAN,
			question TEXT,
			options_json TEXT,
			selectable_count INTEGER,
			created_at TIMESTAMP,
			PRIMARY KEY (message_id, chat_jid)
		);
		CREATE TABLE IF NOT EXISTS poll_votes (
			poll_message_id TEXT,
			chat_jid TEXT,
			voter TEXT,
			options_json TEXT,
			voted_at TIMESTAMP,
			PRIMARY KEY (poll_message_id, chat_jid, voter)
		);`)
	return err
}

// storedMessageRef is what the actions need to address an existing message.
type storedMessageRef struct {
	ID        string
	ChatJID   string
	Sender    string
	Content   string
	MediaType string
	Filename  string
	IsFromMe  bool
	Timestamp time.Time
	Deleted   bool
}

func (store *MessageStore) GetMessageRef(id, chatJID string) (*storedMessageRef, error) {
	ref := &storedMessageRef{ID: id, ChatJID: chatJID}
	var sender, content, mediaType, filename sql.NullString
	var deletedAt sql.NullTime
	err := store.db.QueryRow(
		`SELECT sender, content, media_type, filename, is_from_me, timestamp, deleted_at
		 FROM messages WHERE id = ? AND chat_jid = ?`, id, chatJID,
	).Scan(&sender, &content, &mediaType, &filename, &ref.IsFromMe, &ref.Timestamp, &deletedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("message %s not found in %s (use list_messages to get its id and chat_jid)", id, chatJID)
	}
	if err != nil {
		return nil, err
	}
	ref.Sender, ref.Content, ref.MediaType, ref.Filename = sender.String, content.String, mediaType.String, filename.String
	ref.Deleted = deletedAt.Valid
	return ref, nil
}

func (store *MessageStore) UpdateMessageContent(id, chatJID, content string) error {
	_, err := store.db.Exec(`UPDATE messages SET content = ? WHERE id = ? AND chat_jid = ?`, content, id, chatJID)
	return err
}

type storedPoll struct {
	MessageID       string
	ChatJID         string
	RawChatJID      string
	RawSenderJID    string
	IsFromMe        bool
	Question        string
	Options         []string
	SelectableCount int
}

func (store *MessageStore) StorePoll(p storedPoll, createdAt time.Time) error {
	opts, _ := json.Marshal(p.Options)
	_, err := store.db.Exec(`INSERT INTO polls
		(message_id, chat_jid, raw_chat_jid, raw_sender_jid, is_from_me, question, options_json, selectable_count, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id, chat_jid) DO UPDATE SET
			raw_chat_jid = excluded.raw_chat_jid, raw_sender_jid = excluded.raw_sender_jid,
			question = excluded.question, options_json = excluded.options_json,
			selectable_count = excluded.selectable_count`,
		p.MessageID, p.ChatJID, p.RawChatJID, p.RawSenderJID, p.IsFromMe, p.Question, string(opts), p.SelectableCount, createdAt)
	return err
}

func (store *MessageStore) GetPoll(messageID, chatJID string) (*storedPoll, error) {
	p := &storedPoll{MessageID: messageID, ChatJID: chatJID}
	var opts string
	err := store.db.QueryRow(`SELECT raw_chat_jid, raw_sender_jid, is_from_me, question, options_json, selectable_count
		FROM polls WHERE message_id = ? AND chat_jid = ?`, messageID, chatJID).
		Scan(&p.RawChatJID, &p.RawSenderJID, &p.IsFromMe, &p.Question, &opts, &p.SelectableCount)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(opts), &p.Options); err != nil {
		return nil, fmt.Errorf("corrupt poll options: %w", err)
	}
	return p, nil
}

// GetPollByMessageID finds a poll when only its message ID is known (votes
// carry the poll's key, whose chat may be in LID or phone form).
func (store *MessageStore) GetPollByMessageID(messageID string) (*storedPoll, error) {
	var chatJID string
	if err := store.db.QueryRow(`SELECT chat_jid FROM polls WHERE message_id = ? LIMIT 1`, messageID).Scan(&chatJID); err != nil {
		return nil, err
	}
	return store.GetPoll(messageID, chatJID)
}

func (store *MessageStore) StorePollVote(pollID, chatJID, voter string, options []string, at time.Time) error {
	opts, _ := json.Marshal(options)
	_, err := store.db.Exec(`INSERT INTO poll_votes (poll_message_id, chat_jid, voter, options_json, voted_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(poll_message_id, chat_jid, voter) DO UPDATE SET
			options_json = excluded.options_json, voted_at = excluded.voted_at
		WHERE excluded.voted_at >= poll_votes.voted_at`,
		pollID, chatJID, voter, string(opts), at)
	return err
}

type pollVoteRow struct {
	Voter   string    `json:"voter"`
	Options []string  `json:"options"`
	VotedAt time.Time `json:"voted_at"`
}

func (store *MessageStore) GetPollVotes(pollID, chatJID string) ([]pollVoteRow, error) {
	rows, err := store.db.Query(`SELECT voter, options_json, voted_at FROM poll_votes
		WHERE poll_message_id = ? AND chat_jid = ? ORDER BY voted_at`, pollID, chatJID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []pollVoteRow
	for rows.Next() {
		var r pollVoteRow
		var opts string
		if err := rows.Scan(&r.Voter, &opts, &r.VotedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(opts), &r.Options)
		out = append(out, r)
	}
	return out, rows.Err()
}

// ------------------------------------------------------------------ polls

// pollCreationOf returns the poll in a message, whichever version it uses.
func pollCreationOf(msg *waProto.Message) *waProto.PollCreationMessage {
	if msg == nil {
		return nil
	}
	for _, p := range []*waProto.PollCreationMessage{msg.GetPollCreationMessage(), msg.GetPollCreationMessageV2(), msg.GetPollCreationMessageV3()} {
		if p != nil {
			return p
		}
	}
	return nil
}

func pollOptionNames(p *waProto.PollCreationMessage) []string {
	names := make([]string, 0, len(p.GetOptions()))
	for _, o := range p.GetOptions() {
		names = append(names, o.GetOptionName())
	}
	return names
}

// formatPollContent is what a poll looks like in messages.content.
func formatPollContent(question string, options []string, selectable int) string {
	var b strings.Builder
	b.WriteString("📊 ")
	b.WriteString(question)
	for _, o := range options {
		b.WriteString("\n• ")
		b.WriteString(o)
	}
	if selectable != 1 {
		b.WriteString("\n(múltipla escolha)")
	}
	return b.String()
}

// matchPollVote maps the SHA-256 hashes a vote carries back to option names.
func matchPollVote(options []string, selected [][]byte) []string {
	hashes := whatsmeow.HashPollOptions(options)
	var names []string
	for _, sel := range selected {
		for i, h := range hashes {
			if string(h) == string(sel) {
				names = append(names, options[i])
				break
			}
		}
	}
	return names
}

// handlePollEvents records poll creations and votes from incoming messages.
// It returns true when the event was a vote (not a message worth storing).
func handlePollEvents(client *whatsmeow.Client, messageStore *MessageStore, evt *events.Message, chatJID, sender string, logger interface {
	Warnf(string, ...interface{})
}) bool {
	if poll := pollCreationOf(evt.Message); poll != nil {
		err := messageStore.StorePoll(storedPoll{
			MessageID:       evt.Info.ID,
			ChatJID:         chatJID,
			RawChatJID:      evt.Info.Chat.String(),
			RawSenderJID:    evt.Info.Sender.ToNonAD().String(),
			IsFromMe:        evt.Info.IsFromMe,
			Question:        poll.GetName(),
			Options:         pollOptionNames(poll),
			SelectableCount: int(poll.GetSelectableOptionsCount()),
		}, evt.Info.Timestamp)
		if err != nil {
			logger.Warnf("Failed to store poll %s: %v", evt.Info.ID, err)
		}
		return false
	}
	update := evt.Message.GetPollUpdateMessage()
	if update == nil {
		return false
	}
	pollID := update.GetPollCreationMessageKey().GetID()
	poll, err := messageStore.GetPoll(pollID, chatJID)
	if err != nil {
		poll, err = messageStore.GetPollByMessageID(pollID)
	}
	if err != nil {
		logger.Warnf("Vote for unknown poll %s in %s ignored", pollID, chatJID)
		return true
	}
	vote, err := client.DecryptPollVote(context.Background(), evt)
	if err != nil {
		logger.Warnf("Failed to decrypt vote for poll %s: %v", pollID, err)
		return true
	}
	names := matchPollVote(poll.Options, vote.GetSelectedOptions())
	if err := messageStore.StorePollVote(pollID, poll.ChatJID, sender, names, evt.Info.Timestamp); err != nil {
		logger.Warnf("Failed to store vote for poll %s: %v", pollID, err)
	}
	return true
}

// ---------------------------------------------------------------- helpers

func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		writeNewsletterError(w, http.StatusBadRequest, "Invalid request format")
		return false
	}
	return true
}

func requireConnected(w http.ResponseWriter, client *whatsmeow.Client) bool {
	if !client.IsConnected() {
		writeNewsletterError(w, http.StatusServiceUnavailable, "Not connected to WhatsApp")
		return false
	}
	return true
}

func ownJID(client *whatsmeow.Client) types.JID {
	if client.Store != nil && client.Store.ID != nil {
		return client.Store.ID.ToNonAD()
	}
	return types.EmptyJID
}

// senderJIDForRef rebuilds the sender JID of a stored message. The bridge
// stores only the user part; a group sender is looked up as a phone JID and
// mapped to its LID when the group uses LID addressing.
func senderJIDForRef(client *whatsmeow.Client, chat types.JID, ref *storedMessageRef) types.JID {
	if ref.IsFromMe {
		return ownJID(client)
	}
	if chat.Server != types.GroupServer || ref.Sender == "" {
		return chat
	}
	server := types.DefaultUserServer
	if len(ref.Sender) > 15 { // LIDs are longer than any E.164 number
		server = types.HiddenUserServer
	}
	return types.NewJID(ref.Sender, server)
}

// sendBuilt sends a ready proto to a recipient (phone or JID), applying the
// chat's disappearing-message settings like regular sends do.
func sendBuilt(ctx context.Context, client *whatsmeow.Client, messageStore *MessageStore, recipient string, msg *waProto.Message) (types.JID, whatsmeow.SendResponse, error) {
	target, err := resolveRecipientJID(client, recipient)
	if err != nil {
		return types.EmptyJID, whatsmeow.SendResponse{}, err
	}
	storeJID := resolveUserJID(client, target, types.EmptyJID)
	if settings, err := messageStore.GetChatEphemeralSettings(storeJID.String()); err == nil {
		applyChatEphemeralSettings(msg, settings)
	}
	resp, err := client.SendMessage(ctx, target, msg)
	return storeJID, resp, err
}

func storeOutgoing(client *whatsmeow.Client, messageStore *MessageStore, chat types.JID, resp whatsmeow.SendResponse, content, mediaType string) {
	ts := resp.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}
	if err := messageStore.StoreChat(chat.String(), "", ts); err != nil {
		fmt.Printf("Warning: failed to store chat: %v\n", err)
	}
	if err := messageStore.StoreMessage(resp.ID, chat.String(), ownJID(client).User, content, ts, true,
		mediaType, "", "", nil, nil, nil, 0, ""); err != nil {
		fmt.Printf("Warning: failed to persist outbound message: %v\n", err)
	}
}

func buildVCard(name, phone string) string {
	digits := strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, phone)
	name = strings.NewReplacer("\n", " ", "\r", " ", ";", ",").Replace(strings.TrimSpace(name))
	return "BEGIN:VCARD\nVERSION:3.0\nFN:" + name + "\nTEL;type=CELL;waid=" + digits + ":+" + digits + "\nEND:VCARD"
}

var pinDurations = map[string]uint32{
	"24h": 24 * 60 * 60,
	"7d":  7 * 24 * 60 * 60,
	"30d": 30 * 24 * 60 * 60,
}

func buildPinMessage(client *whatsmeow.Client, chat, sender types.JID, id string, pin bool, seconds uint32) *waProto.Message {
	kind := waProto.PinInChatMessage_UNPIN_FOR_ALL
	if pin {
		kind = waProto.PinInChatMessage_PIN_FOR_ALL
	}
	msg := &waProto.Message{
		PinInChatMessage: &waProto.PinInChatMessage{
			Key:               client.BuildMessageKey(chat, sender, id),
			Type:              kind.Enum(),
			SenderTimestampMS: proto.Int64(time.Now().UnixMilli()),
		},
	}
	if pin {
		msg.MessageContextInfo = &waProto.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(seconds)}
	}
	return msg
}

// buildDeleteForMe builds the app-state patch that hides a message on all of
// this account's devices without touching anyone else's copy.
func buildDeleteForMe(chat, sender types.JID, id string, fromMe bool, msgTime time.Time) appstate.PatchInfo {
	isFromMe, senderJID := "0", sender.String()
	if fromMe {
		isFromMe = "1"
	}
	if chat.Server != types.GroupServer {
		senderJID = "0"
	}
	return appstate.PatchInfo{
		Type: appstate.WAPatchRegularHigh,
		Mutations: []appstate.MutationInfo{{
			Index:   []string{appstate.IndexDeleteMessageForMe, chat.String(), id, isFromMe, senderJID},
			Version: 3,
			Value: &waSyncAction.SyncActionValue{
				DeleteMessageForMeAction: &waSyncAction.DeleteMessageForMeAction{
					DeleteMedia:      proto.Bool(true),
					MessageTimestamp: proto.Int64(msgTime.UnixMilli()),
				},
			},
		}},
	}
}

// --------------------------------------------------------------- handlers

type messageRefRequest struct {
	ChatJID   string `json:"chat_jid"`
	MessageID string `json:"message_id"`
}

func (req messageRefRequest) validate() error {
	if req.ChatJID == "" || req.MessageID == "" {
		return errors.New("chat_jid and message_id are required")
	}
	return nil
}

func registerMessageActionEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, messageStore *MessageStore, allowedMediaRoots []string) {
	// lookup resolves a request to the stored message and the chat as WhatsApp addresses it.
	lookup := func(w http.ResponseWriter, req messageRefRequest) (*storedMessageRef, types.JID, bool) {
		if err := req.validate(); err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return nil, types.EmptyJID, false
		}
		ref, err := messageStore.GetMessageRef(req.MessageID, req.ChatJID)
		if err != nil {
			writeNewsletterError(w, http.StatusNotFound, err.Error())
			return nil, types.EmptyJID, false
		}
		chat, err := resolveRecipientJID(client, req.ChatJID)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return nil, types.EmptyJID, false
		}
		return ref, chat, true
	}

	ok := func(w http.ResponseWriter, message string, extra map[string]any) {
		body := map[string]any{"success": true, "message": message}
		for k, v := range extra {
			body[k] = v
		}
		writeNewsletterJSON(w, http.StatusOK, body)
	}

	mux.HandleFunc("/api/messages/delete", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			ForEveryone bool `json:"for_everyone"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		ref, chat, found := lookup(w, req.messageRefRequest)
		if !found {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		sender := senderJIDForRef(client, chat, ref)
		if req.ForEveryone {
			if !ref.IsFromMe && chat.Server != types.GroupServer {
				writeNewsletterError(w, http.StatusForbidden, "Only your own messages can be deleted for everyone in a private chat")
				return
			}
			revokeSender := types.EmptyJID
			if !ref.IsFromMe {
				revokeSender = sender // group admin deleting someone else's message
			}
			if _, err := client.SendMessage(ctx, chat, client.BuildRevoke(chat, revokeSender, ref.ID)); err != nil {
				writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error deleting message: %v", err))
				return
			}
		} else {
			storeChat, _ := types.ParseJID(req.ChatJID)
			if err := client.SendAppState(ctx, buildDeleteForMe(storeChat, sender, ref.ID, ref.IsFromMe, ref.Timestamp)); err != nil {
				writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error deleting message for you: %v", err))
				return
			}
		}
		_ = messageStore.MarkMessageDeleted(ref.ID, req.ChatJID, time.Now())
		scope := "for you"
		if req.ForEveryone {
			scope = "for everyone"
		}
		ok(w, "Message deleted "+scope, nil)
	}))

	mux.HandleFunc("/api/messages/edit", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			Message string `json:"message"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if strings.TrimSpace(req.Message) == "" {
			writeNewsletterError(w, http.StatusBadRequest, "message is required")
			return
		}
		ref, chat, found := lookup(w, req.messageRefRequest)
		if !found {
			return
		}
		if !ref.IsFromMe {
			writeNewsletterError(w, http.StatusForbidden, "Only messages sent by this account can be edited")
			return
		}
		if ref.MediaType != "" {
			writeNewsletterError(w, http.StatusBadRequest, "Only text messages can be edited")
			return
		}
		if time.Since(ref.Timestamp) > 15*time.Minute {
			writeNewsletterError(w, http.StatusBadRequest, "WhatsApp only allows editing within 15 minutes of sending")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		edit := client.BuildEdit(chat, ref.ID, &waProto.Message{Conversation: proto.String(req.Message)})
		if _, err := client.SendMessage(ctx, chat, edit); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error editing message: %v", err))
			return
		}
		_ = messageStore.UpdateMessageContent(ref.ID, req.ChatJID, req.Message)
		ok(w, "Message edited", nil)
	}))

	mux.HandleFunc("/api/messages/forward", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			Recipient string `json:"recipient"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if req.Recipient == "" {
			writeNewsletterError(w, http.StatusBadRequest, "recipient is required")
			return
		}
		ref, _, found := lookup(w, req.messageRefRequest)
		if !found {
			return
		}
		if ref.Deleted {
			writeNewsletterError(w, http.StatusBadRequest, "That message was deleted and cannot be forwarded")
			return
		}
		mediaPath := ""
		switch ref.MediaType {
		case "":
			if strings.TrimSpace(ref.Content) == "" {
				writeNewsletterError(w, http.StatusBadRequest, "Message has no content to forward")
				return
			}
		case "image", "video", "audio", "document", "sticker":
			okDl, _, _, path, err := downloadMedia(client, messageStore, ref.ID, req.ChatJID)
			if !okDl || err != nil {
				writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Could not fetch the media to forward: %v", err))
				return
			}
			mediaPath = path
			if ref.MediaType == "document" && ref.Filename != "" {
				// Keep the sender's filename: re-send from a named copy.
				named, err := namedCopy(path, ref.Filename)
				if err == nil {
					defer os.RemoveAll(filepath.Dir(named))
					mediaPath = named
				}
			}
		default:
			writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Messages of type %q cannot be forwarded yet", ref.MediaType))
			return
		}
		caption := ref.Content
		if strings.HasPrefix(caption, "[transcript (") {
			caption = ""
		}
		success, message := sendWhatsAppMessage(client, messageStore, req.Recipient, caption, mediaPath, "", "", "", nil, withForwarded())
		if !success {
			writeNewsletterError(w, http.StatusBadGateway, message)
			return
		}
		ok(w, "Message forwarded to "+req.Recipient, nil)
	}))

	mux.HandleFunc("/api/messages/pin", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			Pin      bool   `json:"pin"`
			Duration string `json:"duration"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		seconds, valid := pinDurations[strings.ToLower(cmpOr(req.Duration, "7d"))]
		if !valid {
			writeNewsletterError(w, http.StatusBadRequest, "duration must be 24h, 7d or 30d")
			return
		}
		ref, chat, found := lookup(w, req.messageRefRequest)
		if !found {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		msg := buildPinMessage(client, chat, senderJIDForRef(client, chat, ref), ref.ID, req.Pin, seconds)
		if _, err := client.SendMessage(ctx, chat, msg); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error pinning message: %v", err))
			return
		}
		if req.Pin {
			ok(w, "Message pinned for "+cmpOr(req.Duration, "7d"), nil)
		} else {
			ok(w, "Message unpinned", nil)
		}
	}))

	mux.HandleFunc("/api/messages/star", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			Star bool `json:"star"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		ref, chat, found := lookup(w, req.messageRefRequest)
		if !found {
			return
		}
		storeChat, _ := types.ParseJID(req.ChatJID)
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		patch := appstate.BuildStar(storeChat, senderJIDForRef(client, chat, ref), ref.ID, ref.IsFromMe, req.Star)
		if err := client.SendAppState(ctx, patch); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error starring message: %v", err))
			return
		}
		if req.Star {
			ok(w, "Message starred", nil)
		} else {
			ok(w, "Message unstarred", nil)
		}
	}))

	mux.HandleFunc("/api/send/location", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Recipient string  `json:"recipient"`
			Latitude  float64 `json:"latitude"`
			Longitude float64 `json:"longitude"`
			Name      string  `json:"name"`
			Address   string  `json:"address"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if req.Recipient == "" || req.Latitude < -90 || req.Latitude > 90 || req.Longitude < -180 || req.Longitude > 180 {
			writeNewsletterError(w, http.StatusBadRequest, "recipient and a valid latitude/longitude are required")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		msg := &waProto.Message{LocationMessage: &waProto.LocationMessage{
			DegreesLatitude:  proto.Float64(req.Latitude),
			DegreesLongitude: proto.Float64(req.Longitude),
			Name:             proto.String(req.Name),
			Address:          proto.String(req.Address),
		}}
		chat, resp, err := sendBuilt(ctx, client, messageStore, req.Recipient, msg)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error sending location: %v", err))
			return
		}
		label := strings.TrimSpace(req.Name + " " + req.Address)
		storeOutgoing(client, messageStore, chat, resp, fmt.Sprintf("📍 %s (%.6f, %.6f)", label, req.Latitude, req.Longitude), "")
		ok(w, "Location sent to "+req.Recipient, map[string]any{"message_id": resp.ID})
	}))

	mux.HandleFunc("/api/send/contact", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Recipient string `json:"recipient"`
			Name      string `json:"name"`
			Phone     string `json:"phone"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if req.Recipient == "" || strings.TrimSpace(req.Name) == "" || len(strings.Trim(req.Phone, "+ ")) < 8 {
			writeNewsletterError(w, http.StatusBadRequest, "recipient, name and phone (with country code) are required")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		vcard := buildVCard(req.Name, req.Phone)
		msg := &waProto.Message{ContactMessage: &waProto.ContactMessage{DisplayName: proto.String(req.Name), Vcard: proto.String(vcard)}}
		chat, resp, err := sendBuilt(ctx, client, messageStore, req.Recipient, msg)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error sending contact: %v", err))
			return
		}
		storeOutgoing(client, messageStore, chat, resp, "📇 "+formatContactContent(req.Name, vcard), "")
		ok(w, "Contact sent to "+req.Recipient, map[string]any{"message_id": resp.ID})
	}))

	mux.HandleFunc("/api/send/sticker", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Recipient string `json:"recipient"`
			MediaPath string `json:"media_path"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if req.Recipient == "" || req.MediaPath == "" {
			writeNewsletterError(w, http.StatusBadRequest, "recipient and media_path are required")
			return
		}
		path, err := validateMediaPath(req.MediaPath, allowedMediaRoots)
		if err != nil {
			writeNewsletterError(w, http.StatusForbidden, fmt.Sprintf("media_path rejected: %v", err))
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Error reading sticker: %v", err))
			return
		}
		if len(data) < 12 || string(data[0:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
			writeNewsletterError(w, http.StatusBadRequest, "Stickers must be WebP images")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		upload, err := client.Upload(ctx, data, whatsmeow.MediaImage)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error uploading sticker: %v", err))
			return
		}
		msg := &waProto.Message{StickerMessage: &waProto.StickerMessage{
			URL:           proto.String(upload.URL),
			DirectPath:    proto.String(upload.DirectPath),
			MediaKey:      upload.MediaKey,
			FileEncSHA256: upload.FileEncSHA256,
			FileSHA256:    upload.FileSHA256,
			FileLength:    proto.Uint64(upload.FileLength),
			Mimetype:      proto.String("image/webp"),
			Height:        proto.Uint32(512),
			Width:         proto.Uint32(512),
		}}
		chat, resp, err := sendBuilt(ctx, client, messageStore, req.Recipient, msg)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error sending sticker: %v", err))
			return
		}
		ts := resp.Timestamp
		if ts.IsZero() {
			ts = time.Now()
		}
		_ = messageStore.StoreChat(chat.String(), "", ts)
		_ = messageStore.StoreMessage(resp.ID, chat.String(), ownJID(client).User, "", ts, true,
			"sticker", "", upload.URL, upload.MediaKey, upload.FileSHA256, upload.FileEncSHA256, upload.FileLength, "")
		ok(w, "Sticker sent to "+req.Recipient, map[string]any{"message_id": resp.ID})
	}))

	mux.HandleFunc("/api/polls/create", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Recipient       string   `json:"recipient"`
			Question        string   `json:"question"`
			Options         []string `json:"options"`
			SelectableCount int      `json:"selectable_count"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		options := make([]string, 0, len(req.Options))
		seen := map[string]bool{}
		for _, o := range req.Options {
			o = strings.TrimSpace(o)
			if o != "" && !seen[o] {
				seen[o] = true
				options = append(options, o)
			}
		}
		if req.Recipient == "" || strings.TrimSpace(req.Question) == "" || len(options) < 2 || len(options) > 12 {
			writeNewsletterError(w, http.StatusBadRequest, "recipient, question and 2 to 12 distinct options are required")
			return
		}
		if req.SelectableCount < 0 || req.SelectableCount > len(options) {
			writeNewsletterError(w, http.StatusBadRequest, "selectable_count must be between 0 (any number) and the number of options")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		msg := client.BuildPollCreation(req.Question, options, req.SelectableCount)
		target, err := resolveRecipientJID(client, req.Recipient)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		chat, resp, err := sendBuilt(ctx, client, messageStore, req.Recipient, msg)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error creating poll: %v", err))
			return
		}
		storeOutgoing(client, messageStore, chat, resp, formatPollContent(req.Question, options, req.SelectableCount), "")
		_ = messageStore.StorePoll(storedPoll{
			MessageID: resp.ID, ChatJID: chat.String(), RawChatJID: target.String(), RawSenderJID: ownJID(client).String(),
			IsFromMe: true, Question: req.Question, Options: options, SelectableCount: req.SelectableCount,
		}, time.Now())
		ok(w, "Poll created", map[string]any{"message_id": resp.ID, "chat_jid": chat.String()})
	}))

	mux.HandleFunc("/api/polls/vote", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			messageRefRequest
			Options []string `json:"options"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		if err := req.validate(); err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		poll, err := messageStore.GetPoll(req.MessageID, req.ChatJID)
		if err != nil {
			writeNewsletterError(w, http.StatusNotFound, "Poll not found. Only polls the bridge saw arrive or created can be voted on.")
			return
		}
		for _, o := range req.Options {
			if !containsString(poll.Options, o) {
				writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("%q is not an option. Options: %s", o, strings.Join(poll.Options, " | ")))
				return
			}
		}
		if poll.SelectableCount > 0 && len(req.Options) > poll.SelectableCount {
			writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("This poll accepts at most %d option(s)", poll.SelectableCount))
			return
		}
		rawChat, err1 := types.ParseJID(poll.RawChatJID)
		rawSender, err2 := types.ParseJID(poll.RawSenderJID)
		if err1 != nil || err2 != nil {
			writeNewsletterError(w, http.StatusInternalServerError, "Stored poll has an invalid chat or sender")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		info := &types.MessageInfo{
			MessageSource: types.MessageSource{Chat: rawChat, Sender: rawSender, IsFromMe: poll.IsFromMe, IsGroup: rawChat.Server == types.GroupServer},
			ID:            poll.MessageID,
		}
		vote, err := client.BuildPollVote(ctx, info, req.Options)
		if err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error building vote: %v", err))
			return
		}
		if _, err := client.SendMessage(ctx, rawChat, vote); err != nil {
			writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error sending vote: %v", err))
			return
		}
		_ = messageStore.StorePollVote(poll.MessageID, poll.ChatJID, ownJID(client).User, req.Options, time.Now())
		if len(req.Options) == 0 {
			ok(w, "Vote removed", nil)
		} else {
			ok(w, "Voted: "+strings.Join(req.Options, ", "), nil)
		}
	}))

	mux.HandleFunc("/api/polls/results", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		req := messageRefRequest{ChatJID: r.URL.Query().Get("chat_jid"), MessageID: r.URL.Query().Get("message_id")}
		if err := req.validate(); err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		poll, err := messageStore.GetPoll(req.MessageID, req.ChatJID)
		if err != nil {
			writeNewsletterError(w, http.StatusNotFound, "Poll not found. Results exist only for polls the bridge saw arrive or created.")
			return
		}
		votes, err := messageStore.GetPollVotes(poll.MessageID, poll.ChatJID)
		if err != nil {
			writeNewsletterError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeNewsletterJSON(w, http.StatusOK, map[string]any{
			"success":          true,
			"question":         poll.Question,
			"selectable_count": poll.SelectableCount,
			"options":          tallyPoll(poll.Options, votes),
			"votes":            votes,
			"voters":           countVoters(votes),
		})
	}))
}

type pollTally struct {
	Option string   `json:"option"`
	Count  int      `json:"count"`
	Voters []string `json:"voters"`
}

func tallyPoll(options []string, votes []pollVoteRow) []pollTally {
	out := make([]pollTally, len(options))
	idx := map[string]int{}
	for i, o := range options {
		out[i] = pollTally{Option: o, Voters: []string{}}
		idx[o] = i
	}
	for _, v := range votes {
		for _, o := range v.Options {
			if i, found := idx[o]; found {
				out[i].Count++
				out[i].Voters = append(out[i].Voters, v.Voter)
			}
		}
	}
	return out
}

func countVoters(votes []pollVoteRow) int {
	n := 0
	for _, v := range votes {
		if len(v.Options) > 0 {
			n++
		}
	}
	return n
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func cmpOr(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

// namedCopy copies a downloaded file into a temp dir under its original name,
// so a forwarded document keeps the filename the sender gave it.
func namedCopy(src, name string) (string, error) {
	name = outboundFileName(name)
	if name == "" || name == "." || name == ".." {
		return "", errors.New("invalid filename")
	}
	dir, err := os.MkdirTemp("", "wa-forward-")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	dst := filepath.Join(dir, name)
	return dst, os.WriteFile(dst, data, 0o600)
}
