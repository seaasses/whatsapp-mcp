package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Keep the sender's document name for display only. The local name always
// comes from the expected plaintext digest and a safe extension.
func mediaCacheName(kind, original string, digest []byte) string {
	if len(digest) != sha256.Size {
		return ""
	}
	var ext string
	switch kind {
	case "audio":
		ext = ".ogg"
	case "image":
		ext = ".jpg"
	case "sticker":
		ext = ".webp"
	case "video":
		ext = ".mp4"
	case "document":
		ext = filepath.Ext(filepath.Base(original))
		if len(ext) > 20 || strings.ContainsAny(ext, "/\\\x00") {
			ext = ""
		}
	default:
		return ""
	}
	return kind + "_" + hex.EncodeToString(digest) + ext
}

func verifiedMedia(path string, digest []byte, length uint64) bool {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || (length != 0 && uint64(info.Size()) != length) {
		return false
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	return err == nil && bytes.Equal(hash.Sum(nil), digest)
}

// Only publish a complete, verified file. Concurrent downloads of the same
// digest may replace each other with identical bytes.
func publishMedia(path string, source io.Reader, digest []byte, length uint64) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".media-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(tmp, hash), source)
	closeErr := tmp.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if (length != 0 && uint64(n) != length) || !bytes.Equal(hash.Sum(nil), digest) {
		return errors.New("media does not match the message's SHA-256 or size")
	}
	return os.Rename(tmp.Name(), path)
}

func cachedMedia(storeDir, chatJID, kind, original string, digest []byte, length uint64, download func() ([]byte, error)) (string, error) {
	name := mediaCacheName(kind, original, digest)
	if name == "" {
		return "", errors.New("missing valid media SHA-256 or unsupported media type")
	}
	chat := strings.ReplaceAll(chatJID, ":", "_")
	if !filepath.IsLocal(chat) || chat == "." || filepath.Base(chat) != chat {
		return "", errors.New("invalid chat directory")
	}
	dir, err := filepath.Abs(filepath.Join(storeDir, chat))
	if err != nil {
		return "", err
	}
	cacheDir := filepath.Join(dir, "media-v2")
	if err := os.MkdirAll(cacheDir, 0700); err != nil {
		return "", err
	}
	path := filepath.Join(cacheDir, name)
	if verifiedMedia(path, digest, length) {
		return path, nil
	}

	// Old imports can share a timestamp or a user-provided filename.
	// Copy only the matching bytes, leaving the original available to its owner.
	if original != "" && filepath.Base(original) == original && filepath.IsLocal(original) && original != "." {
		old := filepath.Join(dir, original)
		if info, err := os.Lstat(old); err == nil && info.Mode().IsRegular() &&
			(length == 0 || uint64(info.Size()) == length) {
			if file, err := os.Open(old); err == nil {
				err = publishMedia(path, file, digest, length)
				file.Close()
				if err == nil {
					return path, nil
				}
			}
		}
	}

	data, err := download()
	if err != nil {
		return "", fmt.Errorf("failed to download media: %w", err)
	}
	if err := publishMedia(path, bytes.NewReader(data), digest, length); err != nil {
		return "", fmt.Errorf("failed to save verified media: %w", err)
	}
	return path, nil
}
