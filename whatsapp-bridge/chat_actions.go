package main

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"
)

func (b *bridgeMCP) conversationAction(ctx context.Context, session *linkedSession, chat types.JID, r operation) (object, error) {
	client := session.client
	e := eventFor(r, session)
	var m targetMessage
	var err error
	if r.ID != "" {
		m, err = b.store.target(ctx, chat, r.ID)
		if err != nil {
			return nil, err
		}
	}
	enabled := r.Enabled != nil && *r.Enabled
	var patch appstate.PatchInfo
	var apply func() error
	switch r.Action {
	case "archive", "mark_read", "mark_unread", "clear", "delete_chat":
		if m.ID == "" {
			return nil, invalid("supply the last message_id to include")
		}
		key := client.BuildMessageKey(chat, m.Sender, m.ID)
		switch r.Action {
		case "archive":
			if r.Enabled == nil {
				return nil, invalid("specify enabled")
			}
			patch = appstate.BuildArchive(chat, enabled, m.Timestamp, key)
			apply = func() error { return b.store.flag(e, "archived", enabled, 0) }
		case "mark_read", "mark_unread":
			read := r.Action == "mark_read"
			patch = appstate.BuildMarkChatAsRead(chat, read, m.Timestamp, key)
			apply = func() error { return b.store.flag(e, "marked_unread", !read, m.Timestamp.Unix()) }
		default:
			patch = appstate.BuildDeleteChat(chat, m.Timestamp, key, false)
			if r.Action == "clear" {
				mut := &patch.Mutations[0]
				mut.Index = []string{appstate.IndexClearChat, chat.String(), "0", "0"}
				mut.Value = &waSyncAction.SyncActionValue{ClearChatAction: &waSyncAction.ClearChatAction{MessageRange: mut.Value.GetDeleteChatAction().GetMessageRange()}}
			}
			apply = func() error { return b.store.clear(e, m.Timestamp.Unix()) }
		}
	case "pin", "mute", "star", "label", "label_message":
		if r.Enabled == nil {
			return nil, invalid("specify enabled")
		}
		switch r.Action {
		case "pin":
			patch = appstate.BuildPin(chat, enabled)
			apply = func() error { return b.store.flag(e, "pinned", enabled, 0) }
		case "mute":
			patch = appstate.BuildMute(chat, enabled, time.Duration(r.Duration)*time.Second)
			var until int64
			if enabled {
				until = -1
				if r.Duration > 0 {
					until = time.Now().Unix() + int64(r.Duration)
				}
			}
			apply = func() error { return b.store.flag(e, "muted_until", until, 0) }
		case "star":
			patch = appstate.BuildStar(chat, m.Sender, m.ID, m.IsFromMe, enabled)
			apply = func() error { return b.store.attribute(e, "star", enabled) }
		default:
			if r.Label == "" {
				return nil, invalid("missing label_id")
			}
			if r.Action == "label_message" {
				patch = appstate.BuildLabelMessage(chat, r.Label, m.ID, enabled)
			} else {
				patch = appstate.BuildLabelChat(chat, r.Label, enabled)
				e.ID = ""
			}
			apply = func() error { return b.store.attribute(e, "label:"+r.Label, enabled) }
		}
	case "delete_for_me":
		patch = appstate.BuildStar(chat, m.Sender, m.ID, m.IsFromMe, false)
		mut := &patch.Mutations[0]
		mut.Index[0] = appstate.IndexDeleteMessageForMe
		mut.Version = 3
		mut.Value = &waSyncAction.SyncActionValue{DeleteMessageForMeAction: &waSyncAction.DeleteMessageForMeAction{DeleteMedia: proto.Bool(false), MessageTimestamp: proto.Int64(m.Timestamp.Unix())}}
		apply = func() error { return b.store.revise(e, "", true) }
	case "disappearing":
		if !slices.Contains([]int{0, 86400, 604800, 7776000}, r.Duration) {
			return nil, invalid("use 0, 86400, 604800 or 7776000 seconds")
		}
		return nil, client.SetDisappearingTimer(ctx, chat, time.Duration(r.Duration)*time.Second, time.Now())
	case "read_receipt", "played_receipt":
		if m.IsFromMe {
			return nil, invalid("cannot send a receipt for an outgoing message")
		}
		kind := types.ReceiptTypeRead
		if r.Action == "played_receipt" {
			if m.Media != "audio" {
				return nil, invalid("select a voice message")
			}
			kind = types.ReceiptTypePlayed
		}
		if err := client.MarkRead(ctx, []string{m.ID}, time.Now(), chat, m.Sender, kind); err != nil {
			return nil, err
		}
		e.Kind = "receipt." + string(kind)
		return nil, b.store.attribute(e, "read", true)
	case "typing", "recording", "paused":
		state, media := types.ChatPresenceComposing, types.ChatPresenceMediaText
		if r.Action == "paused" {
			state = types.ChatPresencePaused
		}
		if r.Action == "recording" {
			media = types.ChatPresenceMediaAudio
		}
		return nil, client.SendChatPresence(ctx, chat, state, media)
	default:
		return b.messageCommand(ctx, session, m, r)
	}
	if err := client.SendAppState(ctx, patch); err != nil {
		return nil, err
	}
	return nil, apply()
}

func (b *bridgeMCP) messageCommand(ctx context.Context, session *linkedSession, m targetMessage, r operation) (object, error) {
	c := session.client
	e := eventFor(r, session)
	var msg *waProto.Message
	var apply func() error
	switch r.Action {
	case "react", "remove_reaction":
		emoji := r.Text
		if r.Action == "remove_reaction" {
			emoji = ""
		} else if emoji == "" {
			return nil, invalid("supply emoji in text")
		}
		msg = c.BuildReaction(m.Chat, m.Sender, m.ID, emoji)
		apply = func() error {
			return b.store.ingestFrom("agent", "reaction:"+r.Key, r.Chat, e.Actor, "", e.At, true, msg)
		}
	case "edit":
		if !m.IsFromMe || m.Media != "" || r.Text == "" {
			return nil, invalid("edit requires your own text message and replacement text")
		}
		msg = c.BuildEdit(m.Chat, m.ID, &waProto.Message{Conversation: &r.Text})
		e.Kind = "edited"
		apply = func() error { return b.store.revise(e, r.Text, false) }
	case "revoke":
		if !m.IsFromMe {
			if m.Chat.Server != types.GroupServer {
				return nil, invalid("only your own messages or group admin revocations are supported")
			}
			if err := requireAdmin(ctx, c, m.Chat); err != nil {
				return nil, err
			}
		}
		msg = c.BuildRevoke(m.Chat, m.Sender, m.ID)
		e.Kind = "revoked"
		apply = func() error { return b.store.revise(e, "", true) }
	case "pin_message":
		if r.Enabled == nil {
			return nil, invalid("specify enabled")
		}
		kind := waE2E.PinInChatMessage_PIN_FOR_ALL
		if !*r.Enabled {
			kind = waE2E.PinInChatMessage_UNPIN_FOR_ALL
		}
		msg = &waProto.Message{PinInChatMessage: &waE2E.PinInChatMessage{Key: c.BuildMessageKey(m.Chat, m.Sender, m.ID), Type: &kind, SenderTimestampMS: proto.Int64(e.At.UnixMilli())}}
		if *r.Enabled {
			seconds := r.Duration
			if seconds == 0 {
				seconds = 604800
			}
			if !slices.Contains([]int{86400, 604800, 2592000}, seconds) {
				return nil, invalid("invalid pin duration")
			}
			msg.MessageContextInfo = &waProto.MessageContextInfo{MessageAddOnDurationInSecs: proto.Uint32(uint32(seconds))}
		}
		apply = func() error { return b.store.attribute(e, "pinned", *r.Enabled) }
	case "vote":
		var raw string
		var poll struct {
			Options    []string
			Selectable int
		}
		err := b.store.db.QueryRowContext(ctx, "SELECT value FROM attributes WHERE chat_jid=? AND id=? AND name='content'", r.Chat, m.ID).Scan(&raw)
		if err != nil || json.Unmarshal([]byte(raw), &poll) != nil || len(poll.Options) == 0 {
			return nil, invalid("poll options unavailable")
		}
		if poll.Selectable > 0 && len(r.Choices) > poll.Selectable {
			return nil, invalid("too many choices")
		}
		if r.Choices == nil {
			return nil, invalid("supply choices; an empty array removes your vote")
		}
		for _, choice := range r.Choices {
			if !slices.Contains(poll.Options, choice) {
				return nil, invalid("unknown poll option")
			}
		}
		msg, err = c.BuildPollVote(ctx, &m.MessageInfo, r.Choices)
		if err != nil {
			return nil, err
		}
		apply = func() error { return b.store.vote(r.Chat, m.ID, e.Actor, e.At, whatsmeow.HashPollOptions(r.Choices)) }
	default:
		return nil, invalid("unsupported message action")
	}
	if err := b.store.checkGuard(ctx, r.Chat, r.Guard); err != nil {
		return nil, err
	}
	resp, err := c.SendMessage(ctx, m.Chat, msg)
	if err != nil {
		return nil, err
	}
	return resultForSend(resp), apply()
}
