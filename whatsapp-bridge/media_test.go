package main

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestExtractDirectPathFromURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			name: "signed media URL",
			url:  "https://mmg.whatsapp.net/v/t62/file.enc?ccb=11-4&oh=signature&oe=123",
			want: "/v/t62/file.enc?ccb=11-4&oh=signature&oe=123",
		},
		{
			name: "escaped path and query remain unchanged",
			url:  "https://media.example.com/file%2Fname.enc?token=a%2Bb%3D&token=second#fragment",
			want: "/file%2Fname.enc?token=a%2Bb%3D&token=second",
		},
		{
			name: "direct path",
			url:  "/v/t62/file.enc?oh=signature",
			want: "/v/t62/file.enc?oh=signature",
		},
		{
			name: "URL without query",
			url:  "https://mmg.whatsapp.net/v/t62/file.enc",
			want: "/v/t62/file.enc",
		},
		{
			name: "malformed URL",
			url:  "https://mmg.whatsapp.net/file%zz.enc",
			want: "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractDirectPathFromURL(tt.url); got != tt.want {
				t.Errorf("extractDirectPathFromURL() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestMediaCollisionDoesNotReuseAnotherMessagesBytes(t *testing.T) {
	dir := t.TempDir()
	chat := "test@lid"
	legacy := "audio_20261218_174902.ogg"
	if err := os.Mkdir(filepath.Join(dir, chat), 0700); err != nil {
		t.Fatal(err)
	}
	first := []byte("aaaa")
	second := []byte("bbbb") // deliberately the same size
	firstHash, secondHash := sha256.Sum256(first), sha256.Sum256(second)
	original := filepath.Join(dir, chat, legacy)
	if err := os.WriteFile(original, first, 0600); err != nil {
		t.Fatal(err)
	}
	offline := func() ([]byte, error) { return nil, errors.New("offline") }
	if _, err := cachedMedia(dir, chat, "audio", legacy, secondHash[:], 4, offline); err == nil {
		t.Fatal("a different voice note was returned when download failed")
	}
	path2, err := cachedMedia(dir, chat, "audio", legacy, secondHash[:], 4, func() ([]byte, error) { return second, nil })
	if err != nil {
		t.Fatal(err)
	}
	path1, err := cachedMedia(dir, chat, "audio", legacy, firstHash[:], 4, offline)
	if err != nil {
		t.Fatal(err)
	}
	if path1 == path2 {
		t.Fatal("different media share a cache path")
	}
	for path, want := range map[string]string{path1: "aaaa", path2: "bbbb", original: "aaaa"} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Fatalf("%s: expected %s, got %q (%v)", path, want, got, err)
		}
	}
	if err := os.WriteFile(path2, first, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := cachedMedia(dir, chat, "audio", legacy, secondHash[:], 4, offline); err == nil {
		t.Fatal("corrupted cached bytes were returned")
	}
}

func TestInvalidDownloadNeverBecomesCachedMedia(t *testing.T) {
	dir := t.TempDir()
	digest := sha256.Sum256([]byte("good"))
	for _, length := range []uint64{4, 9} {
		_, err := cachedMedia(dir, "test@lid", "document", "a.pdf", digest[:], length, func() ([]byte, error) {
			if length == 4 {
				return []byte("oops"), nil
			}
			return []byte("good"), nil
		})
		if err == nil {
			t.Fatal("download accepted with incorrect hash or size")
		}
	}
	files, err := os.ReadDir(filepath.Join(dir, "test@lid", "media-v2"))
	if err != nil || len(files) != 0 {
		t.Fatalf("partial media was left behind: %v, %v", files, err)
	}
}
