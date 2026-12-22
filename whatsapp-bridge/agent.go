package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/google/jsonschema-go/jsonschema"
	"go.mau.fi/whatsmeow/types"
)

// Optional per-account delegation. Chat allowlists scope writes. Reading an
// account includes global searches, linked histories and quoted references.
type delegation struct {
	Scopes     []string `json:"scopes"`
	WriteChats []string `json:"write_chats"`
}

func permissions(id string) (delegation, error) {
	file := os.Getenv("WA_DELEGATION_FILE")
	if file == "" {
		return delegation{Scopes: []string{"read", "write", "admin", "privacy"}}, nil
	}
	data, err := os.ReadFile(file)
	if err != nil {
		return delegation{}, errors.New("cannot read delegation file")
	}
	var rules map[string]delegation
	if json.Unmarshal(data, &rules) != nil {
		return delegation{}, errors.New("invalid delegation file")
	}
	return rules[id], nil
}

func (d delegation) authorize(tool string, params object) error {
	scope := "read"
	switch tool {
	case "group_action", "channel_action", "rename_account", "reconnect_account", "add_account":
		scope = "admin"
	case "account_action":
		scope = "privacy"
	case "message_action", "chat_action", "call_action", "set_contact_nickname", "backfill_history", "send_message", "send_album", "send_file", "send_audio_message", "send_structured", "forward_message", "reply_privately", "publish_status":
		scope = "write"
	}
	if !slices.Contains(d.Scopes, scope) {
		return fmt.Errorf("%s permission required", scope)
	}
	if d.WriteChats != nil && (tool == "account_action" || tool == "channel_action" && params["action"] == "create") {
		return errors.New("account-wide scope required")
	}
	if scope != "read" && !slices.Contains(d.Scopes, "read") {
		return errors.New("read scope required for operations")
	}
	if scope != "read" && d.WriteChats != nil {
		target, _ := params["chat_jid"].(string)
		if raw, ok := params["recipient"].(string); ok {
			target = raw
		}
		if tool == "reply_privately" {
			return errors.New("private replies require unrestricted destinations")
		}
		if tool == "publish_status" {
			target = types.StatusBroadcastJID.String()
		}
		jid, err := recipientJID(target)
		if err != nil || !slices.Contains(d.WriteChats, jid.String()) {
			return errors.New("outside delegated conversation scope")
		}
		if tool == "group_action" && (params["action"] == "link" || params["action"] == "unlink") {
			other, _ := params["target_jid"].(string)
			if !slices.Contains(d.WriteChats, other) {
				return errors.New("community target outside delegation")
			}
		}
		if tool == "group_action" && (params["action"] == "create" || params["action"] == "create_community" || params["action"] == "join") {
			return errors.New("account-wide administration required")
		}
	}
	return nil
}

func (b *bridgeMCP) capabilities(ctx context.Context, chat string) (object, error) {
	s := b.session.Load()
	rules, err := permissions(b.accountID)
	if err != nil {
		return nil, err
	}
	out := object{"sync_status": s.status(), "scopes": rules.Scopes, "write_chats": rules.WriteChats,
		"local":               []string{"history", "events", "search", "cached_transcripts", "receipt_history", "action_history"},
		"requires_connection": []string{"send", "message_action", "chat_action", "group_action", "account_action", "channel_action", "reject_call"},
		"experimental":        []string{"save_contact", "delete_for_me", "clear", "pin_message", "event_invites", "status_publish", "albums"},
		"unavailable":         []string{"live_call_media", "rsvp", "payments", "live_location_stream", "native_broadcast_lists", "locked_chats", "account_restore", "device_unlink", "catalog_management", "custom_lists", "personal_photo_update"}}
	if chat == "" {
		return out, nil
	}
	jid, err := recipientJID(chat)
	if err != nil {
		return nil, err
	}
	out["chat_jid"] = jid.String()
	out["can_send"] = "unknown"
	if rules.authorize("send_message", object{"recipient": chat}) != nil {
		out["can_send"] = false
		out["reason"] = "delegation"
		return out, nil
	}
	if s.health().connection != "connected" {
		out["can_send"] = false
		out["reason"] = "offline"
		return out, nil
	}
	switch jid.Server {
	case types.GroupServer:
		info, err := s.client.GetGroupInfo(ctx, jid)
		if err != nil {
			out["reason"] = err.Error()
			break
		}
		admin := isAdmin(s.client, info)
		out["admin"], out["admins_only"], out["can_send"] = admin, info.IsAnnounce, !info.Suspended && (!info.IsAnnounce || admin)
	case types.NewsletterServer:
		info, err := s.client.GetNewsletterInfo(ctx, jid)
		if err != nil {
			out["reason"] = err.Error()
			break
		}
		if info.ViewerMeta != nil {
			role := info.ViewerMeta.Role
			out["role"] = role
			out["can_send"] = role == types.NewsletterRoleAdmin || role == types.NewsletterRoleOwner
		}
	}
	return out, nil
}

func (b *bridgeMCP) agentTool(ctx context.Context, op string, raw json.RawMessage) (any, error) {
	var r operation
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, err
	}
	switch op {
	case "list_events", "wait_for_events":
		var q eventQuery
		if err := json.Unmarshal(raw, &q); err != nil {
			return nil, err
		}
		data, err := b.store.readEvents(ctx, q, op == "wait_for_events")
		if err == nil {
			data["sync_status"] = b.session.Load().status()
		}
		return data, err
	case "get_capabilities", "get_message_info", "list_actions", "list_calls", "list_labels":
		return b.localQuery(ctx, op, r)
	case "group_info", "list_groups", "channel_info", "contact_info", "account_info", "search_address_book":
		return b.networkQuery(ctx, op, r)
	case "message_action", "chat_action", "group_action", "channel_action", "account_action", "call_action":
		return b.perform(ctx, op, r)
	default:
		return nil, invalid("unknown tool")
	}
}

type batchItem struct {
	Tool      string `json:"tool"`
	Arguments object `json:"arguments"`
}

func (b *bridgeMCP) batch(ctx context.Context, raw json.RawMessage, schemas map[string]*jsonschema.Resolved) (object, error) {
	var request struct {
		Items   []batchItem `json:"items"`
		Preview bool        `json:"preview"`
	}
	if err := json.Unmarshal(raw, &request); err != nil {
		return nil, err
	}
	results := []object{}
	seenKeys := map[string]bool{}
	rules, err := permissions(b.accountID)
	if err != nil {
		return nil, err
	}
	for i, item := range request.Items {
		if ctx.Err() != nil {
			break
		}
		args := item.Arguments
		entry := object{"index": i, "tool": item.Tool}
		results = append(results, entry)
		schema := schemas[item.Tool]
		if args == nil || schema == nil || args["account"] != nil {
			entry["error"] = "invalid tool or nested account"
			continue
		}
		if item.Tool != "download_media" {
			if strings.TrimSpace(fmt.Sprint(args["idempotency_key"])) == "" || args["idempotency_key"] == nil {
				entry["error"] = "provide a unique idempotency_key per item"
				continue
			}
			key, _ := args["idempotency_key"].(string)
			if seenKeys[key] {
				entry["error"] = "repeated item key"
				continue
			}
			seenKeys[key] = true
			if request.Preview {
				args["preview"] = true
			}
		} else if request.Preview {
			entry["state"] = "preview"
			continue
		}
		if err := schema.Validate(args); err != nil {
			entry["error"] = err.Error()
			continue
		}
		if err := rules.authorize(item.Tool, args); err != nil {
			entry["error"] = err.Error()
			continue
		}
		data, err := json.Marshal(args)
		if err != nil {
			return nil, err
		}
		value, err := b.call(ctx, item.Tool, data)
		if err != nil {
			entry["error"] = err.Error()
		} else {
			entry["result"] = value
		}
	}
	return object{"items": results, "processed": len(results), "remaining": len(request.Items) - len(results)}, nil
}
