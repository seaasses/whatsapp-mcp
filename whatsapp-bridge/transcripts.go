package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Bump when decoding or preprocessing changes should invalidate prior results.
const transcriptVersion = 1

const transcriptSchema = `CREATE TABLE IF NOT EXISTS audio_transcripts (
	id TEXT PRIMARY KEY NOT NULL,
	sha256 TEXT NOT NULL,
	language TEXT NOT NULL,
	model_selection TEXT NOT NULL,
	version INTEGER NOT NULL,
	transcription TEXT NOT NULL,
	model TEXT NOT NULL,
	backend TEXT NOT NULL,
	device TEXT NOT NULL,
	created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP,
	UNIQUE(sha256, language, model_selection, version)
)`

type transcriptKey struct {
	digest, language, selection string
}

func currentTranscriptKey(digest string) transcriptKey {
	language := os.Getenv("WHISPER_LANGUAGE")
	if language == "" {
		language = "pt"
	}
	model := os.Getenv("WHISPER_MODEL")
	if model == "" {
		model = "auto"
	}
	return transcriptKey{digest, language, model}
}

type transcript struct {
	ID      string `json:"transcription_id"`
	Text    string `json:"transcription"`
	Model   string `json:"whisper_model"`
	Backend string `json:"whisper_backend"`
	Device  string `json:"whisper_device"`
	Error   string `json:"transcription_error"`
}

func (t transcript) attach(result object, cached bool) {
	result["transcription"] = t.Text
	result["whisper_model"] = t.Model
	result["whisper_backend"] = t.Backend
	result["whisper_device"] = t.Device
	result["transcription_cached"] = cached
	if t.ID != "" {
		result["transcription_id"] = t.ID
	}
}

type transcriptReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (k transcriptKey) lookup(ctx context.Context, db transcriptReader) (transcript, error) {
	var t transcript
	err := db.QueryRowContext(ctx, `SELECT id, transcription, model, backend, device
		FROM audio_transcripts WHERE sha256=? AND language=? AND model_selection=? AND version=?`,
		k.digest, k.language, k.selection, transcriptVersion).Scan(&t.ID, &t.Text, &t.Model, &t.Backend, &t.Device)
	return t, err
}

func runWhisper(ctx context.Context, path string) (transcript, error) {
	dir := "../whisper-worker"
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	raw, err := exec.CommandContext(ctx, filepath.Join(dir, ".venv/bin/python"), filepath.Join(dir, "transcription.py"), "--file", path).Output()
	var t transcript
	if err != nil || json.Unmarshal(raw, &t) != nil {
		return transcript{}, errors.New("Whisper unavailable; check Python environment and model")
	}
	if t.Error != "" {
		return transcript{}, errors.New(t.Error)
	}
	if t.Model == "" || strings.TrimSpace(t.Text) == "" {
		return transcript{}, errors.New("Whisper returned no usable speech")
	}
	return t, nil
}

func (s *MessageStore) transcribe(ctx context.Context, key transcriptKey, path string, result object, recognize func(context.Context, string) (transcript, error)) {
	// A hit need not queue behind a long recording. On a miss, recheck under
	// the account lock before submitting work to the serial Whisper worker.
	t, err := key.lookup(ctx, s.db)
	if errors.Is(err, sql.ErrNoRows) {
		select {
		case s.transcriptQueue <- struct{}{}:
			defer func() { <-s.transcriptQueue }()
		case <-ctx.Done():
			result["transcription_error"] = ctx.Err().Error()
			return
		}
		t, err = key.lookup(ctx, s.db)
	}
	if err == nil {
		t.attach(result, true)
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		result["transcription_error"] = "Could not read transcript cache: " + err.Error()
		return
	}
	t, err = recognize(ctx, path)
	if err != nil {
		result["transcription_error"] = err.Error()
		return
	}
	id := rand.Text()
	_, err = s.db.ExecContext(ctx, `INSERT INTO audio_transcripts
		(id,sha256,language,model_selection,version,transcription,model,backend,device)
		VALUES (?,?,?,?,?,?,?,?,?)`, id, key.digest, key.language, key.selection, transcriptVersion,
		t.Text, t.Model, t.Backend, t.Device)
	if err != nil {
		result["transcription_cache_error"] = err.Error()
	} else {
		t.ID = id
	}
	t.attach(result, false)
}
