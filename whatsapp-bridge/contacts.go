package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"strings"
	"unicode"

	"github.com/mattn/go-sqlite3"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/types"
	"golang.org/x/text/unicode/norm"
)

//go:embed directory.sql
var contactSchema string

func init() {
	sql.Register("whatsapp_history", &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
		return c.RegisterFunc("fold", fold, true)
	}})
}

func fold(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(value))
}

func phoneDigits(value string) string {
	var result strings.Builder
	for _, r := range value {
		switch {
		case r >= '0' && r <= '9':
			result.WriteRune(r)
		case strings.ContainsRune("+()- .", r):
		default:
			return ""
		}
	}
	return result.String()
}

// Read only verified LID/phone pairs from this session. Never infer a link
// from similar names, suffixes or the order in which chats were created.
func (s *MessageStore) refreshContacts(ctx context.Context, client *whatsmeow.Client) error {
	contacts, err := client.Store.Contacts.GetAllContacts(ctx)
	if err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT jid FROM chats")
	if err != nil {
		return err
	}
	var chats []types.JID
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		if jid, err := types.ParseJID(raw); err == nil {
			chats = append(chats, jid)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	type entry struct{ jid, other, full, profile, business string }
	entries := make([]entry, 0, len(chats))
	for _, chat := range chats {
		if client.Store.ChatSettings != nil {
			flags, err := client.Store.ChatSettings.GetChatSettings(ctx, chat)
			if err != nil {
				return err
			}
			if flags.Found {
				var until int64
				if !flags.MutedUntil.IsZero() {
					until = flags.MutedUntil.Unix()
				}
				_, err = s.db.ExecContext(ctx, `INSERT INTO chat_flags(chat_jid,muted_until,pinned,archived) VALUES(?,?,?,?)
                ON CONFLICT(chat_jid) DO UPDATE SET muted_until=coalesce(chat_flags.muted_until,excluded.muted_until),
                pinned=coalesce(chat_flags.pinned,excluded.pinned),archived=coalesce(chat_flags.archived,excluded.archived)
                WHERE chat_flags.muted_until IS NULL OR chat_flags.pinned IS NULL OR chat_flags.archived IS NULL`, chat.String(), until, flags.Pinned, flags.Archived)
				if err != nil {
					return err
				}
			}
		}
		if chat.Server != types.HiddenUserServer && chat.Server != types.DefaultUserServer {
			continue
		}
		var other types.JID
		if chat.Server == types.HiddenUserServer {
			other, err = client.Store.LIDs.GetPNForLID(ctx, chat)
		} else {
			other, err = client.Store.LIDs.GetLIDForPN(ctx, chat)
		}
		if err != nil {
			return err
		}
		a, b := contacts[chat], contacts[other]
		e := entry{jid: chat.String(), full: a.FullName, profile: a.PushName, business: a.BusinessName}
		if !other.IsEmpty() {
			e.other = other.String()
		}
		if e.full == "" {
			e.full = b.FullName
		}
		if e.profile == "" {
			e.profile = b.PushName
		}
		if e.business == "" {
			e.business = b.BusinessName
		}
		entries = append(entries, e)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	stmt, err := tx.PrepareContext(ctx, `INSERT INTO contact_names(jid,other_jid,full_name,profile,business) VALUES(?,?,?,?,?)
 ON CONFLICT(jid) DO UPDATE SET other_jid=excluded.other_jid,full_name=excluded.full_name,profile=excluded.profile,business=excluded.business
 WHERE (other_jid,full_name,profile,business) != (excluded.other_jid,excluded.full_name,excluded.profile,excluded.business)`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, e := range entries {
		if _, err = stmt.ExecContext(ctx, e.jid, e.other, e.full, e.profile, e.business); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *MessageStore) setNickname(ctx context.Context, jid, nickname string) (object, error) {
	nickname = strings.TrimSpace(nickname)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var linked sql.NullString
	if err = tx.QueryRowContext(ctx, "SELECT linked_jid FROM directory WHERE jid=? AND (jid LIKE '%@lid' OR jid LIKE '%@s.whatsapp.net')", jid).Scan(&linked); err != nil {
		return nil, errors.New("choose an existing direct chat JID")
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM nicknames WHERE jid IN (?,?)", jid, linked); err != nil {
		return nil, err
	}
	if nickname != "" {
		if _, err = tx.ExecContext(ctx, "INSERT INTO nicknames(jid,nickname) VALUES(?,?)", jid, nickname); err != nil {
			return nil, err
		}
	}
	return object{"jid": jid, "nickname": nickname}, tx.Commit()
}

func (d *reader) linked(jid string) (string, error) {
	var other string
	err := d.tx.QueryRowContext(d.ctx, `SELECT CASE WHEN jid=? THEN other_jid ELSE jid END FROM contact_names WHERE jid=? OR other_jid=? ORDER BY jid=? DESC LIMIT 1`, jid, jid, jid, jid).Scan(&other)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return other, err
}
