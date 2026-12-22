package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestAccountRegistryKeepsLegacyIdentityAndStorageAfterRename(t *testing.T) {
	ctx := context.Background()
	dir := filepath.Join(t.TempDir(), "account-stores")
	registry, err := openAccountRegistry(ctx, dir, "pessoal", "pessoal,trabalho")
	if err != nil {
		t.Fatal(err)
	}
	configs, err := registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	personal, err := chooseAccount(configs, "pessoal")
	if err != nil || personal.dir != "store" {
		t.Fatalf("primary store changed: %+v (%v)", personal, err)
	}
	work, err := chooseAccount(configs, "trabalho")
	if err != nil || work.dir != filepath.Join("account-stores", "trabalho") {
		t.Fatalf("legacy work store changed: %+v (%v)", work, err)
	}
	renamed, err := registry.rename(ctx, "trabalho", "empresa")
	if err != nil || renamed.id != work.id || renamed.dir != work.dir {
		t.Fatalf("rename changed identity or storage: %+v (%v)", renamed, err)
	}
	if err := registry.db.Close(); err != nil {
		t.Fatal(err)
	}

	// Old environment settings cannot revert a rename at the next startup.
	registry, err = openAccountRegistry(ctx, dir, "pessoal", "pessoal,trabalho")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.db.Close()
	if _, err := registry.add(ctx, "trabalho"); err != nil {
		t.Fatal(err)
	}
	configs, err = registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := chooseAccount(configs, "empresa")
	if err != nil || reopened != renamed {
		t.Fatalf("renamed account was not preserved: %+v (%v)", reopened, err)
	}
	newWork, err := chooseAccount(configs, "trabalho")
	if err != nil || newWork.id == work.id || newWork.dir != filepath.Join(dir, newWork.id) {
		t.Fatalf("new account reused a legacy store: %+v (%v)", newWork, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "accounts.db")); err != nil {
		t.Fatal(err)
	}
}

func TestAccountRegistryImportsAnUnconfiguredLegacyStore(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store := filepath.Join(root, "store")
	if err := os.Mkdir(store, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(store, "whatsapp.db"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	registry, err := openAccountRegistry(ctx, filepath.Join(root, "account-stores"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	defer registry.db.Close()
	configs, err := registry.list(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(configs) != 1 || configs[0].alias != "default" || configs[0].dir != "store" {
		t.Fatalf("legacy store was not imported: %+v", configs)
	}
}
