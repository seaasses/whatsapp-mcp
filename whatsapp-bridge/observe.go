package main

import (
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"go.mau.fi/whatsmeow"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	waHistory "go.mau.fi/whatsmeow/proto/waHistorySync"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"time"
)

func structuredContent(m *waProto.Message) object {
	if order := m.GetOrderMessage(); order != nil {
		return object{"title": order.GetOrderTitle(), "items": order.GetItemCount(), "seller": order.GetSellerJID()}
	}
	if a := m.GetAlbumMessage(); a != nil {
		return object{"images": a.GetExpectedImageCount(), "videos": a.GetExpectedVideoCount()}
	}
	if a := m.GetMessageContextInfo().GetMessageAssociation(); a != nil {
		return object{"parent_id": a.GetParentMessageKey().GetID(), "index": a.GetMessageIndex()}
	}
	if loc := m.GetLocationMessage(); loc != nil {
		return object{"latitude": loc.GetDegreesLatitude(), "longitude": loc.GetDegreesLongitude(), "name": loc.GetName(), "address": loc.GetAddress()}
	}
	if loc := m.GetLiveLocationMessage(); loc != nil {
		return object{"latitude": loc.GetDegreesLatitude(), "longitude": loc.GetDegreesLongitude(), "live": true}
	}
	if c := m.GetContactMessage(); c != nil {
		return object{"name": c.GetDisplayName(), "vcard": c.GetVcard()}
	}
	if e := m.GetEventMessage(); e != nil {
		return object{"name": e.GetName(), "description": e.GetDescription(), "start": e.GetStartTime(), "end": e.GetEndTime(), "cancelled": e.GetIsCanceled(), "join_link": e.GetJoinLink(), "location": e.GetLocation().GetName()}
	}
	for _, p := range []*waProto.PollCreationMessage{m.GetPollCreationMessage(), m.GetPollCreationMessageV2(), m.GetPollCreationMessageV3()} {
		if p != nil {
			names := []string{}
			for _, o := range p.GetOptions() {
				names = append(names, o.GetOptionName())
			}
			return object{"question": p.GetName(), "options": names, "selectable": p.GetSelectableOptionsCount()}
		}
	}
	return nil
}

func (s *MessageStore) vote(chat, id, actor string, at time.Time, options [][]byte) error {
	var poll struct{ Options []string }
	var raw string
	known := map[string]string{}
	if err := s.db.QueryRow("SELECT value FROM attributes WHERE chat_jid=? AND id=? AND name='content'", chat, id).Scan(&raw); err == nil && json.Unmarshal([]byte(raw), &poll) == nil {
		for i, hash := range whatsmeow.HashPollOptions(poll.Options) {
			known[string(hash)] = poll.Options[i]
		}
	}
	selected := []string{}
	for _, option := range options {
		label, ok := known[string(option)]
		if !ok {
			label = "unknown:" + hex.EncodeToString(option)
		}
		selected = append(selected, label)
	}
	return s.attribute(change{Kind: "vote", Chat: chat, ID: id, Actor: actor, At: at}, "vote:"+actor, selected)
}

func (s *MessageStore) attribute(e change, key string, value any) error {
	return s.update(func(tx *sql.Tx) error {
		if e.At.IsZero() {
			e.At = time.Now()
		}
		updated, err := setAttribute(tx, e.Chat, e.ID, key, value, e.At)
		if err != nil || !updated {
			return err
		}
		e.Detail = object{"attribute": key, "value": value}
		return e.save(tx)
	})
}

func (s *MessageStore) historyFlags(c *waHistory.Conversation) error {
	if c.Archived == nil && c.UnreadCount == nil && c.Pinned == nil && c.MuteEndTime == nil && c.MarkedAsUnread == nil {
		return nil
	}
	var pinned, muted any
	if c.Pinned != nil {
		pinned = c.GetPinned() > 0
	}
	if c.MuteEndTime != nil {
		muted = seconds(int64(c.GetMuteEndTime()))
	}
	_, err := s.db.Exec(`INSERT INTO chat_flags(chat_jid,archived,pinned,muted_until,marked_unread,unread_base,read_seq)
 VALUES(?,?,?,?,?,?,coalesce((SELECT max(seq) FROM changes),0))
 ON CONFLICT(chat_jid) DO UPDATE SET archived=coalesce(chat_flags.archived,excluded.archived),
 pinned=coalesce(chat_flags.pinned,excluded.pinned),muted_until=coalesce(chat_flags.muted_until,excluded.muted_until),
 marked_unread=coalesce(chat_flags.marked_unread,excluded.marked_unread),unread_base=coalesce(chat_flags.unread_base,excluded.unread_base)`,
		c.GetID(), c.Archived, pinned, muted, c.MarkedAsUnread, c.UnreadCount)
	return err
}

func seconds(v int64) int64 {
	if v > 100000000000 {
		return v / 1000
	}
	return v
}

func (s *MessageStore) flag(e change, field string, value any, bound int64) error {
	switch field {
	case "pinned", "archived", "muted_until", "marked_unread", "cleared_before":
	default:
		return invalid("unknown chat flag")
	}
	if e.At.IsZero() {
		e.At = time.Now()
	}
	return s.update(func(tx *sql.Tx) error {
		changed, err := setAttribute(tx, e.Chat, "", field, value, e.At)
		if err != nil || !changed {
			return err
		}
		_, err = tx.Exec("INSERT INTO chat_flags(chat_jid,"+field+") VALUES(?,?) ON CONFLICT(chat_jid) DO UPDATE SET "+field+"=excluded."+field, e.Chat, value)
		if err != nil {
			return err
		}
		if field == "marked_unread" && value == false {
			if bound == 0 {
				bound = e.At.Unix()
			}
			_, err = tx.Exec(`UPDATE chat_flags SET unread_base=0,read_seq=max(read_seq,coalesce(
 (SELECT seq FROM changes WHERE chat_jid=? AND kind='message' AND message_id=?),
 (SELECT max(seq) FROM changes WHERE chat_jid=? AND kind='message' AND occurred_ms<=?),0))
 WHERE chat_jid=?`, e.Chat, e.ID, e.Chat, bound*1000, e.Chat)
			if err != nil {
				return err
			}
		}
		e.Detail = object{"field": field, "value": value}
		return e.save(tx)
	})
}

func (s *MessageStore) observeChange(raw any) error {
	source := func(full bool) string {
		if full {
			return "history"
		}
		return "device"
	}
	var e change
	switch v := raw.(type) {
	case *events.Receipt:
		kind := string(v.Type)
		if kind == "" {
			kind = "delivered"
		}
		return s.update(func(tx *sql.Tx) error {
			for _, id := range v.MessageIDs {
				e := change{Kind: "receipt." + kind, Chat: v.Chat.String(), ID: id, Actor: v.Sender.ToNonAD().String(), At: v.Timestamp, Detail: object{"self": v.IsFromMe}}
				if v.Type == types.ReceiptTypeReadSelf || v.Type == types.ReceiptTypeRead && v.IsFromMe {
					if _, err := setAttribute(tx, e.Chat, id, "read", true, v.Timestamp); err != nil {
						return err
					}
				}
				if err := e.save(tx); err != nil {
					return err
				}
			}
			return nil
		})
	case *events.Star:
		return s.attribute(change{Kind: "star", Chat: v.ChatJID.String(), ID: v.MessageID, At: v.Timestamp, Source: source(v.FromFullSync)}, "star", v.Action.GetStarred())
	case *events.Pin:
		return s.flag(change{Kind: "pin", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, "pinned", v.Action.GetPinned(), 0)
	case *events.Archive:
		return s.flag(change{Kind: "archive", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, "archived", v.Action.GetArchived(), 0)
	case *events.Mute:
		until := seconds(v.Action.GetMuteEndTimestamp())
		if !v.Action.GetMuted() {
			until = 0
		} else if until == 0 {
			until = -1
		}
		return s.flag(change{Kind: "mute", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, "muted_until", until, 0)
	case *events.MarkChatAsRead:
		if v.Action == nil {
			return nil
		}
		r := v.Action.GetMessageRange()
		e = change{Kind: "read_marker", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}
		if len(r.GetMessages()) > 0 {
			e.ID = r.GetMessages()[0].GetKey().GetID()
		}
		return s.flag(e, "marked_unread", !v.Action.GetRead(), r.GetLastMessageTimestamp())
	case *events.DeleteForMe:
		return s.revise(change{Kind: "deleted_for_me", Chat: v.ChatJID.String(), ID: v.MessageID, At: v.Timestamp, Source: source(v.FromFullSync)}, "", true)
	case *events.ClearChat:
		return s.clear(change{Kind: "cleared", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, v.Action.GetMessageRange().GetLastMessageTimestamp())
	case *events.DeleteChat:
		return s.clear(change{Kind: "deleted_chat", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, v.Action.GetMessageRange().GetLastMessageTimestamp())
	case *events.LabelAssociationChat:
		return s.attribute(change{Kind: "label", Chat: v.JID.String(), At: v.Timestamp, Source: source(v.FromFullSync)}, "label:"+v.LabelID, v.Action.GetLabeled())
	case *events.LabelAssociationMessage:
		return s.attribute(change{Kind: "label", Chat: v.JID.String(), ID: v.MessageID, At: v.Timestamp, Source: source(v.FromFullSync)}, "label:"+v.LabelID, v.Action.GetLabeled())
	case *events.LabelEdit:
		return s.attribute(change{Kind: "label_edit", At: v.Timestamp, Source: source(v.FromFullSync)}, "label:"+v.LabelID, object{"name": v.Action.GetName(), "deleted": v.Action.GetDeleted()})
	case *events.CallOffer:
		return s.callEvent(v.BasicCallMeta, "offer", "")
	case *events.CallOfferNotice:
		return s.callEvent(v.BasicCallMeta, "notice", v.Media)
	case *events.CallAccept:
		return s.callEvent(v.BasicCallMeta, "accepted", "")
	case *events.CallTerminate:
		return s.callEvent(v.BasicCallMeta, "ended", v.Reason)
	case *events.CallReject:
		return s.callEvent(v.BasicCallMeta, "rejected", "")
	case *events.GroupInfo:
		e = change{Kind: "group_changed", Chat: v.JID.String(), At: v.Timestamp, Detail: object{"joined": v.Join, "left": v.Leave, "promoted": v.Promote, "demoted": v.Demote, "name": v.Name, "topic": v.Topic, "locked": v.Locked, "announce": v.Announce}}
		if v.Name != nil {
			return s.update(func(tx *sql.Tx) error {
				if _, err := tx.Exec("UPDATE chats SET name=? WHERE jid=?", v.Name.Name, e.Chat); err != nil {
					return err
				}
				return e.save(tx)
			})
		}
	case *events.JoinedGroup:
		e = change{Kind: "group_joined", Chat: v.JID.String(), Detail: object{"name": v.Name}}
	case *events.Presence:
		return s.attribute(change{Kind: "presence", Chat: v.From.String(), At: time.Now()}, "presence", object{"unavailable": v.Unavailable, "last_seen": statusTime(v.LastSeen)})
	case *events.Connected:
		e = change{Kind: "connected"}
	case *events.Disconnected:
		e = change{Kind: "disconnected"}
	case *events.LoggedOut:
		e = change{Kind: "logged_out"}
	case *events.OfflineSyncCompleted:
		e = change{Kind: "offline_delivered", Detail: object{"count": v.Count}}
	default:
		return nil
	}
	return s.record(e)
}

func (s *MessageStore) clear(e change, bound int64) error {
	if bound == 0 {
		bound = e.At.Unix()
	}
	return s.flag(e, "cleared_before", bound, 0)
}
func (s *MessageStore) callEvent(v types.BasicCallMeta, kind, reason string) error {
	chat := v.From.ToNonAD()
	if !v.GroupJID.IsEmpty() {
		chat = v.GroupJID
	}
	return s.record(change{Kind: "call." + kind, Chat: chat.String(), ID: v.CallID, Actor: v.From.String(), At: v.Timestamp, Detail: object{"reason": reason, "creator": v.CallCreator.String()}})
}
