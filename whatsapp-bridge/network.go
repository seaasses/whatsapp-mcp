package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	"go.mau.fi/whatsmeow/proto/waSyncAction"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

func (b *bridgeMCP) networkQuery(ctx context.Context, op string, r operation) (object, error) {
	s := b.session.Load()
	c := s.client
	var jid types.JID
	var err error
	if r.Chat != "" {
		jid, err = recipientJID(r.Chat)
		if err != nil {
			return nil, err
		}
	}
	if op == "search_address_book" {
		if c == nil || c.Store == nil {
			return nil, invalid("no linked address book")
		}
		book, err := c.Store.Contacts.GetAllContacts(ctx)
		if err != nil {
			return nil, err
		}
		var keys []string
		results := map[string]object{}
		for j, contact := range book {
			if !strings.Contains(fold(strings.Join([]string{j.String(), contact.FullName, contact.PushName, contact.BusinessName, contact.FirstName}, " ")), fold(r.Text)) {
				continue
			}
			keys = append(keys, j.String())
			results[j.String()] = object{"jid": j.String(), "name": contact.FullName, "profile": contact.PushName, "business": contact.BusinessName}
		}
		slices.Sort(keys)
		items := []object{}
		for _, key := range keys {
			items = append(items, results[key])
			if len(items) == 100 {
				break
			}
		}
		return object{"items": items, "matches": len(keys)}, nil
	}
	if s.health().connection != "connected" {
		return nil, invalid("requires an active WhatsApp session")
	}
	var result any
	switch op {
	case "list_groups":
		return groups(ctx, c, r.Target)
	case "group_info":
		if r.Action == "inspect_invite" {
			if r.Code == "" {
				return nil, invalid("invite code required")
			}
			result, err = c.GetGroupInfoFromLink(ctx, r.Code)
			break
		}
		if jid.Server != types.GroupServer {
			return nil, invalid("expected a group")
		}
		switch r.Action {
		case "details":
			g, err := c.GetGroupInfo(ctx, jid)
			if err != nil {
				return nil, err
			}
			return object{"group": g, "admin": isAdmin(c, g)}, nil
		case "invite":
			result, err = c.GetGroupInviteLink(ctx, jid, false)
		case "requests":
			result, err = c.GetGroupRequestParticipants(ctx, jid)
		case "subgroups":
			result, err = c.GetSubGroups(ctx, jid)
		case "community_participants":
			result, err = c.GetLinkedGroupsParticipants(ctx, jid)
		}
	case "contact_info":
		switch r.Action {
		case "check_number":
			phone := phoneDigits(r.Number)
			if phone == "" {
				return nil, invalid("phone_number must include the country code")
			}
			checks, err := c.IsOnWhatsApp(ctx, []string{"+" + phone})
			if err != nil {
				return nil, err
			}
			var items []object
			for _, check := range checks {
				items = append(items, object{"registered": check.IsIn, "jid": check.JID.String()})
			}
			result = items
		case "resolve_link":
			if r.Code == "" {
				return nil, invalid("contact link required")
			}
			result, err = c.ResolveContactQRLink(ctx, r.Code)
		default:
			if jid.IsEmpty() {
				return nil, invalid("chat_jid required")
			}
			switch r.Action {
			case "photo":
				pic, err := c.GetProfilePictureInfo(ctx, jid, nil)
				if err != nil {
					return nil, err
				}
				if pic != nil {
					result = object{"url": pic.URL, "id": pic.ID, "type": pic.Type}
				}
			case "business":
				result, err = c.GetBusinessProfile(ctx, jid)
			case "presence":
				var value string
				var stamp int64
				err = b.store.db.QueryRowContext(ctx, "SELECT value,changed_ms FROM attributes WHERE chat_jid=? AND id='' AND name='presence'", jid.String()).Scan(&value, &stamp)
				if errors.Is(err, sql.ErrNoRows) {
					return object{"state": "unknown"}, nil
				}
				if err != nil {
					return nil, err
				}
				return object{"last_observation": json.RawMessage(value), "observed_ms": stamp}, nil
			case "devices":
				result, err = c.GetUserDevices(ctx, []types.JID{jid})
			case "profile":
				m, err := c.GetUserInfo(ctx, []types.JID{jid})
				if err != nil {
					return nil, err
				}
				items := []object{}
				for j, v := range m {
					items = append(items, object{"jid": j.String(), "about": v.Status, "picture_id": v.PictureID, "lid": v.LID.String()})
				}
				result = items
			}
		}
	case "account_info":
		switch r.Action {
		case "privacy":
			result, err = c.TryFetchPrivacySettings(ctx, true)
		case "status_audience":
			result, err = c.GetStatusPrivacy(ctx)
		case "blocklist":
			result, err = c.GetBlocklist(ctx, "")
		case "contact_link":
			result, err = c.GetContactQRLink(ctx, false)
		case "devices":
			result, err = c.GetUserDevices(ctx, []types.JID{s.jid})
		}
	case "channel_info":
		switch r.Action {
		case "subscriptions":
			result, err = c.GetSubscribedNewsletters(ctx)
		case "inspect_invite":
			if r.Code == "" {
				return nil, invalid("channel invite required")
			}
			result, err = c.GetNewsletterInfoWithInvite(ctx, r.Code)
		default:
			if jid.Server != types.NewsletterServer {
				return nil, invalid("channel JID required")
			}
			if r.Action == "details" {
				result, err = c.GetNewsletterInfo(ctx, jid)
				break
			}
			if r.Count == 0 {
				r.Count = 30
			}
			posts, err := c.GetNewsletterMessages(ctx, jid, &whatsmeow.GetNewsletterMessagesParams{Count: r.Count, Before: r.ServerID})
			if err != nil {
				return nil, err
			}
			items := []object{}
			for _, post := range posts {
				msg, meta := extractMessageMetadata(post.Message, jid.String())
				items = append(items, object{"server_id": post.MessageServerID, "message_id": post.MessageID, "timestamp": post.Timestamp, "views": post.ViewsCount, "reactions": post.ReactionCounts, "text": extractTextContent(msg), "metadata": meta})
			}
			result = items
		}
	default:
		return nil, invalid("unknown network query")
	}
	return object{"result": result}, err
}

func channelAction(ctx context.Context, c *whatsmeow.Client, j types.JID, r operation) (object, error) {
	if r.Action == "create" {
		if r.Name == "" {
			return nil, invalid("channel name required")
		}
		channel, err := c.CreateNewsletter(ctx, whatsmeow.CreateNewsletterParams{Name: r.Name, Description: r.Text})
		if err != nil {
			return nil, err
		}
		return object{"result_id": channel.ID.String(), "channel": channel}, nil
	}
	if j.Server != types.NewsletterServer {
		return nil, invalid("channel JID required")
	}
	switch r.Action {
	case "follow":
		return nil, c.FollowNewsletter(ctx, j)
	case "unfollow":
		return nil, c.UnfollowNewsletter(ctx, j)
	case "mute":
		if r.Enabled == nil {
			return nil, invalid("specify enabled")
		}
		return nil, c.NewsletterToggleMute(ctx, j, *r.Enabled)
	case "react", "mark_viewed":
		if r.ServerID < 1 {
			return nil, invalid("server_id required")
		}
		if r.Action == "react" {
			return nil, c.NewsletterSendReaction(ctx, j, r.ServerID, r.Text, "")
		}
		return nil, c.NewsletterMarkViewed(ctx, j, []int{r.ServerID})
	}
	return nil, invalid("unsupported channel action")
}

func accountAction(ctx context.Context, c *whatsmeow.Client, j types.JID, r operation) (object, error) {
	switch r.Action {
	case "name":
		if r.Name == "" {
			return nil, invalid("name required")
		}
		return nil, c.SendAppState(ctx, appstate.BuildSettingPushName(r.Name))
	case "about":
		return nil, c.SetStatusMessage(ctx, types.SetStatusInput{Text: &r.Text})
	case "privacy":
		allowed := map[string]string{"groupadd": "all contacts none", "last": "all contacts none", "status": "all contacts none", "profile": "all contacts none", "readreceipts": "all none", "online": "all match_last_seen", "calladd": "all known", "messages": "all contacts", "stickers": "contacts none"}
		if !slices.Contains(strings.Fields(allowed[r.Name]), r.Text) {
			return nil, invalid("unsupported privacy setting or value")
		}
		settings, err := c.SetPrivacySetting(ctx, types.PrivacySettingType(r.Name), types.PrivacySetting(r.Text))
		return object{"settings": settings}, err
	case "default_timer":
		if !slices.Contains([]int{0, 86400, 604800, 7776000}, r.Duration) {
			return nil, invalid("invalid timer")
		}
		return nil, c.SetDefaultDisappearingTimer(ctx, time.Duration(r.Duration)*time.Second)
	case "online", "offline":
		presence := types.PresenceAvailable
		if r.Action == "offline" {
			presence = types.PresenceUnavailable
		}
		return nil, c.SendPresence(ctx, presence)
	case "edit_label", "remove_label":
		if r.Label == "" || r.Action == "edit_label" && r.Name == "" {
			return nil, invalid("label_id and name required to edit a label")
		}
		return nil, c.SendAppState(ctx, appstate.BuildLabelEdit(r.Label, r.Name, int32(r.Color), r.Action == "remove_label"))
	case "reset_contact_link":
		code, err := c.GetContactQRLink(ctx, true)
		return object{"code": code}, err
	}
	if j.Server != types.DefaultUserServer && j.Server != types.HiddenUserServer {
		return nil, invalid("user JID required")
	}
	switch r.Action {
	case "save_contact":
		if r.Name == "" || j.Server != types.DefaultUserServer {
			return nil, invalid("name and phone JID required")
		}
		action := &waSyncAction.ContactAction{FirstName: &r.Name, FullName: &r.Name, PnJID: proto.String(j.String()), SaveOnPrimaryAddressbook: proto.Bool(true)}
		patch := appstate.PatchInfo{Type: appstate.WAPatchCriticalUnblockLow, Mutations: []appstate.MutationInfo{{Index: []string{appstate.IndexContact, j.String()}, Version: 2, Value: &waSyncAction.SyncActionValue{ContactAction: action}}}}
		return nil, c.SendAppState(ctx, patch)
	case "subscribe_presence":
		return nil, c.SubscribePresence(ctx, j)
	case "block", "unblock":
		old, err := c.GetBlocklist(ctx, "")
		if err != nil {
			return nil, err
		}
		_, err = c.UpdateBlocklist(ctx, j, events.BlocklistChangeAction(r.Action), old.DHash)
		return nil, err
	}
	return nil, invalid("unsupported account action")
}
