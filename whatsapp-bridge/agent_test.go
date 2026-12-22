package main

import (
	"context"
	"encoding/json"
	"errors"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"
)

func fakeAccount(s *MessageStore) *bridgeMCP {
	b := &bridgeMCP{store: s}
	b.session.Store(&linkedSession{syncStatus: &syncTracker{}})
	return b
}
func readTool(t *testing.T, b *bridgeMCP, op, args string) object {
	t.Helper()
	res, err := b.call(t.Context(), op, json.RawMessage(args))
	if err != nil {
		t.Fatal(op, err)
	}
	return res.(object)
}
func addIncoming(t *testing.T, s *MessageStore, id, text string, at int64) {
	t.Helper()
	if err := s.StoreIncoming(id, "chat@g.us", "123@lid", time.Unix(at, 0), false, &waProto.Message{Conversation: &text}); err != nil {
		t.Fatal(err)
	}
}

func TestAgentEventsResumeAndGuard(t *testing.T) {
	s := contextStore(t)
	b := fakeAccount(s)
	cursor := readTool(t, b, "list_events", `{"cursor":"latest"}`)["next_cursor"].(string)
	addIncoming(t, s, "one", "hi", 100)
	if err := s.ingestFrom("history", "one", "chat@g.us", "123@lid", "", time.Unix(100, 0), false, &waProto.Message{Conversation: proto.String("hi")}); err != nil {
		t.Fatal(err)
	}
	if err := s.ingestFrom("history", "older", "chat@g.us", "123@lid", "", time.Unix(50, 0), false, &waProto.Message{Conversation: proto.String("old")}); err != nil {
		t.Fatal(err)
	}
	if err := s.checkGuard(t.Context(), "chat@g.us", cursor); err == nil {
		t.Fatal("stale send allowed")
	}
	if err := s.checkGuard(t.Context(), "other@g.us", cursor); err != nil {
		t.Fatal(err)
	}
	first, err := s.readEvents(t.Context(), eventQuery{Cursor: cursor, Limit: 1}, false)
	if err != nil || first["has_more"] != true || first["events"].([]object)[0]["message_id"] != "one" {
		t.Fatal(first, err)
	}
	s.Close()
	reopened, err := NewMessageStore(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	next, err := reopened.readEvents(t.Context(), eventQuery{Cursor: first["next_cursor"].(string)}, true)
	if err != nil || len(next["events"].([]object)) != 1 || next["events"].([]object)[0]["source"] != "history" {
		t.Fatal(next, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := reopened.readEvents(ctx, eventQuery{Cursor: "latest"}, true); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestObservedEditRevokeAndMediaLifetime(t *testing.T) {
	s := contextStore(t)
	b := fakeAccount(s)
	addIncoming(t, s, "m", "old", 100)
	cli := &whatsmeow.Client{}
	jid := types.NewJID("chat", types.GroupServer)
	edit := cli.BuildEdit(jid, "m", &waProto.Message{Conversation: proto.String("new")})
	if err := s.StoreIncoming("edit", "chat@g.us", "123@lid", time.Now(), false, edit); err != nil {
		t.Fatal(err)
	}
	addIncoming(t, s, "m", "old", 100)
	if readTool(t, b, "list_messages", `{"query":"new"}`)["matched_count"] != 1 {
		t.Fatal("edit lost")
	}
	if err := s.revise(change{Chat: "chat@g.us", Kind: "revoked", ID: "m", At: time.Now()}, "", true); err != nil {
		t.Fatal(err)
	}
	addIncoming(t, s, "m", "old", 100)
	private := &waProto.Message{ViewOnceMessage: &waProto.FutureProofMessage{Message: &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("private")}}}}
	if err := s.StoreIncoming("pic", "chat@g.us", "123@lid", time.Now(), false, private); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, _, _, _, err := s.GetMediaInfo("pic", "chat@g.us"); err == nil {
		t.Fatal("view once downloadable")
	}
	if page := readTool(t, b, "list_messages", "{}"); page["matched_count"] != 0 {
		t.Fatal(page)
	}
	if _, err := b.call(t.Context(), "get_message_context", []byte(`{"message_id":"m"}`)); err == nil {
		t.Fatal("deleted item exposed")
	}
}

func TestReadBoundaryAndGroupReceipts(t *testing.T) {
	s := contextStore(t)
	b := fakeAccount(s)
	addIncoming(t, s, "one", "hi", 100)
	addIncoming(t, s, "two", "hello", 101)
	if err := s.flag(change{Chat: "chat@g.us", ID: "one", Kind: "read_marker", At: time.Now()}, "marked_unread", false, 100); err != nil {
		t.Fatal(err)
	}
	rows, err := b.call(t.Context(), "list_chats", []byte(`{"filter":"unread"}`))
	if err != nil || len(rows.([]object)) != 1 || rows.([]object)[0]["unread_count"] != int64(1) {
		t.Fatal(rows, err)
	}
	for _, sender := range []string{"10", "11", "11"} {
		err = s.observeChange(&events.Receipt{MessageSource: types.MessageSource{Chat: types.NewJID("chat", types.GroupServer), Sender: types.NewJID(sender, types.HiddenUserServer)}, MessageIDs: []string{"one"}, Timestamp: time.Unix(200, 0), Type: types.ReceiptTypeRead})
		if err != nil {
			t.Fatal(err)
		}
	}
	res := readTool(t, b, "get_message_info", `{"chat_jid":"chat@g.us","message_id":"one"}`)
	if len(res["receipts"].([]object)) != 2 {
		t.Fatal(res)
	}
}

func TestStructuredSendAndFilters(t *testing.T) {
	s := contextStore(t)
	b := fakeAccount(s)
	fields := richFields{Kind: "poll", Name: "When?", Choices: []string{"A", "B"}, Selectable: 1}
	fake := new(fakeSend)
	req := SendMessageRequest{Recipient: "chat@g.us", Key: "poll", richFields: fields}
	result, err := s.send(t.Context(), req, fake, types.NewJID("1", "lid"), func() bool { return true })
	if err != nil || result["success"] != true {
		t.Fatal(result, err)
	}
	if err := s.attribute(change{Kind: "star", Chat: "chat@g.us", ID: "sent1", At: time.Now()}, "star", true); err != nil {
		t.Fatal(err)
	}
	if res := readTool(t, b, "list_messages", `{"message_type":"poll","starred":true}`); res["matched_count"] != 1 {
		t.Fatal(res)
	}
	if res := readTool(t, b, "get_message_info", `{"chat_jid":"chat@g.us","message_id":"sent1"}`); len(res["attributes"].([]object)) != 2 {
		t.Fatal(res)
	}
	addIncoming(t, s, "hi", "hello", 200)
	preview := readTool(t, b, "reply_privately", `{"source_chat_jid":"chat@g.us","source_message_id":"hi","message":"hey","preview":true}`)
	if preview["chat_jid"] != "123@lid" {
		t.Fatal(preview)
	}
}
func TestScopes(t *testing.T) {
	rules := delegation{Scopes: []string{"read", "write"}, WriteChats: []string{"123@lid"}}
	if rules.authorize("group_action", object{"chat_jid": "123@lid"}) == nil || rules.authorize("send_message", object{"recipient": "other@lid"}) == nil {
		t.Fatal("unexpected grant")
	}
	if err := rules.authorize("send_message", object{"recipient": "123@lid"}); err != nil {
		t.Fatal(err)
	}
}

func TestWaitForMatchingChange(t *testing.T) {
	s := contextStore(t)
	started, err := s.readEvents(t.Context(), eventQuery{Cursor: "latest"}, false)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		page, err := s.readEvents(ctx, eventQuery{Cursor: started["next_cursor"].(string), Chat: "chat@g.us", Kind: "message", Timeout: 2}, true)
		if err == nil && len(page["events"].([]object)) != 1 {
			err = errors.New("wait missed event")
		}
		done <- err
	}()
	addIncoming(t, s, "wanted", "hi", 900)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestVoteAndLabels(t *testing.T) {
	s := contextStore(t)
	raw := (&whatsmeow.Client{}).BuildPollCreation("Lunch?", []string{"One", "Two"}, 1)
	if err := s.StoreIncoming("poll", "chat@g.us", "123@lid", time.Unix(20, 0), false, raw); err != nil {
		t.Fatal(err)
	}
	if err := s.vote("chat@g.us", "poll", "234@lid", time.Unix(30, 0), whatsmeow.HashPollOptions([]string{"Two"})); err != nil {
		t.Fatal(err)
	}
	var value string
	if err := s.db.QueryRow("SELECT value FROM attributes WHERE name='vote:234@lid'").Scan(&value); err != nil || value != `["Two"]` {
		t.Fatal(value, err)
	}
	if err := s.attribute(change{Kind: "label", Chat: "chat@g.us", ID: "poll", At: time.Now()}, "label:3", true); err != nil {
		t.Fatal(err)
	}
	res := readTool(t, fakeAccount(s), "list_messages", `{"label_id":"3"}`)
	if res["matched_count"] != 1 {
		t.Fatal(res)
	}
}

func TestSameSecondReadBoundary(t *testing.T) {
	s := contextStore(t)
	addIncoming(t, s, "z", "first", 100)
	addIncoming(t, s, "a", "later", 100)
	err := s.flag(change{Chat: "chat@g.us", ID: "z", Kind: "read_marker", At: time.Now()}, "marked_unread", false, 100)
	if err != nil {
		t.Fatal(err)
	}
	var pending int
	if err := s.db.QueryRow("SELECT observed_unread FROM inbox WHERE jid='chat@g.us'").Scan(&pending); err != nil || pending != 1 {
		t.Fatal(err, pending)
	}
}

func TestMentionUsesAccountRatherThanDeviceAddress(t *testing.T) {
	s := contextStore(t)
	b := fakeAccount(s)
	lid := types.NewJID("777", types.HiddenUserServer)
	lid.Device = 42
	b.session.Load().client = &whatsmeow.Client{Store: &store.Device{LID: lid}}
	msg := &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("@777"), ContextInfo: &waProto.ContextInfo{MentionedJID: []string{"777@lid"}}}}
	if err := s.StoreIncoming("m", "chat@g.us", "123@lid", time.Unix(300, 0), false, msg); err != nil {
		t.Fatal(err)
	}
	res := readTool(t, b, "list_messages", `{"filter":"mentions"}`)
	if res["matched_count"] != 1 {
		t.Fatal(res)
	}
	inbox := readTool(t, b, "list_chats", `{"filter":"mentions","with_status":true}`)
	if len(inbox["result"].([]object)) != 1 || inbox["sync_status"].(object)["unread_baselines_unknown"] != 1 {
		t.Fatal(inbox)
	}
}
