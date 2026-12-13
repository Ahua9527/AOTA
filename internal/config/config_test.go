package config

import (
	"os"
	"testing"
)

func TestLoadRejectsUnsafeStartupConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AOTA_ADMIN_TOKEN", "")
	t.Setenv("AOTA_DATA_DIR", "")
	// Legacy FENFA_* variables must be ignored.
	t.Setenv("FENFA_ADMIN_TOKEN", "legacy-should-be-ignored")
	t.Setenv("FENFA_DATA_DIR", "/tmp/legacy-ignored")
	if _, err := Load(""); err == nil {
		t.Fatal("accepted missing credentials or fell back to legacy FENFA_ADMIN_TOKEN")
	}
	t.Setenv("AOTA_ADMIN_TOKEN", "change-me")
	if _, err := Load(""); err == nil {
		t.Fatal("accepted the documented example token")
	}
	t.Setenv("AOTA_ADMIN_TOKEN", "test-only-admin")
	cfg, err := Load("")
	if err != nil {
		t.Fatalf("environment-only configuration: %v", err)
	}
	if cfg.Server.DataDir != "data" {
		t.Fatalf("DataDir = %q, want default \"data\" (legacy FENFA_DATA_DIR must be ignored)", cfg.Server.DataDir)
	}
	if _, err := Load("missing.json"); err == nil {
		t.Fatal("ignored a missing explicitly named file")
	}
	if err := os.WriteFile("config.json", []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(""); err == nil {
		t.Fatal("ignored malformed configuration in the presence of credentials")
	}
}
