package main

import (
	"context"
	"testing"
	"time"
)

func TestNicknameAndExactIdentity(t *testing.T) {
	s := contextStore(t)
	for _, jid := range []string{"123@lid", "555@s.whatsapp.net"} {
		if err := s.StoreChat(jid, "Profile", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	_, err := s.db.Exec(`INSERT INTO contact_names(jid,other_jid,full_name) VALUES
 ('123@lid','555@s.whatsapp.net','Nome'),('555@s.whatsapp.net','123@lid','Nome')`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.setNickname(t.Context(), "123@lid", "Apelido"); err != nil {
		t.Fatal(err)
	}
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM directory WHERE name='Apelido'").Scan(&count); err != nil || count != 2 {
		t.Fatal(err, count)
	}
	if _, err = s.setNickname(t.Context(), "555@s.whatsapp.net", ""); err != nil {
		t.Fatal(err)
	}
	if err = s.db.QueryRow("SELECT count(*) FROM directory WHERE name='Nome'").Scan(&count); err != nil || count != 2 {
		t.Fatal(err, count)
	}
}

func TestBackfillTrackingUsesRequestedChat(t *testing.T) {
	s := contextStore(t)
	_, err := s.db.Exec(`INSERT INTO history_requests(request_id,chat_jid,anchor_id,anchor_time,lower_bound,requested_count) VALUES('req','chat@g.us','anchor',?,'',50)`, time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.backfillStatus(t.Context(), "other@g.us", "req"); err == nil {
		t.Fatal("cross-chat batch")
	}
	if err := s.StoreMessage("old", "chat@g.us", "sender", "old", time.Unix(999, 0), false, "", "", "", nil, nil, nil, 0); err != nil {
		t.Fatal(err)
	}
	status, err := s.backfillStatus(t.Context(), "chat@g.us", "req")
	if err != nil || status["older_messages"] != 1 || status["state"] != "progress" {
		t.Fatal(status, err)
	}
}

func TestCancelledTranscriptionQueue(t *testing.T) {
	s := contextStore(t)
	s.transcriptQueue <- struct{}{}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	out := object{}
	s.transcribe(ctx, currentTranscriptKey("new"), "unused", out, func(context.Context, string) (transcript, error) {
		t.Fatal("cancelled request invoked worker")
		return transcript{}, nil
	})
	if out["transcription_error"] == nil {
		t.Fatal(out)
	}
}

func TestStorageRepairTracksSpecificMessage(t *testing.T) {
	tracker := &syncTracker{}
	key := messageKey{"a", "one"}
	tracker.messageProcessed(key, context.DeadlineExceeded)
	tracker.messageProcessed(messageKey{"b", "one"}, nil)
	if tracker.snapshot(true, true)["pending_storage_errors"] != 1 {
		t.Fatal("cleared wrong write")
	}
	tracker.messageProcessed(key, nil)
	status := tracker.snapshot(true, true)
	if status["pending_storage_errors"] != 0 || status["last_storage_error_at"] == nil {
		t.Fatal(status)
	}
}
