package main

import (
	"context"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"os"
)

func isAdmin(c *whatsmeow.Client, info *types.GroupInfo) bool {
	own, lid := c.Store.GetJID().ToNonAD(), c.Store.GetLID().ToNonAD()
	for _, p := range info.Participants {
		if !p.IsAdmin && !p.IsSuperAdmin {
			continue
		}
		for _, jid := range []types.JID{p.JID, p.LID, p.PhoneNumber} {
			if !jid.IsEmpty() && (jid.ToNonAD() == own || jid.ToNonAD() == lid) {
				return true
			}
		}
	}
	return false
}
func requireAdmin(ctx context.Context, c *whatsmeow.Client, jid types.JID) error {
	info, err := c.GetGroupInfo(ctx, jid)
	if err != nil {
		return err
	}
	if !isAdmin(c, info) {
		return invalid("group administrator required")
	}
	return nil
}

func userJIDs(raw []string) ([]types.JID, error) {
	seen := map[types.JID]bool{}
	var result []types.JID
	for _, v := range raw {
		jid, err := recipientJID(v)
		if err != nil || jid.Server != types.HiddenUserServer && jid.Server != types.DefaultUserServer {
			return nil, invalid("expected individual JIDs or complete numbers")
		}
		jid = jid.ToNonAD()
		if !seen[jid] {
			result = append(result, jid)
			seen[jid] = true
		}
	}
	return result, nil
}

func groups(ctx context.Context, c *whatsmeow.Client, member string) (object, error) {
	var target types.JID
	if member != "" {
		var err error
		target, err = recipientJID(member)
		if err != nil {
			return nil, err
		}
	}
	all, err := c.GetJoinedGroups(ctx)
	if err != nil {
		return nil, err
	}
	items := []object{}
	for _, g := range all {
		if member != "" {
			found := false
			for _, p := range g.Participants {
				if p.JID == target || p.PhoneNumber == target || p.LID == target {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		items = append(items, object{"chat_jid": g.JID.String(), "name": g.Name, "admin": isAdmin(c, g), "community": g.IsParent, "parent": g.LinkedParentJID.String(), "participants": max(g.ParticipantCount, len(g.Participants)), "admins_only": g.IsAnnounce})
	}
	return object{"groups": items}, nil
}

func groupAction(ctx context.Context, c *whatsmeow.Client, chat types.JID, r operation) (object, error) {
	users, err := userJIDs(r.Participants)
	if err != nil {
		return nil, err
	}
	switch r.Action {
	case "create", "create_community":
		if r.Name == "" {
			return nil, invalid("name required")
		}
		req := whatsmeow.ReqCreateGroup{Name: r.Name, Participants: users}
		req.IsParent = r.Action == "create_community"
		if r.Target != "" {
			parent, err := recipientJID(r.Target)
			if err != nil || parent.Server != types.GroupServer {
				return nil, invalid("invalid parent community")
			}
			req.LinkedParentJID = parent
		}
		g, err := c.CreateGroup(ctx, req)
		if err != nil {
			return nil, err
		}
		return object{"result_id": g.JID.String(), "group": g}, nil
	case "join":
		if r.Code == "" {
			return nil, invalid("invite code required")
		}
		jid, err := c.JoinGroupWithLink(ctx, r.Code)
		return object{"result_id": jid.String()}, err
	}
	if chat.Server != types.GroupServer {
		return nil, invalid("group JID required")
	}
	if r.Action == "leave" {
		return nil, c.LeaveGroup(ctx, chat)
	}
	if err := requireAdmin(ctx, c, chat); err != nil {
		return nil, err
	}
	switch r.Action {
	case "add", "remove", "promote", "demote", "approve", "reject":
		if len(users) == 0 {
			return nil, invalid("participants required")
		}
		var changes []types.GroupParticipant
		if r.Action == "approve" || r.Action == "reject" {
			changes, err = c.UpdateGroupRequestParticipants(ctx, chat, users, whatsmeow.ParticipantRequestChange(r.Action))
		} else {
			changes, err = c.UpdateGroupParticipants(ctx, chat, users, whatsmeow.ParticipantChange(r.Action))
		}
		failed := 0
		for _, p := range changes {
			if p.Error != 0 {
				failed++
			}
		}
		return object{"participants": changes, "failed": failed}, err
	case "rename":
		if r.Name == "" {
			return nil, invalid("name required")
		}
		return nil, c.SetGroupName(ctx, chat, r.Name)
	case "description":
		return nil, c.SetGroupDescription(ctx, chat, r.Text)
	case "photo", "remove_photo":
		var image []byte
		if r.Action == "photo" {
			image, err = os.ReadFile(r.Path)
			if err != nil {
				return nil, invalid("could not read group photo")
			}
			if len(image) < 3 || image[0] != 255 || image[1] != 216 {
				return nil, invalid("use a JPEG group photo")
			}
		}
		id, err := c.SetGroupPhoto(ctx, chat, image)
		return object{"result_id": id}, err
	case "reset_invite":
		link, err := c.GetGroupInviteLink(ctx, chat, true)
		return object{"invite": link}, err
	case "link", "unlink":
		child, err := recipientJID(r.Target)
		if err != nil || child.Server != types.GroupServer || child == chat {
			return nil, invalid("supply a different group target_jid")
		}
		if r.Action == "link" {
			return nil, c.LinkGroup(ctx, chat, child)
		}
		return nil, c.UnlinkGroup(ctx, chat, child)
	case "lock", "announcements", "join_approval", "admin_add_only":
		if r.Enabled == nil {
			return nil, invalid("specify enabled")
		}
		switch r.Action {
		case "lock":
			return nil, c.SetGroupLocked(ctx, chat, *r.Enabled)
		case "announcements":
			return nil, c.SetGroupAnnounce(ctx, chat, *r.Enabled)
		case "join_approval":
			return nil, c.SetGroupJoinApprovalMode(ctx, chat, *r.Enabled)
		default:
			mode := types.GroupMemberAddModeAllMember
			if *r.Enabled {
				mode = types.GroupMemberAddModeAdmin
			}
			return nil, c.SetGroupMemberAddMode(ctx, chat, mode)
		}
	}
	return nil, invalid("unsupported group operation")
}
