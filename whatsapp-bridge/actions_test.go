package main

import (
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func TestMarkForwardedConvertsPlainText(t *testing.T) {
	msg := &waProto.Message{Conversation: proto.String("oi")}
	markForwarded(msg)
	if msg.Conversation != nil || msg.GetExtendedTextMessage().GetText() != "oi" {
		t.Fatalf("plain text not converted: %v", msg)
	}
	if !msg.GetExtendedTextMessage().GetContextInfo().GetIsForwarded() {
		t.Fatal("not marked forwarded")
	}

	img := &waProto.Message{ImageMessage: &waProto.ImageMessage{ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("q")}}}
	markForwarded(img)
	ctx := img.GetImageMessage().GetContextInfo()
	if !ctx.GetIsForwarded() || ctx.GetStanzaID() != "q" || ctx.GetForwardingScore() != 1 {
		t.Fatalf("image context: %v", ctx)
	}
}

func TestBuildVCard(t *testing.T) {
	v := buildVCard("Ana; Souza\n", "+55 (11) 99999-0000")
	if !strings.Contains(v, "FN:Ana, Souza") || !strings.Contains(v, "waid=5511999990000:+5511999990000") {
		t.Fatalf("vcard: %q", v)
	}
}

func TestPollHelpers(t *testing.T) {
	options := []string{"Sim", "Não", "Talvez"}
	hashes := whatsmeow.HashPollOptions([]string{"Talvez", "Sim"})
	if got := matchPollVote(options, hashes); strings.Join(got, ",") != "Talvez,Sim" {
		t.Fatalf("matched %v", got)
	}
	if got := matchPollVote(options, [][]byte{[]byte("nope")}); len(got) != 0 {
		t.Fatalf("unknown hash matched %v", got)
	}

	content := formatPollContent("Almoço?", options, 0)
	if !strings.HasPrefix(content, "📊 Almoço?") || !strings.Contains(content, "• Talvez") || !strings.Contains(content, "múltipla") {
		t.Fatalf("content %q", content)
	}

	tally := tallyPoll(options, []pollVoteRow{{Voter: "a", Options: []string{"Sim"}}, {Voter: "b", Options: []string{"Sim", "Talvez"}}, {Voter: "c"}})
	if tally[0].Count != 2 || tally[1].Count != 0 || tally[2].Count != 1 || len(tally[0].Voters) != 2 {
		t.Fatalf("tally %+v", tally)
	}
	if countVoters([]pollVoteRow{{Options: []string{"x"}}, {}}) != 1 {
		t.Fatal("removed votes must not count as voters")
	}
}

func TestPollCreationOfAllVersions(t *testing.T) {
	p := &waProto.PollCreationMessage{Name: proto.String("Q")}
	for _, msg := range []*waProto.Message{
		{PollCreationMessage: p}, {PollCreationMessageV2: p}, {PollCreationMessageV3: p},
	} {
		if pollCreationOf(msg).GetName() != "Q" {
			t.Fatalf("poll not found in %v", msg)
		}
	}
	if pollCreationOf(&waProto.Message{Conversation: proto.String("x")}) != nil {
		t.Fatal("text is not a poll")
	}
}

func TestPollStoreAndVotes(t *testing.T) {
	store := newTestMessageStore(t)
	if err := ensurePollSchema(store.db); err != nil {
		t.Fatal(err)
	}
	poll := storedPoll{MessageID: "P1", ChatJID: "1@g.us", RawChatJID: "1@g.us", RawSenderJID: "2@s.whatsapp.net",
		Question: "Q", Options: []string{"A", "B"}, SelectableCount: 1}
	if err := store.StorePoll(poll, time.Now()); err != nil {
		t.Fatal(err)
	}
	got, err := store.GetPollByMessageID("P1")
	if err != nil || got.Question != "Q" || len(got.Options) != 2 || got.RawSenderJID != "2@s.whatsapp.net" {
		t.Fatalf("poll %+v %v", got, err)
	}

	t0 := time.Unix(1000, 0)
	_ = store.StorePollVote("P1", "1@g.us", "x", []string{"A"}, t0)
	_ = store.StorePollVote("P1", "1@g.us", "x", []string{"B"}, t0.Add(time.Minute))
	// An older, out-of-order vote must not overwrite the newer one.
	_ = store.StorePollVote("P1", "1@g.us", "x", []string{"A"}, t0.Add(-time.Minute))
	votes, err := store.GetPollVotes("P1", "1@g.us")
	if err != nil || len(votes) != 1 || votes[0].Options[0] != "B" {
		t.Fatalf("votes %+v %v", votes, err)
	}
}

func TestMessageRefAndContentUpdate(t *testing.T) {
	store := newTestMessageStore(t)
	ts := time.Now()
	if err := store.StoreMessage("M1", "5511@s.whatsapp.net", "me", "olá", ts, true, "", "", "", nil, nil, nil, 0, ""); err != nil {
		t.Fatal(err)
	}
	ref, err := store.GetMessageRef("M1", "5511@s.whatsapp.net")
	if err != nil || !ref.IsFromMe || ref.Content != "olá" || ref.Deleted {
		t.Fatalf("ref %+v %v", ref, err)
	}
	_ = store.UpdateMessageContent("M1", "5511@s.whatsapp.net", "editado")
	_ = store.MarkMessageDeleted("M1", "5511@s.whatsapp.net", time.Now())
	ref, _ = store.GetMessageRef("M1", "5511@s.whatsapp.net")
	if ref.Content != "editado" || !ref.Deleted {
		t.Fatalf("after update %+v", ref)
	}
	if _, err := store.GetMessageRef("nope", "5511@s.whatsapp.net"); err == nil || !strings.Contains(err.Error(), "list_messages") {
		t.Fatalf("missing message error: %v", err)
	}
}

func TestSenderJIDForRef(t *testing.T) {
	client := &whatsmeow.Client{}
	dm := types.NewJID("5511", types.DefaultUserServer)
	if got := senderJIDForRef(client, dm, &storedMessageRef{Sender: "5511"}); got != dm {
		t.Fatalf("dm sender %v", got)
	}
	group := types.NewJID("123", types.GroupServer)
	if got := senderJIDForRef(client, group, &storedMessageRef{Sender: "5511999990000"}); got.Server != types.DefaultUserServer {
		t.Fatalf("phone sender %v", got)
	}
	if got := senderJIDForRef(client, group, &storedMessageRef{Sender: "123456789012345678"}); got.Server != types.HiddenUserServer {
		t.Fatalf("lid sender %v", got)
	}
}

func TestBuildDeleteForMe(t *testing.T) {
	chat := types.NewJID("5511", types.DefaultUserServer)
	patch := buildDeleteForMe(chat, chat, "M1", true, time.UnixMilli(42))
	idx := patch.Mutations[0].Index
	if idx[0] != appstate.IndexDeleteMessageForMe || idx[2] != "M1" || idx[3] != "1" || idx[4] != "0" {
		t.Fatalf("index %v", idx)
	}
	if patch.Mutations[0].Value.GetDeleteMessageForMeAction().GetMessageTimestamp() != 42 {
		t.Fatal("timestamp not set")
	}
	group := types.NewJID("1", types.GroupServer)
	sender := types.NewJID("5522", types.DefaultUserServer)
	if idx := buildDeleteForMe(group, sender, "M2", false, time.Now()).Mutations[0].Index; idx[4] != sender.String() || idx[3] != "0" {
		t.Fatalf("group index %v", idx)
	}
}

func TestParseParticipantsAndGroupJID(t *testing.T) {
	got, err := parseParticipants([]string{"+55 11 99999-0000", "123@lid", " "})
	if err != nil || len(got) != 2 || got[0].String() != "5511999990000@s.whatsapp.net" || got[1].Server != types.HiddenUserServer {
		t.Fatalf("participants %v %v", got, err)
	}
	for _, bad := range [][]string{{}, {"123"}, {"1@g.us"}} {
		if _, err := parseParticipants(bad); err == nil {
			t.Errorf("expected error for %v", bad)
		}
	}
	if j, err := parseGroupJID("120363"); err != nil || j.Server != types.GroupServer {
		t.Fatalf("group jid %v %v", j, err)
	}
	if _, err := parseGroupJID("1@s.whatsapp.net"); err == nil {
		t.Fatal("person JID accepted as group")
	}
	if participantErrorText(403) == "" || participantErrorText(0) != "" {
		t.Fatal("participant error text")
	}
}

func TestSummarizeGroupAdmin(t *testing.T) {
	me := types.NewJID("5511", types.DefaultUserServer)
	info := &types.GroupInfo{JID: types.NewJID("1", types.GroupServer)}
	info.Name = "Família"
	info.Participants = []types.GroupParticipant{
		{JID: types.NewJID("999", types.HiddenUserServer), PhoneNumber: me, IsAdmin: true},
		{JID: types.NewJID("5522", types.DefaultUserServer)},
	}
	s := summarizeGroup(info, me, true)
	if !s.IsAdmin || s.ParticipantCount != 2 || s.Participants[0].Phone != "5511" || s.Participants[1].Phone != "5522" {
		t.Fatalf("summary %+v", s)
	}
}

func TestNewsletterInviteCode(t *testing.T) {
	if code, ok := newsletterInviteCode("https://whatsapp.com/channel/0029VaABC?x=1"); !ok || code != "0029VaABC" {
		t.Fatalf("code %q %v", code, ok)
	}
	if _, ok := newsletterInviteCode("120363@newsletter"); ok {
		t.Fatal("jid is not a link")
	}
}

func TestNewsletterDownloadable(t *testing.T) {
	_, kind, ext, name := newsletterDownloadable(&waProto.Message{DocumentMessage: &waProto.DocumentMessage{FileName: proto.String("Edital.PDF")}})
	if kind != "document" || ext != ".pdf" || name != "Edital.PDF" {
		t.Fatalf("doc %s %s %s", kind, ext, name)
	}
	if dl, _, _, _ := newsletterDownloadable(&waProto.Message{Conversation: proto.String("x")}); dl != nil {
		t.Fatal("text has no media")
	}
}

func TestExtractTextContentPollAndLocation(t *testing.T) {
	poll := &waProto.Message{PollCreationMessageV3: &waProto.PollCreationMessage{
		Name:                   proto.String("Quando?"),
		Options:                []*waProto.PollCreationMessage_Option{{OptionName: proto.String("Hoje")}},
		SelectableOptionsCount: proto.Uint32(1),
	}}
	if got := extractTextContent(poll); got != "📊 Quando?\n• Hoje" {
		t.Fatalf("poll text %q", got)
	}
	loc := &waProto.Message{LocationMessage: &waProto.LocationMessage{
		DegreesLatitude: proto.Float64(-27.5), DegreesLongitude: proto.Float64(-48.5), Name: proto.String("Escritório"),
	}}
	if got := extractTextContent(loc); !strings.HasPrefix(got, "📍 Escritório (-27.500000") {
		t.Fatalf("location text %q", got)
	}
}
