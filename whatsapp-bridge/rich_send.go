package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

type richFields struct {
	AlbumFiles   []string `json:"album_files,omitempty"`
	AlbumCaption string   `json:"album_caption,omitempty"`
	ImageCount   uint32   `json:"image_count,omitempty"`
	VideoCount   uint32   `json:"video_count,omitempty"`
	Parent       string   `json:"parent,omitempty"`
	Index        int      `json:"index,omitempty"`
	Kind         string   `json:"kind,omitempty"`
	Mentions     []string `json:"mentions,omitempty"`
	Choices      []string `json:"choices,omitempty"`
	Selectable   int      `json:"selectable,omitempty"`
	Latitude     *float64 `json:"latitude,omitempty"`
	Longitude    *float64 `json:"longitude,omitempty"`
	Name         string   `json:"name,omitempty"`
	VCard        string   `json:"vcard,omitempty"`
	URL          string   `json:"url,omitempty"`
	Starts       string   `json:"starts_at,omitempty"`
	Ends         string   `json:"ends_at,omitempty"`
	Location     string   `json:"location,omitempty"`
	SourceChat   string   `json:"source_chat_jid,omitempty"`
	SourceID     string   `json:"source_message_id,omitempty"`
	Forward      bool     `json:"-"`
	Private      bool     `json:"-"`
}

func (b *bridgeMCP) prepareSend(ctx context.Context, op string, r SendMessageRequest) (object, error) {
	session := b.session.Load()
	if op != "publish_status" && strings.TrimSpace(r.Recipient) == types.StatusBroadcastJID.String() {
		return nil, invalid("use publish_status for status broadcasts")
	}
	if op == "publish_status" {
		r.Recipient = types.StatusBroadcastJID.String()
		if session.health().connection != "connected" {
			return nil, invalid("connect to verify the status audience")
		}
		lists, err := session.client.GetStatusPrivacy(ctx)
		if err != nil || len(lists) == 0 {
			return nil, invalid("status audience unavailable")
		}
		if r.Preview {
			res, err := b.send(ctx, r)
			if err == nil {
				res["audience"] = lists[0]
			}
			return res, err
		}

	}
	if op == "reply_privately" || op == "forward_message" {
		origin, err := recipientJID(r.SourceChat)
		if err != nil {
			return nil, err
		}
		original, err := b.store.target(ctx, origin, r.SourceID)
		if err != nil {
			return nil, err
		}
		if op == "reply_privately" {
			if original.IsFromMe || (!original.IsGroup && origin != types.StatusBroadcastJID) {
				return nil, invalid("select another person's group message or status")
			}
			if original.Sender.Server != types.HiddenUserServer && original.Sender.Server != types.DefaultUserServer {
				return nil, invalid("unknown participant")
			}
			r.Private = true
			r.Recipient = original.Sender.ToNonAD().String()
			r.ReplyID, r.ReplyChat = r.SourceID, r.SourceChat
		} else {
			r.Message = original.Body
			r.Forward = true
			if original.Media != "" {
				if r.Preview {
					r.MediaPath = original.File
					if r.MediaPath == "" {
						r.MediaPath = original.Media
					}
				} else {
					_, path, _, err := downloadMedia(ctx, session.client, b.store, r.SourceID, r.SourceChat)
					if err != nil {
						return nil, err
					}
					r.MediaPath = path
				}
				if original.Media == "sticker" {
					r.Kind = "sticker"
				}
			} else if r.Message == "" {
				return nil, invalid("forwarding requires stored content")
			}
		}
	}
	if op == "send_structured" {
		if err := r.validateRich(); err != nil {
			return nil, err
		}
	}
	return b.send(ctx, r)
}

func (r SendMessageRequest) validateRich() error {
	switch r.Kind {
	case "location":
		if r.Latitude == nil || r.Longitude == nil {
			return invalid("supply latitude and longitude")
		}
	case "contact":
		if r.Name == "" || !strings.Contains(r.VCard, "BEGIN:VCARD") || !strings.Contains(r.VCard, "END:VCARD") {
			return invalid("name and complete vcard required")
		}
	case "poll":
		if r.Name == "" || len(r.Choices) < 2 || r.Selectable > len(r.Choices) {
			return invalid("provide poll name and distinct choices")
		}
		seen := map[string]bool{}
		for _, option := range r.Choices {
			if strings.TrimSpace(option) == "" || seen[option] {
				return invalid("invalid poll choice")
			}
			seen[option] = true
		}
	case "event":
		start, err := time.Parse(time.RFC3339, r.Starts)
		if r.Name == "" || err != nil {
			return invalid("event name and RFC3339 starts_at required")
		}
		if r.Ends != "" {
			end, err := time.Parse(time.RFC3339, r.Ends)
			if err != nil || !end.After(start) {
				return invalid("invalid ends_at")
			}
		}
	case "link":
		link, err := url.Parse(r.URL)
		if err != nil || link.Host == "" || link.Scheme != "https" && link.Scheme != "http" {
			return invalid("use an http or https URL")
		}
	case "sticker", "gif":
		if r.MediaPath == "" {
			return invalid("supply media_path")
		}
	default:
		return invalid("unknown structured message")
	}
	if r.MediaPath != "" && r.Kind != "sticker" && r.Kind != "gif" {
		return invalid("unexpected media_path")
	}
	return nil
}

func (r SendMessageRequest) richMessage(quote *waProto.ContextInfo) (*waProto.Message, error) {
	msg := &waProto.Message{}
	switch r.Kind {
	case "album":
		msg.AlbumMessage = &waE2E.AlbumMessage{ExpectedImageCount: &r.ImageCount, ExpectedVideoCount: &r.VideoCount}
	case "location":
		msg.LocationMessage = &waProto.LocationMessage{DegreesLatitude: r.Latitude, DegreesLongitude: r.Longitude, Name: &r.Name, Address: &r.Location, ContextInfo: quote}
	case "contact":
		msg.ContactMessage = &waProto.ContactMessage{DisplayName: &r.Name, Vcard: &r.VCard, ContextInfo: quote}
	case "poll":
		msg = (&whatsmeow.Client{}).BuildPollCreation(r.Name, r.Choices, r.Selectable)
		msg.PollCreationMessage.ContextInfo = quote
	case "event":
		start, _ := time.Parse(time.RFC3339, r.Starts)
		event := &waE2E.EventMessage{Name: &r.Name, Description: &r.Message, StartTime: proto.Int64(start.Unix()), ContextInfo: quote}
		if r.Ends != "" {
			end, _ := time.Parse(time.RFC3339, r.Ends)
			event.EndTime = proto.Int64(end.Unix())
		}
		if r.Location != "" {
			event.Location = &waProto.LocationMessage{Name: &r.Location}
		}
		if r.URL != "" {
			event.JoinLink = &r.URL
		}
		msg.EventMessage = event
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return nil, err
		}
		msg.MessageContextInfo = &waProto.MessageContextInfo{MessageSecret: secret}
	case "link":
		text := strings.TrimSpace(r.Message + " " + r.URL)
		msg.ExtendedTextMessage = &waProto.ExtendedTextMessage{Text: &text, MatchedText: &r.URL, Title: &r.Name, ContextInfo: quote}
	default:
		return nil, errors.New("invalid structured content")
	}
	return msg, nil
}

type channelSender struct {
	*whatsmeow.Client
	handle string
}

func (c *channelSender) Upload(ctx context.Context, data []byte, kind whatsmeow.MediaType) (whatsmeow.UploadResponse, error) {
	resp, err := c.UploadNewsletter(ctx, data, kind)
	c.handle = resp.Handle
	return resp, err
}
func (c *channelSender) SendMessage(ctx context.Context, chat types.JID, msg *waProto.Message, opts ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error) {
	opts[0].MediaHandle = c.handle
	return c.Client.SendMessage(ctx, chat, msg, opts...)
}
