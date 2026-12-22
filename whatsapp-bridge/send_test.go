package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type fakeSend struct {
	count atomic.Int32
	msg   *waProto.Message
	err   error
}

func (f *fakeSend) GenerateMessageID() string { return "sent1" }

func (f *fakeSend) Upload(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	return whatsmeow.UploadResponse{}, nil
}

func (f *fakeSend) SendMessage(ctx context.Context, jid types.JID, msg *waProto.Message, opts ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	f.count.Add(1)
	f.msg = msg
	return whatsmeow.SendResponse{ID: opts[0].ID, Timestamp: time.Unix(2000, 0)}, f.err
}

func TestQuotedSendPreviewAndRetry(t *testing.T) {
	store := contextStore(t)
	if err := store.StoreIncoming("original", "chat@g.us", "555@lid", time.Unix(1200, 0), false, &waProto.Message{Conversation: proto.String("Amanhã?")}); err != nil {
		t.Fatal(err)
	}
	fake := new(fakeSend)
	own := types.NewJID("123", types.DefaultUserServer)
	req := SendMessageRequest{Recipient: "chat@g.us", ReplyChat: "chat@g.us", ReplyID: "original", Message: "Sim", Preview: true}
	ready := func() bool { return true }
	preview, err := store.send(t.Context(), req, fake, own, ready)
	if err != nil || preview["state"] != "preview" || fake.count.Load() != 0 || preview["recipient_name"] != "Test" {
		t.Fatal(preview, err)
	}
	req.Key = preview["idempotency_key"].(string)
	req.Preview = false
	bad := req
	bad.Recipient = "other@g.us"
	if _, err = store.send(t.Context(), bad, fake, own, ready); err == nil {
		t.Fatal("cross-chat quote accepted")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.send(ctx, req, fake, own, ready); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if fake.count.Load() != 0 {
		t.Fatal("dispatched on cancel")
	}
	var callers sync.WaitGroup
	for range 6 {
		callers.Go(func() { store.send(t.Context(), req, fake, own, ready) })
	}
	callers.Wait()
	if fake.count.Load() != 1 {
		t.Fatalf("%d sends", fake.count.Load())
	}
	quote := fake.msg.GetExtendedTextMessage().GetContextInfo()
	if quote.GetParticipant() != "555@lid" || quote.GetStanzaID() != "original" || quote.GetQuotedMessage().GetConversation() != "Amanhã?" {
		t.Fatal(quote)
	}
	b := &bridgeMCP{store: store}
	b.session.Store(&linkedSession{syncStatus: &syncTracker{}})
	result, err := b.call(t.Context(), "list_messages", []byte(`{"limit":1,"include_context":false}`))
	if err != nil {
		t.Fatal(err)
	}
	sent := result.(object)["messages"].([]object)[0]
	if sent["id"] != "sent1" || sent["reply_to"].(object)["resolution"] != "stored" {
		t.Fatal(sent)
	}
	retry, err := store.send(t.Context(), req, fake, own, ready)
	if err != nil || retry["replayed"] != true || retry["state"] != "confirmed" || fake.count.Load() != 1 {
		t.Fatal(retry, err)
	}
	req.Message = "different"
	if _, err = store.send(t.Context(), req, fake, own, ready); err == nil {
		t.Fatal("accepted a conflicting key")
	}
}

func TestUncertainDeliveryPersistsAndReconciles(t *testing.T) {
	store := contextStore(t)
	fake := &fakeSend{err: context.DeadlineExceeded}
	req := SendMessageRequest{Recipient: "123@lid", Message: "Oi", Key: "same"}
	own := types.NewJID("1234", types.HiddenUserServer)
	send := func() object {
		result, err := store.send(t.Context(), req, fake, own, func() bool { return true })
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	if send()["state"] != "unknown" {
		t.Fatal("missed unknown state")
	}
	store.Close()
	var err error
	store, err = NewMessageStore(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if send()["state"] != "unknown" || fake.count.Load() != 1 {
		t.Fatal("retried uncertain outcome")
	}
	if err := store.StoreIncoming("sent1", "123@lid", own.String(), time.Now(), true, fake.msg); err != nil {
		t.Fatal(err)
	}
	if send()["state"] != "confirmed" {
		t.Fatal("missed later confirmation")
	}
}

func TestMediaQuote(t *testing.T) {
	file := filepath.Join(t.TempDir(), "report.pdf")
	if err := os.WriteFile(file, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	quote := &waProto.ContextInfo{StanzaID: proto.String("p")}
	msg, err := outgoingMessage(t.Context(), new(fakeSend), SendMessageRequest{MediaPath: file}, quote)
	if err != nil || msg.GetDocumentMessage().GetContextInfo().GetStanzaID() != "p" {
		t.Fatal(msg, err)
	}
}
