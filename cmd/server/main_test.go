package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// An upgraded instance whose data directory still holds only fenfa.db must
// refuse to start instead of opening a new, empty aota.db (PR #53 FAIL).
func TestDefaultDBPathRefusesLegacyOnlyDataDir(t *testing.T) {
	dir := t.TempDir()
	legacy := filepath.Join(dir, "fenfa.db")
	if err := os.WriteFile(legacy, []byte("old data"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := defaultDBPath(dir)
	if err == nil || !strings.Contains(err.Error(), "rename fenfa.db to aota.db") || !strings.Contains(err.Error(), "AOTA_DB_PATH") {
		t.Fatalf("want refusal with migration steps, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "aota.db")); !os.IsNotExist(err) {
		t.Fatalf("aota.db must not be created: %v", err)
	}
	if b, err := os.ReadFile(legacy); err != nil || string(b) != "old data" {
		t.Fatalf("fenfa.db changed: %q, %v", b, err)
	}
}
