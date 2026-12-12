package main

import (
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestParseNewsletterJID(t *testing.T) {
	jid, err := parseNewsletterJID("120363000000000001@newsletter")
	if err != nil || jid.String() != "120363000000000001@newsletter" {
		t.Fatalf("full jid: got %v, %v", jid, err)
	}
	jid, err = parseNewsletterJID(" 120363000000000001 ")
	if err != nil || jid.Server != types.NewsletterServer {
		t.Fatalf("bare id: got %v, %v", jid, err)
	}
	for _, bad := range []string{"", "123@g.us", "5511999999999@s.whatsapp.net"} {
		if _, err := parseNewsletterJID(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
}

func TestClampNewsletterCount(t *testing.T) {
	cases := map[int]int{0: defaultNewsletterMessageCount, -3: defaultNewsletterMessageCount, 7: 7, 1000: maxNewsletterMessageCount}
	for in, want := range cases {
		if got := clampNewsletterCount(in); got != want {
			t.Errorf("clampNewsletterCount(%d) = %d, want %d", in, got, want)
		}
	}
}

func TestSummarizeNewsletterRoles(t *testing.T) {
	meta := &types.NewsletterMetadata{
		ID: types.NewJID("120363000000000001", types.NewsletterServer),
		ThreadMeta: types.NewsletterThreadMetadata{
			Name:              types.NewsletterText{Text: "Canal"},
			InviteCode:        "ABC",
			SubscriberCount:   42,
			VerificationState: types.NewsletterVerificationStateVerified,
		},
		ViewerMeta: &types.NewsletterViewerMetadata{Role: types.NewsletterRoleOwner, Mute: types.NewsletterMuteOn},
	}
	s := summarizeNewsletter(meta)
	if !s.CanPost || s.Role != "owner" || !s.Verified || !s.Muted || s.SubscriberCount != 42 {
		t.Fatalf("unexpected summary: %+v", s)
	}
	if s.InviteLink != "https://whatsapp.com/channel/ABC" {
		t.Fatalf("invite link: %q", s.InviteLink)
	}

	meta.ViewerMeta.Role = types.NewsletterRoleSubscriber
	if summarizeNewsletter(meta).CanPost {
		t.Fatal("subscriber must not be able to post")
	}
	meta.ViewerMeta = nil
	if summarizeNewsletter(meta).CanPost {
		t.Fatal("missing viewer metadata must not allow posting")
	}
}

func TestSummarizeNewsletterPost(t *testing.T) {
	ts := time.Unix(1_700_000_000, 0)
	post := summarizeNewsletterPost(&types.NewsletterMessage{
		MessageServerID: 101,
		MessageID:       "ID1",
		Timestamp:       ts,
		ViewsCount:      9,
		Message: &waProto.Message{DocumentMessage: &waProto.DocumentMessage{
			FileName: proto.String("edital.pdf"),
			Caption:  proto.String("Leia o edital"),
		}},
	})
	if post.ServerID != 101 || post.MediaType != "document" || post.Filename != "edital.pdf" || post.Views != 9 {
		t.Fatalf("unexpected post: %+v", post)
	}
	if post.Text == "" {
		t.Fatal("document caption should be extracted as text")
	}

	empty := summarizeNewsletterPost(&types.NewsletterMessage{MessageServerID: 1})
	if empty.Text != "" || empty.MediaType != "" {
		t.Fatalf("post without message body: %+v", empty)
	}
}

func TestBuildNewsletterMediaMessage(t *testing.T) {
	upload := whatsmeow.UploadResponse{URL: "https://mmg.whatsapp.net/x", DirectPath: "/x", FileSHA256: []byte{1}, FileLength: 3}

	msg, err := buildNewsletterMediaMessage("/tmp/foto.jpg", "oi", upload)
	if err != nil || msg.GetImageMessage() == nil || msg.GetImageMessage().GetCaption() != "oi" {
		t.Fatalf("image: %v %v", msg, err)
	}
	if msg.GetImageMessage().MediaKey != nil {
		t.Fatal("channel media must not carry a media key")
	}

	msg, err = buildNewsletterMediaMessage("/tmp/doc.pdf", "", upload)
	if err != nil || msg.GetDocumentMessage().GetFileName() != "doc.pdf" {
		t.Fatalf("document: %v %v", msg, err)
	}

	if _, err := buildNewsletterMediaMessage("/tmp/voz.ogg", "", upload); err == nil {
		t.Fatal("audio should be rejected for channels")
	}
}

func TestTopReactions(t *testing.T) {
	total, top := topReactions(map[string]int{"a": 1, "b": 9, "c": 3, "d": 3, "e": 2, "f": 7})
	if total != 25 || len(top) != maxTopReactions || top[0].Emoji != "b" || top[2].Emoji != "c" {
		t.Fatalf("total=%d top=%+v", total, top)
	}
	if total, top := topReactions(nil); total != 0 || len(top) != 0 {
		t.Fatal("no reactions")
	}
}

func TestNewsletterMediaTypeFallback(t *testing.T) {
	msg := &waProto.Message{PollCreationMessageV3: &waProto.PollCreationMessage{Name: proto.String("Enquete")}}
	if kind, _ := newsletterMediaType(msg); kind != "poll" {
		t.Fatalf("got %q", kind)
	}
	text := &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("oi")}}
	if kind, _ := newsletterMediaType(text); kind != "" {
		t.Fatalf("text post should have no media type, got %q", kind)
	}
	event := &waProto.Message{EventMessage: &waProto.EventMessage{Name: proto.String("Live")}}
	if kind, _ := newsletterMediaType(event); kind != "event" {
		t.Fatalf("event: %q", kind)
	}
	if kind, _ := newsletterMediaType(&waProto.Message{ImageMessage: &waProto.ImageMessage{}}); kind != "image" {
		t.Fatalf("image: %q", kind)
	}
}
