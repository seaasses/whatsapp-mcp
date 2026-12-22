package main

import (
	"encoding/json"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waHistory "go.mau.fi/whatsmeow/proto/waHistorySync"
	waWeb "go.mau.fi/whatsmeow/proto/waWeb"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
	"google.golang.org/protobuf/proto"
	"testing"
	"time"
)

func contextStore(t *testing.T) *MessageStore {
	t.Helper()
	t.Chdir(t.TempDir())
	store, err := NewMessageStore("store")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.StoreChat("chat@g.us", "Test", time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestReplyMetadataSurvivesWrappedMediaAndReplay(t *testing.T) {
	store := contextStore(t)
	msg := &waProto.Message{EphemeralMessage: &waProto.FutureProofMessage{Message: &waProto.Message{
		DocumentWithCaptionMessage: &waProto.FutureProofMessage{Message: &waProto.Message{
			DocumentMessage: &waProto.DocumentMessage{Caption: proto.String("report caption"), FileName: proto.String("report.pdf"),
				ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("parent"), Participant: proto.String("author@lid"),
					MentionedJID: []string{"member@lid"}, IsForwarded: proto.Bool(true),
					QuotedMessage: &waProto.Message{ImageMessage: &waProto.ImageMessage{Caption: proto.String("quoted image")}}},
			},
		}},
	}}}
	for i := 0; i < 2; i++ {
		if err := store.StoreIncoming("reply", "chat@g.us", "author@lid", time.Unix(1001, 0), false, msg); err != nil {
			t.Fatal(err)
		}
	}
	// Schema initialization is additive and repeatable against populated databases.
	if err := store.initContextSchema(); err != nil {
		t.Fatal(err)
	}
	var raw, content, media string
	if err := store.db.QueryRow("SELECT metadata_json FROM message_metadata WHERE id='reply'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var meta MessageMetadata
	if err := json.Unmarshal([]byte(raw), &meta); err != nil {
		t.Fatal(err)
	}
	if meta.ReplyTo == nil || meta.ReplyTo.ID != "parent" || meta.ReplyTo.ChatJID != "chat@g.us" || meta.ReplyTo.Quoted.Content != "quoted image" || !meta.IsForwarded || !meta.IsEphemeral || len(meta.Mentions) != 1 {
		t.Fatalf("bad metadata: %+v", meta)
	}
	if err := store.db.QueryRow("SELECT content, media_type FROM messages WHERE id='reply'").Scan(&content, &media); err != nil {
		t.Fatal(err)
	}
	if content != "report caption" || media != "document" {
		t.Fatalf("lost caption or media: %s %s", content, media)
	}
	var count int
	store.db.QueryRow("SELECT count(*) FROM messages").Scan(&count)
	if count != 1 {
		t.Fatalf("replay duplicated message: %d", count)
	}
}

func TestQuoteContextDoesNotLeakIntoReply(t *testing.T) {
	_, meta := extractMessageMetadata(&waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{
		Text: proto.String("reply"), ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("parent"), RemoteJID: proto.String("other@lid"),
			QuotedMessage: &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("quoted"),
				ContextInfo: &waProto.ContextInfo{IsForwarded: proto.Bool(true), MentionedJID: []string{"someone@lid"}},
			}},
		},
	}}, "chat@g.us")
	if meta.IsForwarded || len(meta.Mentions) != 0 || meta.ReplyTo.ChatJID != "other@lid" {
		t.Fatalf("context leaked: %+v", meta)
	}
}

func TestReactionRemovalCannotBeResurrectedByHistory(t *testing.T) {
	store := contextStore(t)
	for _, update := range []struct {
		emoji string
		ts    int64
	}{{"👍", 100}, {"", 300}, {"❤️", 200}} {
		msg := &waProto.Message{ReactionMessage: &waProto.ReactionMessage{Key: &waProto.MessageKey{ID: proto.String("parent")}, Text: proto.String(update.emoji), SenderTimestampMS: proto.Int64(update.ts)}}
		if err := store.StoreIncoming("reaction", "chat@g.us", "author@lid", time.Unix(1, 0), false, msg); err != nil {
			t.Fatal(err)
		}
	}
	var emoji string
	var count int
	store.db.QueryRow("SELECT emoji FROM message_reactions").Scan(&emoji)
	store.db.QueryRow("SELECT count(*) FROM messages").Scan(&count)
	if emoji != "" || count != 0 {
		t.Fatalf("reaction resurrected or became text: emoji=%q count=%d", emoji, count)
	}
}

func TestLegacyMessageRemainsUnknownAndChatTimeDoesNotRegress(t *testing.T) {
	store := contextStore(t)
	if err := store.StoreMessage("old", "chat@g.us", "sender", "legacy", time.Unix(900, 0), false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.StoreChat("chat@g.us", "Test", time.Unix(800, 0)); err != nil {
		t.Fatal(err)
	}
	if err := store.initContextSchema(); err != nil {
		t.Fatal(err)
	}
	var stamp time.Time
	var count int
	store.db.QueryRow("SELECT last_message_time FROM chats").Scan(&stamp)
	store.db.QueryRow("SELECT count(*) FROM message_metadata").Scan(&count)
	if stamp.Unix() != 1000 || count != 0 {
		t.Fatalf("legacy data changed: %v count=%d", stamp, count)
	}
}

func TestLiveAndHistoryCaptureIdenticalReplyContext(t *testing.T) {
	store := contextStore(t)
	raw := &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("yes"),
		ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("parent"), Participant: proto.String("author@lid"),
			QuotedMessage: &waProto.Message{Conversation: proto.String("question")}}}}
	client := &whatsmeow.Client{}
	logger := waLog.Noop
	handleMessage(client, store, &events.Message{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: types.NewJID("chat", "g.us"), Sender: types.NewJID("author", "lid")},
		ID:            "live", Timestamp: time.Unix(1001, 0)}, Message: raw, RawMessage: raw}, logger)
	handleHistorySync(client, store, &events.HistorySync{Data: &waHistory.HistorySync{
		Conversations: []*waHistory.Conversation{{ID: proto.String("chat@g.us"), Messages: []*waHistory.HistorySyncMsg{{
			Message: &waWeb.WebMessageInfo{Key: &waProto.MessageKey{ID: proto.String("history"), Participant: proto.String("author@lid")},
				MessageTimestamp: proto.Uint64(1001), Message: raw},
		}}}},
	}}, logger)
	var live, history, sender string
	if err := store.db.QueryRow("SELECT metadata_json FROM message_metadata WHERE id='live'").Scan(&live); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("SELECT metadata_json FROM message_metadata WHERE id='history'").Scan(&history); err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRow("SELECT sender FROM messages WHERE id='history'").Scan(&sender); err != nil {
		t.Fatal(err)
	}
	if live != history || sender != "author@lid" {
		t.Fatalf("ingestion paths differ: %s %s %s", live, history, sender)
	}
}

func TestPartialReplayAndHistoryWithIncompleteFirstItem(t *testing.T) {
	s := contextStore(t)
	web := &waWeb.WebMessageInfo{Key: &waProto.MessageKey{ID: proto.String("valid")}, Participant: proto.String("author@lid"), MessageTimestamp: proto.Uint64(1001), Message: &waProto.Message{ExtendedTextMessage: &waProto.ExtendedTextMessage{Text: proto.String("hello"), ContextInfo: &waProto.ContextInfo{StanzaID: proto.String("parent"), MentionedJID: []string{"someone@lid"}}}}}
	batch := &waHistory.Conversation{ID: proto.String("chat@g.us"), Messages: []*waHistory.HistorySyncMsg{{Message: &waWeb.WebMessageInfo{}}, {Message: web}}}
	sync := &events.HistorySync{Data: &waHistory.HistorySync{Conversations: []*waHistory.Conversation{batch}}}
	handleHistorySync(&whatsmeow.Client{}, s, sync, waLog.Noop)
	var sender string
	if err := s.db.QueryRow("SELECT sender FROM messages WHERE id='valid'").Scan(&sender); err != nil || sender != "author@lid" {
		t.Fatal(err, sender)
	}
	if err := s.StoreIncoming("valid", "chat@g.us", sender, time.Unix(1001, 0), false, &waProto.Message{Conversation: proto.String("hello")}); err != nil {
		t.Fatal(err)
	}
	var data string
	var m MessageMetadata
	if err := s.db.QueryRow("SELECT metadata_json FROM message_metadata WHERE id='valid'").Scan(&data); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(data), &m); err != nil || m.ReplyTo == nil || m.ReplyTo.ID != "parent" || len(m.Mentions) != 1 {
		t.Fatal(err, m)
	}
}

func TestWriteUnderReadSnapshotAndRollback(t *testing.T) {
	s := contextStore(t)
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil {
		t.Fatal(err)
	}
	write := func(id string, ts int64) error {
		return s.ingest(id, "chat@g.us", "author@lid", "", time.Unix(ts, 0), false, &waProto.Message{Conversation: proto.String("hello")})
	}
	if err := write("ok", 1001); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil || n != 0 {
		t.Fatal("snapshot changed", err)
	}
	tx.Rollback()
	if _, err := s.db.Exec("CREATE TRIGGER reject_metadata BEFORE INSERT ON message_metadata BEGIN SELECT RAISE(ABORT,'test failure'); END"); err != nil {
		t.Fatal(err)
	}
	if err := write("rollback", 1002); err == nil {
		t.Fatal("missing failure")
	}
	var stamp time.Time
	if err := s.db.QueryRow("SELECT last_message_time FROM chats").Scan(&stamp); err != nil || stamp.Unix() != 1001 {
		t.Fatal(err, stamp)
	}
	if err := s.db.QueryRow("SELECT count(*) FROM messages").Scan(&n); err != nil || n != 1 {
		t.Fatal(err, n)
	}
}
