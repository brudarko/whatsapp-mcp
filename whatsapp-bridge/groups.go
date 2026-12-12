package main

// Group management.
//
//	GET  /api/groups                     groups this account is in
//	GET  /api/groups/info?jid=           one group's details and members
//	POST /api/groups/create              create a group
//	POST /api/groups/participants        add / remove / promote / demote members
//	POST /api/groups/name                rename
//	POST /api/groups/description         set the description
//	POST /api/groups/photo               set the photo (JPEG)
//	POST /api/groups/invite-link         get (or reset) the invite link
//	POST /api/groups/leave               leave the group
//
// Most changes need this account to be a group admin; WhatsApp answers with
// a "forbidden" error otherwise, which is passed through as-is.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
)

// GroupMember is one participant as returned by the group endpoints.
type GroupMember struct {
	JID          string `json:"jid"`
	Phone        string `json:"phone,omitempty"`
	IsAdmin      bool   `json:"is_admin"`
	IsSuperAdmin bool   `json:"is_super_admin"`
	Error        int    `json:"error,omitempty"`
}

// GroupSummary is a group as returned by the group endpoints.
type GroupSummary struct {
	JID              string        `json:"jid"`
	Name             string        `json:"name"`
	Description      string        `json:"description,omitempty"`
	ParticipantCount int           `json:"participant_count"`
	IsAdmin          bool          `json:"is_admin"`
	AnnounceOnly     bool          `json:"announce_only"`
	Locked           bool          `json:"locked"`
	IsCommunity      bool          `json:"is_community"`
	CreatedAt        time.Time     `json:"created_at,omitempty"`
	Participants     []GroupMember `json:"participants,omitempty"`
}

func memberOf(p types.GroupParticipant) GroupMember {
	m := GroupMember{JID: p.JID.String(), IsAdmin: p.IsAdmin || p.IsSuperAdmin, IsSuperAdmin: p.IsSuperAdmin, Error: p.Error}
	switch {
	case p.PhoneNumber.User != "":
		m.Phone = p.PhoneNumber.User
	case p.JID.Server == types.DefaultUserServer:
		m.Phone = p.JID.User
	}
	return m
}

func summarizeGroup(info *types.GroupInfo, me types.JID, withMembers bool) GroupSummary {
	s := GroupSummary{
		JID:              info.JID.String(),
		Name:             info.Name,
		Description:      info.Topic,
		ParticipantCount: len(info.Participants),
		AnnounceOnly:     info.IsAnnounce,
		Locked:           info.IsLocked,
		IsCommunity:      info.IsParent,
		CreatedAt:        info.GroupCreated,
	}
	for _, p := range info.Participants {
		if (p.JID.User == me.User || p.PhoneNumber.User == me.User || p.LID.User == me.User) && (p.IsAdmin || p.IsSuperAdmin) {
			s.IsAdmin = true
		}
		if withMembers {
			s.Participants = append(s.Participants, memberOf(p))
		}
	}
	return s
}

// parseParticipants accepts phone numbers (country code, digits only) or JIDs.
func parseParticipants(raw []string) ([]types.JID, error) {
	out := make([]types.JID, 0, len(raw))
	for _, r := range raw {
		r = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r), "+"))
		if r == "" {
			continue
		}
		if strings.Contains(r, "@") {
			j, err := types.ParseJID(r)
			if err != nil {
				return nil, fmt.Errorf("invalid participant %q: %w", r, err)
			}
			if j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer {
				return nil, fmt.Errorf("%q is not a person's JID", r)
			}
			out = append(out, j.ToNonAD())
			continue
		}
		digits := strings.Map(func(c rune) rune {
			if c >= '0' && c <= '9' {
				return c
			}
			return -1
		}, r)
		if len(digits) < 8 {
			return nil, fmt.Errorf("invalid phone number %q (use the country code, e.g. 5511999999999)", r)
		}
		out = append(out, types.NewJID(digits, types.DefaultUserServer))
	}
	if len(out) == 0 {
		return nil, errors.New("at least one participant is required")
	}
	return out, nil
}

func parseGroupJID(raw string) (types.JID, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return types.EmptyJID, errors.New("jid is required")
	}
	if !strings.Contains(raw, "@") {
		raw += "@" + types.GroupServer
	}
	j, err := types.ParseJID(raw)
	if err != nil {
		return types.EmptyJID, fmt.Errorf("invalid group jid: %w", err)
	}
	if j.Server != types.GroupServer {
		return types.EmptyJID, fmt.Errorf("%s is not a group JID (expected ...@g.us)", raw)
	}
	return j, nil
}

var participantActions = map[string]whatsmeow.ParticipantChange{
	"add":     whatsmeow.ParticipantChangeAdd,
	"remove":  whatsmeow.ParticipantChangeRemove,
	"promote": whatsmeow.ParticipantChangePromote,
	"demote":  whatsmeow.ParticipantChangeDemote,
}

// participantErrorText explains the per-member error codes WhatsApp returns.
func participantErrorText(code int) string {
	switch code {
	case 0:
		return ""
	case 403:
		return "privacy settings do not allow adding this person; send them the invite link instead"
	case 408:
		return "this person recently left the group; send them the invite link instead"
	case 409:
		return "already in the group"
	case 404:
		return "not found on WhatsApp"
	default:
		return fmt.Sprintf("WhatsApp error %d", code)
	}
}

func registerGroupEndpoints(mux *http.ServeMux, auth func(http.HandlerFunc) http.HandlerFunc, client *whatsmeow.Client, messageStore *MessageStore, allowedMediaRoots []string) {
	withGroup := func(w http.ResponseWriter, r *http.Request, v interface{ groupJID() string }) (types.JID, context.Context, context.CancelFunc, bool) {
		if !decodeJSON(w, r, v) || !requireConnected(w, client) {
			return types.EmptyJID, nil, nil, false
		}
		jid, err := parseGroupJID(v.groupJID())
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return types.EmptyJID, nil, nil, false
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		return jid, ctx, cancel, true
	}
	fail := func(w http.ResponseWriter, what string, err error) {
		writeNewsletterError(w, http.StatusBadGateway, fmt.Sprintf("Error %s: %v", what, err))
	}
	done := func(w http.ResponseWriter, body map[string]any) {
		body["success"] = true
		writeNewsletterJSON(w, http.StatusOK, body)
	}

	mux.HandleFunc("/api/groups", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !requireConnected(w, client) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		groups, err := client.GetJoinedGroups(ctx)
		if err != nil {
			fail(w, "listing groups", err)
			return
		}
		me := ownJID(client)
		out := make([]GroupSummary, 0, len(groups))
		for _, g := range groups {
			if g != nil {
				out = append(out, summarizeGroup(g, me, false))
			}
		}
		done(w, map[string]any{"groups": out})
	}))

	mux.HandleFunc("/api/groups/info", auth(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		jid, err := parseGroupJID(r.URL.Query().Get("jid"))
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		if !requireConnected(w, client) {
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		info, err := client.GetGroupInfo(ctx, jid)
		if err != nil {
			fail(w, "loading group", err)
			return
		}
		done(w, map[string]any{"group": summarizeGroup(info, ownJID(client), true)})
	}))

	mux.HandleFunc("/api/groups/create", auth(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Name         string   `json:"name"`
			Participants []string `json:"participants"`
		}
		if !decodeJSON(w, r, &req) || !requireConnected(w, client) {
			return
		}
		name := strings.TrimSpace(req.Name)
		if name == "" || len([]rune(name)) > 100 {
			writeNewsletterError(w, http.StatusBadRequest, "name is required (up to 100 characters)")
			return
		}
		var members []types.JID
		if len(req.Participants) > 0 {
			var err error
			if members, err = parseParticipants(req.Participants); err != nil {
				writeNewsletterError(w, http.StatusBadRequest, err.Error())
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), actionRequestTimeout)
		defer cancel()
		info, err := client.CreateGroup(ctx, whatsmeow.ReqCreateGroup{Name: name, Participants: members})
		if err != nil {
			fail(w, "creating group", err)
			return
		}
		_ = messageStore.StoreChat(info.JID.String(), name, time.Now())
		done(w, map[string]any{"message": "Group created", "group": summarizeGroup(info, ownJID(client), true)})
	}))

	mux.HandleFunc("/api/groups/participants", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupParticipantsRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		action, valid := participantActions[strings.ToLower(req.Action)]
		if !valid {
			writeNewsletterError(w, http.StatusBadRequest, "action must be add, remove, promote or demote")
			return
		}
		members, err := parseParticipants(req.Participants)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, err.Error())
			return
		}
		result, err := client.UpdateGroupParticipants(ctx, jid, members, action)
		if err != nil {
			fail(w, "updating participants", err)
			return
		}
		out := make([]map[string]any, 0, len(result))
		failed := 0
		for _, p := range result {
			m := memberOf(p)
			entry := map[string]any{"jid": m.JID, "phone": m.Phone, "ok": p.Error == 0}
			if p.Error != 0 {
				failed++
				entry["error"] = participantErrorText(p.Error)
			}
			out = append(out, entry)
		}
		msg := fmt.Sprintf("%s: %d ok, %d failed", req.Action, len(result)-failed, failed)
		done(w, map[string]any{"message": msg, "results": out})
	}))

	mux.HandleFunc("/api/groups/name", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupTextRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		name := strings.TrimSpace(req.Value)
		if name == "" {
			writeNewsletterError(w, http.StatusBadRequest, "name is required")
			return
		}
		if err := client.SetGroupName(ctx, jid, name); err != nil {
			fail(w, "renaming group", err)
			return
		}
		_ = messageStore.StoreChatName(jid.String(), name)
		done(w, map[string]any{"message": "Group renamed to " + name})
	}))

	mux.HandleFunc("/api/groups/description", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupTextRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		// SetGroupTopic needs the current topic ID to replace it.
		info, err := client.GetGroupInfo(ctx, jid)
		if err != nil {
			fail(w, "loading group", err)
			return
		}
		if err := client.SetGroupTopic(ctx, jid, info.TopicID, "", req.Value); err != nil {
			fail(w, "setting description", err)
			return
		}
		done(w, map[string]any{"message": "Group description updated"})
	}))

	mux.HandleFunc("/api/groups/photo", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupTextRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		path, err := validateMediaPath(req.MediaPath, allowedMediaRoots)
		if err != nil {
			writeNewsletterError(w, http.StatusForbidden, fmt.Sprintf("media_path rejected: %v", err))
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			writeNewsletterError(w, http.StatusBadRequest, fmt.Sprintf("Error reading photo: %v", err))
			return
		}
		if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 {
			writeNewsletterError(w, http.StatusBadRequest, "Group photos must be JPEG images")
			return
		}
		if _, err := client.SetGroupPhoto(ctx, jid, data); err != nil {
			if errors.Is(err, whatsmeow.ErrInvalidImageFormat) {
				writeNewsletterError(w, http.StatusBadRequest, "WhatsApp rejected the image. Use a real photo: blank or single-color images are refused")
				return
			}
			fail(w, "setting photo", err)
			return
		}
		done(w, map[string]any{"message": "Group photo updated"})
	}))

	mux.HandleFunc("/api/groups/invite-link", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupTextRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		link, err := client.GetGroupInviteLink(ctx, jid, req.Reset)
		if err != nil {
			fail(w, "getting invite link", err)
			return
		}
		msg := "Invite link"
		if req.Reset {
			msg = "Invite link reset; the old link no longer works"
		}
		done(w, map[string]any{"message": msg, "invite_link": link})
	}))

	mux.HandleFunc("/api/groups/leave", auth(func(w http.ResponseWriter, r *http.Request) {
		var req groupTextRequest
		jid, ctx, cancel, ok := withGroup(w, r, &req)
		if !ok {
			return
		}
		defer cancel()
		if err := client.LeaveGroup(ctx, jid); err != nil {
			fail(w, "leaving group", err)
			return
		}
		done(w, map[string]any{"message": "Left the group"})
	}))
}

type groupParticipantsRequest struct {
	JID          string   `json:"jid"`
	Action       string   `json:"action"`
	Participants []string `json:"participants"`
}

func (r *groupParticipantsRequest) groupJID() string { return r.JID }

type groupTextRequest struct {
	JID       string `json:"jid"`
	Value     string `json:"value"`
	MediaPath string `json:"media_path"`
	Reset     bool   `json:"reset"`
}

func (r *groupTextRequest) groupJID() string { return r.JID }
