package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMigrateVolatileDataDirCopiesExistingDB(t *testing.T) {
	tmp := t.TempDir()
	oldDir := filepath.Join(tmp, "var", "lib", "tesla-sentry")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "sentry-index.db"), []byte("sqlite-db-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldDir, "sentry-index.db-wal"), []byte("wal-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(tmp, "etc", "tesla-sentry", "config.json")
	cfg := Default()
	cfg.DataDir = oldDir

	migrated := migrateVolatileDataDir(cfgPath, &cfg, func(dir string) bool {
		return dir == oldDir
	})
	if !migrated {
		t.Fatalf("expected migration to trigger for volatile data dir")
	}

	wantDir := filepath.Join(tmp, "etc", "tesla-sentry", "data")
	if cfg.DataDir != wantDir {
		t.Fatalf("expected DataDir %q, got %q", wantDir, cfg.DataDir)
	}
	gotDB, err := os.ReadFile(filepath.Join(wantDir, "sentry-index.db"))
	if err != nil || string(gotDB) != "sqlite-db-bytes" {
		t.Fatalf("expected migrated DB bytes, got %q err=%v", string(gotDB), err)
	}
	gotWAL, err := os.ReadFile(filepath.Join(wantDir, "sentry-index.db-wal"))
	if err != nil || string(gotWAL) != "wal-bytes" {
		t.Fatalf("expected migrated WAL bytes, got %q err=%v", string(gotWAL), err)
	}

	// Non-volatile path must not migrate.
	if migrateVolatileDataDir(cfgPath, &cfg, func(string) bool { return false }) {
		t.Fatalf("expected no migration for persistent path")
	}
}
