package main

import (
	"context"
	"crypto/rand"
	"fmt"
	"go.mau.fi/whatsmeow/proto/waCommon"
	"os"
	"path/filepath"
	"strings"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type albumRequest struct {
	Recipient string   `json:"recipient"`
	Files     []string `json:"files"`
	Caption   string   `json:"caption"`
	Key       string   `json:"idempotency_key"`
	Preview   bool     `json:"preview"`
}

// Each member uses a stable subkey, so a partial album can resume without
// publishing the container or previously confirmed members a second time.
func (b *bridgeMCP) album(ctx context.Context, a albumRequest) (object, error) {
	chat, err := recipientJID(a.Recipient)
	if err != nil || chat.Server == types.BroadcastServer || chat.Server == types.NewsletterServer {
		return nil, invalid("use a direct or group chat")
	}
	if a.Key == "" {
		a.Key = rand.Text()
	}
	var images, videos uint32
	for _, path := range a.Files {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			return nil, invalid("album file not available")
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".png", ".jpeg", ".jpg":
			images++
		case ".mp4", ".mov":
			videos++
		default:
			return nil, invalid("use JPEG, PNG, MP4 or MOV files")
		}
	}
	summary := object{"recipient": a.Recipient, "idempotency_key": a.Key, "images": images, "videos": videos, "files": a.Files, "caption": a.Caption, "state": "preview"}
	if a.Preview {
		return summary, nil
	}
	parent := SendMessageRequest{Recipient: a.Recipient, Key: a.Key, richFields: richFields{Kind: "album", AlbumFiles: a.Files, ImageCount: images, VideoCount: videos, AlbumCaption: a.Caption}}
	sent, err := b.send(ctx, parent)
	if err != nil || sent["success"] != true {
		return sent, err
	}
	parentID := sent["message_id"].(string)
	summary["message_id"] = parentID
	var results []object
	summary["state"] = "partial"
	for i, path := range a.Files {
		req := SendMessageRequest{Recipient: a.Recipient, MediaPath: path, Key: albumKey(a.Key, i)}
		req.Parent = parentID
		req.Index = i
		if i == 0 {
			req.Message = a.Caption
		}
		result, err := b.send(ctx, req)
		if err != nil {
			summary["error"] = err.Error()
			break
		}
		results = append(results, result)
		if result["success"] != true {
			break
		}
		if len(results) == len(a.Files) {
			summary["state"] = "confirmed"
		}
	}
	summary["items"] = results
	return summary, nil
}

func attachAlbum(req SendMessageRequest, msg *waE2E.Message, chat types.JID) {
	msg.MessageContextInfo = &waE2E.MessageContextInfo{MessageAssociation: &waE2E.MessageAssociation{
		AssociationType:  waE2E.MessageAssociation_MEDIA_ALBUM.Enum(),
		ParentMessageKey: &waCommon.MessageKey{RemoteJID: proto.String(chat.String()), ID: &req.Parent, FromMe: proto.Bool(true)}, MessageIndex: proto.Int32(int32(req.Index))}}
}

func albumKey(key string, index int) string { return fmt.Sprintf("%s:member:%d", key, index) }
