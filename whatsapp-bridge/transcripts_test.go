package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentTranscriptionPersistsAcrossMessagesAndRestart(t *testing.T) {
	store := contextStore(t)
	digest := sha256.Sum256([]byte("voice"))
	key := currentTranscriptKey(hex.EncodeToString(digest[:]))
	var calls atomic.Int32
	recognize := func(context.Context, string) (transcript, error) {
		calls.Add(1)
		return transcript{Text: "um beijo", Model: "small", Backend: "cpu", Device: "cpu"}, nil
	}
	var wg sync.WaitGroup
	results := []object{{}, {}, {}}
	for _, result := range results {
		wg.Go(func() { store.transcribe(t.Context(), key, "voice.ogg", result, recognize) })
	}
	wg.Wait()
	if calls.Load() != 1 || results[0]["transcription_id"] == nil {
		t.Fatalf("expected exactly one transcription, got %v", results)
	}
	for _, r := range results {
		if r["transcription_id"] != results[0]["transcription_id"] {
			t.Fatal("different transcript IDs for identical audio")
		}
	}
	for _, id := range []string{"first", "forwarded"} {
		err := store.StoreMessage(id, "chat@g.us", "sender", "", time.Unix(1001, 0), false, "audio", "same.ogg", "", nil, digest[:], nil, 5)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := NewMessageStore(store.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	tx, err := reopened.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	reader := &reader{ctx: t.Context(), tx: tx}
	items, err := reader.rows(projection)
	if err != nil || len(items) != 2 {
		t.Fatalf("reading voice messages: %v (%v)", items, err)
	}
	if err := reader.enrich(items); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	for _, item := range items {
		media := item["media"].(object)
		if media["transcription_cached"] != true || media["sha256"] != key.digest ||
			media["transcription_id"] != results[0]["transcription_id"] || media["transcription"] != "um beijo" {
			t.Fatalf("missing cached result for repeated audio: %v", media)
		}
	}
	again := object{}
	reopened.transcribe(t.Context(), key, "copy.ogg", again, recognize)
	if calls.Load() != 1 || again["transcription_cached"] != true {
		t.Fatal("restart lost transcript")
	}
	key.language = "different"
	reopened.transcribe(t.Context(), key, "copy.ogg", object{}, recognize)
	key.selection = "different"
	reopened.transcribe(t.Context(), key, "copy.ogg", object{}, recognize)
	if calls.Load() != 3 {
		t.Fatal("changed language or model incorrectly reused the prior result")
	}
}

func TestTranscriptionFailureCanBeRetried(t *testing.T) {
	store := contextStore(t)
	key := currentTranscriptKey("retry")
	result := object{}
	store.transcribe(t.Context(), key, "test.ogg", result, func(context.Context, string) (transcript, error) {
		return transcript{}, errors.New("worker offline")
	})
	if result["transcription_error"] == nil || result["transcription_id"] != nil {
		t.Fatal("failed attempt returned a transcript ID")
	}
	retry := object{}
	store.transcribe(t.Context(), key, "test.ogg", retry, func(context.Context, string) (transcript, error) {
		return transcript{Model: "small", Text: "ok"}, nil
	})
	if retry["transcription_cached"] != false || retry["transcription_id"] == nil {
		t.Fatal("failure prevented retry")
	}
}
