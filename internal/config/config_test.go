package config

import (
	"encoding/base64"
	"os"
	"reflect"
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

func TestLoadSupportsPureEnvProductionConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	lanKey := base64.StdEncoding.EncodeToString(make([]byte, 32))
	secretKey := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	t.Setenv("AOTA_ADMIN_TOKEN", "prod-admin-secret-token")
	t.Setenv("AOTA_PRIMARY_DOMAIN", "https://ota.example.com")
	t.Setenv("AOTA_SECONDARY_DOMAINS", "https://dl1.example.com, https://dl2.example.com ,")
	t.Setenv("AOTA_ORGANIZATION", "Acme Mobile")
	t.Setenv("AOTA_BUNDLE_ID_PREFIX", "com.acme.ota")
	t.Setenv("AOTA_MCP_ENABLED", "true")
	t.Setenv("AOTA_SECRET_KEY", secretKey)
	t.Setenv("AOTA_PRIVATE_S3", "true")
	t.Setenv("AOTA_LAN_CACHE_ORIGIN", "https://lan-ota.example.com/")
	t.Setenv("AOTA_OFFICE_NETWORKS", "192.0.2.10/32, 198.51.100.0/24")
	t.Setenv("AOTA_TRUSTED_PROXIES", "127.0.0.1, 172.16.0.0/12")
	t.Setenv("AOTA_LAN_CACHE_KEY", lanKey)

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("pure-env production configuration failed: %v", err)
	}
	if cfg.Server.Organization != "Acme Mobile" {
		t.Fatalf("Organization = %q, want %q", cfg.Server.Organization, "Acme Mobile")
	}
	if cfg.Server.BundleIDPrefix != "com.acme.ota" {
		t.Fatalf("BundleIDPrefix = %q, want %q", cfg.Server.BundleIDPrefix, "com.acme.ota")
	}
	if want := []string{"https://dl1.example.com", "https://dl2.example.com"}; !reflect.DeepEqual(cfg.Server.SecondaryDomains, want) {
		t.Fatalf("SecondaryDomains = %v, want %v", cfg.Server.SecondaryDomains, want)
	}
	if !cfg.Server.PrivateS3 || !cfg.Server.MCPEnabled {
		t.Fatalf("expected PrivateS3 and MCPEnabled true, got private_s3=%v mcp=%v", cfg.Server.PrivateS3, cfg.Server.MCPEnabled)
	}
	if cfg.Server.LANCache.Origin != "https://lan-ota.example.com" {
		t.Fatalf("LANCache.Origin = %q, want trimmed origin", cfg.Server.LANCache.Origin)
	}
	if want := []string{"192.0.2.10/32", "198.51.100.0/24"}; !reflect.DeepEqual(cfg.Server.LANCache.OfficeNetworks, want) {
		t.Fatalf("OfficeNetworks = %v, want %v", cfg.Server.LANCache.OfficeNetworks, want)
	}
	if want := []string{"127.0.0.1", "172.16.0.0/12"}; !reflect.DeepEqual(cfg.Server.LANCache.TrustedProxies, want) {
		t.Fatalf("TrustedProxies = %v, want %v", cfg.Server.LANCache.TrustedProxies, want)
	}
	if len(cfg.Server.SecretKey) != 32 || len(cfg.Server.LANCache.Key) != 32 {
		t.Fatalf("expected 32-byte keys, got secret=%d lan=%d", len(cfg.Server.SecretKey), len(cfg.Server.LANCache.Key))
	}
}

func TestLoadRejectsInvalidPureEnvValuesAndDefaultsTrustedProxiesEmpty(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AOTA_ADMIN_TOKEN", "prod-admin-secret-token")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("default env load failed: %v", err)
	}
	if cfg.Server.LANCache.TrustedProxies == nil || len(cfg.Server.LANCache.TrustedProxies) != 0 {
		t.Fatalf("TrustedProxies = %#v, want non-nil empty slice (fail-closed in Gin)", cfg.Server.LANCache.TrustedProxies)
	}

	t.Setenv("AOTA_PRIVATE_S3", "not-a-bool")
	if _, err := Load(""); err == nil {
		t.Fatal("accepted invalid AOTA_PRIVATE_S3 boolean")
	}

	t.Setenv("AOTA_PRIVATE_S3", "true")
	t.Setenv("AOTA_LAN_CACHE_ORIGIN", "https://lan.example.com")
	t.Setenv("AOTA_OFFICE_NETWORKS", "not-a-cidr")
	t.Setenv("AOTA_LAN_CACHE_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if _, err := Load(""); err == nil {
		t.Fatal("accepted invalid CIDR in AOTA_OFFICE_NETWORKS")
	}
}
