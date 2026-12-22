package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"google.golang.org/protobuf/proto"
)

func outgoingMessage(ctx context.Context, client sendClient, req SendMessageRequest, quote *waProto.ContextInfo) (*waProto.Message, error) {
	msg := &waProto.Message{}
	message, mediaPath := req.Message, req.MediaPath
	if mediaPath == "" && req.Kind != "" {
		return req.richMessage(quote)
	}
	if mediaPath == "" {
		if quote != nil {
			msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{Text: &message, ContextInfo: quote}
		} else {
			msg.Conversation = &message
		}
		return msg, nil
	}
	var seconds uint32
	if req.Voice || strings.EqualFold(filepath.Ext(mediaPath), ".ogg") {
		tmp, err := os.CreateTemp("", "whatsapp-*.ogg")
		if err != nil {
			return nil, err
		}
		tmp.Close()
		defer os.Remove(tmp.Name())
		out, err := exec.CommandContext(ctx, "../whisper-worker/.venv/bin/python", "../whisper-worker/voice.py", mediaPath, tmp.Name()).Output()
		if err != nil {
			return nil, fmt.Errorf("voice conversion failed, check PyAV and input audio: %w", err)
		}
		duration, err := strconv.ParseUint(strings.TrimSpace(string(out)), 10, 32)
		if err != nil {
			return nil, err
		}
		seconds = uint32(duration)
		mediaPath = tmp.Name()
	}
	mediaData, err := os.ReadFile(mediaPath)
	if err != nil {
		return nil, err
	}
	// Determine media type and mime type based on file extension
	fileExt := strings.ToLower(strings.TrimPrefix(filepath.Ext(mediaPath), "."))
	var mediaType whatsmeow.MediaType
	var mimeType string

	if req.Kind == "sticker" && (fileExt != "webp" || len(mediaData) < 12 || string(mediaData[8:12]) != "WEBP") {
		return nil, fmt.Errorf("sticker requires WebP")
	}
	if req.Kind == "gif" && fileExt != "mp4" {
		return nil, fmt.Errorf("GIF playback requires MP4")
	}
	// Handle different media types
	switch fileExt {
	// Image types
	case "jpg", "jpeg":
		mediaType = whatsmeow.MediaImage
		mimeType = "image/jpeg"
	case "png":
		mediaType = whatsmeow.MediaImage
		mimeType = "image/png"
	case "gif":
		mediaType = whatsmeow.MediaImage
		mimeType = "image/gif"
	case "webp":
		mediaType = whatsmeow.MediaImage
		mimeType = "image/webp"

	// Audio types
	case "ogg":
		mediaType = whatsmeow.MediaAudio
		mimeType = "audio/ogg; codecs=opus"

	// Video types
	case "mp4":
		mediaType = whatsmeow.MediaVideo
		mimeType = "video/mp4"
	case "avi":
		mediaType = whatsmeow.MediaVideo
		mimeType = "video/avi"
	case "mov":
		mediaType = whatsmeow.MediaVideo
		mimeType = "video/quicktime"

	// Document types (for any other file type)
	default:
		mediaType = whatsmeow.MediaDocument
		mimeType = "application/octet-stream"
	}

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	resp, err := client.Upload(ctx, mediaData, mediaType)
	if err != nil {
		return nil, err
	}
	if req.Kind == "sticker" {
		msg.StickerMessage = &waProto.StickerMessage{ContextInfo: quote, Mimetype: &mimeType, URL: &resp.URL, DirectPath: &resp.DirectPath, MediaKey: resp.MediaKey, FileEncSHA256: resp.FileEncSHA256, FileSHA256: resp.FileSHA256, FileLength: &resp.FileLength}
		return msg, nil
	}
	// Create the appropriate message type based on media type
	switch mediaType {
	case whatsmeow.MediaImage:
		msg.ImageMessage = &waProto.ImageMessage{
			Caption:       proto.String(message),
			ContextInfo:   quote,
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
		}
	case whatsmeow.MediaAudio:
		msg.AudioMessage = &waProto.AudioMessage{
			ContextInfo:   quote,
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
			Seconds:       proto.Uint32(seconds),
			PTT:           proto.Bool(true),
		}
	case whatsmeow.MediaVideo:
		msg.VideoMessage = &waProto.VideoMessage{GifPlayback: proto.Bool(req.Kind == "gif"),
			Caption:       proto.String(message),
			ContextInfo:   quote,
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
		}
	case whatsmeow.MediaDocument:
		msg.DocumentMessage = &waProto.DocumentMessage{
			Title:         proto.String(filepath.Base(mediaPath)),
			FileName:      proto.String(filepath.Base(mediaPath)),
			Caption:       proto.String(message),
			ContextInfo:   quote,
			Mimetype:      proto.String(mimeType),
			URL:           &resp.URL,
			DirectPath:    &resp.DirectPath,
			MediaKey:      resp.MediaKey,
			FileEncSHA256: resp.FileEncSHA256,
			FileSHA256:    resp.FileSHA256,
			FileLength:    &resp.FileLength,
		}
	}

	return msg, nil
}
