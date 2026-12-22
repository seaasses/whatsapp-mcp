package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/mattn/go-sqlite3"
)

type accountRegistry struct {
	db  *sql.DB
	dir string
}

// The registry owns account identity. The existing device and message
// databases stay where they are, including during migration and renames.
func openAccountRegistry(ctx context.Context, dir, legacyPrimary, legacyAccounts string) (*accountRegistry, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	dsn, err := sqliteURL(dir, "accounts.db", url.Values{
		"_busy_timeout": {"5000"}, "_txlock": {"immediate"},
	})
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, err
	}
	registry := &accountRegistry{db: db, dir: dir}
	if err := registry.migrate(ctx, legacyPrimary, legacyAccounts); err != nil {
		db.Close()
		return nil, err
	}
	return registry, nil
}

func (r *accountRegistry) migrate(ctx context.Context, primary, configured string) error {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch version {
	case 0:
		var legacy []accountConfig
		if primary == "" && configured == "" {
			// Only synthesize the historical alias for an existing pre-registry store.
			legacySession := filepath.Join(filepath.Dir(r.dir), "store", "whatsapp.db")
			if _, err := os.Stat(legacySession); err == nil {
				primary = "default"
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if primary != "" || configured != "" {
			legacy, err = legacyAccountConfigs(primary, configured)
			if err != nil {
				return err
			}
		}
		if _, err := tx.ExecContext(ctx, `CREATE TABLE accounts (
			id TEXT PRIMARY KEY NOT NULL,
			alias TEXT UNIQUE NOT NULL,
			store_dir TEXT UNIQUE NOT NULL
		)`); err != nil {
			return err
		}
		for _, config := range legacy {
			if _, err := tx.ExecContext(ctx, "INSERT INTO accounts (id, alias, store_dir) VALUES (?, ?, ?)",
				newAccountID(), config.alias, config.dir); err != nil {
				return err
			}
		}
		fallthrough
	case 1:
		if _, err := tx.ExecContext(ctx, `ALTER TABLE accounts ADD COLUMN owner_jid TEXT;
			ALTER TABLE accounts ADD COLUMN session_dir TEXT NOT NULL DEFAULT '';
			CREATE UNIQUE INDEX accounts_owner_idx ON accounts(owner_jid) WHERE owner_jid IS NOT NULL;
			PRAGMA user_version = 2;`); err != nil {
			return err
		}
	case 2:
	default:
		return fmt.Errorf("unsupported accounts database schema version %d", version)
	}
	return tx.Commit()
}

func newAccountID() string {
	return strings.ToLower(rand.Text())
}

func (r *accountRegistry) list(ctx context.Context) ([]accountConfig, error) {
	rows, err := r.db.QueryContext(ctx, "SELECT id, alias, store_dir, coalesce(owner_jid, ''), session_dir FROM accounts ORDER BY alias")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var configs []accountConfig
	for rows.Next() {
		var config accountConfig
		if err := rows.Scan(&config.id, &config.alias, &config.dir, &config.ownerJID, &config.sessionDir); err != nil {
			return nil, err
		}
		configs = append(configs, config)
	}
	return configs, rows.Err()
}

func chooseAccount(configs []accountConfig, alias string) (accountConfig, error) {
	if len(configs) == 0 {
		return accountConfig{}, errors.New("no WhatsApp account is registered; use add_account or --add-account with an alias chosen by the user")
	}
	if alias == "" && len(configs) == 1 {
		return configs[0], nil
	}
	names := make([]string, 0, len(configs))
	for _, config := range configs {
		if config.alias == alias {
			return config, nil
		}
		names = append(names, config.alias)
	}
	if alias == "" {
		return accountConfig{}, fmt.Errorf("specify account using one of: %s", strings.Join(names, ", "))
	}
	return accountConfig{}, fmt.Errorf("unknown account %q; available aliases: %s", alias, strings.Join(names, ", "))
}

func checkAlias(alias string) error {
	if !validAlias.MatchString(alias) {
		return errors.New("invalid alias; use 1–32 lowercase letters, numbers, dashes or underscores, starting with a letter or number")
	}
	return nil
}

func accountWriteError(err error, alias string) error {
	var sqliteErr sqlite3.Error
	if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
		return fmt.Errorf("account alias %q is already in use", alias)
	}
	return err
}

func (r *accountRegistry) add(ctx context.Context, alias string) (accountConfig, error) {
	if err := checkAlias(alias); err != nil {
		return accountConfig{}, err
	}
	id := newAccountID()
	config := accountConfig{id: id, alias: alias, dir: filepath.Join(r.dir, id)}
	_, err := r.db.ExecContext(ctx, "INSERT INTO accounts (id, alias, store_dir) VALUES (?, ?, ?)",
		config.id, config.alias, config.dir)
	if err != nil {
		return accountConfig{}, accountWriteError(err, alias)
	}
	return config, nil
}

func (r *accountRegistry) rename(ctx context.Context, alias, newAlias string) (accountConfig, error) {
	if err := checkAlias(alias); err != nil {
		return accountConfig{}, err
	}
	if err := checkAlias(newAlias); err != nil {
		return accountConfig{}, err
	}
	configs, err := r.list(ctx)
	if err != nil {
		return accountConfig{}, err
	}
	config, err := chooseAccount(configs, alias)
	if err != nil {
		return accountConfig{}, err
	}
	result, err := r.db.ExecContext(ctx, "UPDATE accounts SET alias = ? WHERE id = ? AND alias = ?",
		newAlias, config.id, config.alias)
	if err != nil {
		return accountConfig{}, accountWriteError(err, newAlias)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return accountConfig{}, err
	}
	if count != 1 {
		return accountConfig{}, errors.New("account alias changed during the request; list accounts and retry")
	}
	config.alias = newAlias
	return config, nil
}

// A conditional write keeps an account permanently bound to the same WhatsApp
// number. An empty sessionDir binds an existing device without changing paths.
func (r *accountRegistry) bindSession(ctx context.Context, id, jid, sessionDir string) error {
	result, err := r.db.ExecContext(ctx, `UPDATE accounts
		SET owner_jid = ?, session_dir = CASE WHEN ? = '' THEN session_dir ELSE ? END
		WHERE id = ? AND (owner_jid IS NULL OR owner_jid = ?)`, jid, sessionDir, sessionDir, id, jid)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			return errors.New("this WhatsApp number is already registered to another alias")
		}
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("the paired number does not match this account")
	}
	return nil
}

func (r *accountRegistry) validateNumber(ctx context.Context, id, jid string) error {
	configs, err := r.list(ctx)
	if err != nil {
		return err
	}
	for _, config := range configs {
		if config.id == id && config.ownerJID != "" && config.ownerJID != jid {
			return errors.New("the paired number does not match this account")
		}
		if config.id != id && config.ownerJID == jid {
			return errors.New("this WhatsApp number is already registered to another alias")
		}
	}
	return nil
}
