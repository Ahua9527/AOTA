package config

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"reflect"
	"strings"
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

func TestLoadSupportsServerlessCloudflareD1AndCloudRunEnv(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AOTA_ADMIN_TOKEN", "prod-admin-secret-token")
	t.Setenv("PORT", "9090")
	t.Setenv("AOTA_SERVERLESS", "true")
	t.Setenv("AOTA_AUTO_MIGRATE", "false")
	t.Setenv("AOTA_DB_DRIVER", "d1")
	t.Setenv("AOTA_D1_ACCOUNT_ID", "acct-1")
	t.Setenv("AOTA_D1_DATABASE_ID", "db-1")
	t.Setenv("AOTA_D1_API_TOKEN", "tok-1")
	t.Setenv("AOTA_STORAGE_TYPE", "s3")
	t.Setenv("AOTA_S3_ENDPOINT", "https://acct.r2.cloudflarestorage.com")
	t.Setenv("AOTA_S3_BUCKET", "aota")
	t.Setenv("AOTA_S3_ACCESS_KEY", "ak")
	t.Setenv("AOTA_S3_SECRET_KEY", "sk")
	t.Setenv("AOTA_SERVERLESS_SECRET", "serverless-secret-12345")
	t.Setenv("AOTA_GCP_CLOUD_TASKS_QUEUE", "projects/p1/locations/us-central1/queues/aota")
	t.Setenv("AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN", "https://aota.run.app")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("serverless direct D1 config failed: %v", err)
	}
	if cfg.Server.Port != "9090" {
		t.Fatalf("Port = %q, want 9090 from PORT fallback", cfg.Server.Port)
	}
	if !cfg.Server.Serverless || cfg.ShouldAutoMigrate() || cfg.ReadCacheTTL() != 0 {
		t.Fatalf("unexpected serverless defaults: serverless=%v autoMigrate=%v ttl=%v", cfg.Server.Serverless, cfg.ShouldAutoMigrate(), cfg.ReadCacheTTL())
	}
	if cfg.Server.Database.Driver != "d1" || cfg.Server.Database.D1AccountID != "acct-1" || cfg.Server.Database.D1DatabaseID != "db-1" {
		t.Fatalf("unexpected D1 config: %+v", cfg.Server.Database)
	}
	if cfg.Server.Storage.Type != "s3" || cfg.Server.Storage.S3Bucket != "aota" {
		t.Fatalf("unexpected storage bootstrap: %+v", cfg.Server.Storage)
	}

	// AOTA_PORT wins over PORT, and explicit read cache TTL overrides serverless default.
	t.Setenv("AOTA_PORT", "8080")
	t.Setenv("AOTA_READ_CACHE_TTL_SECONDS", "15")
	cfg2, err := Load("")
	if err != nil {
		t.Fatalf("override config failed: %v", err)
	}
	if cfg2.Server.Port != "8080" || cfg2.ReadCacheTTL().Seconds() != 15 {
		t.Fatalf("got port=%q ttl=%v, want 8080 / 15s", cfg2.Server.Port, cfg2.ReadCacheTTL())
	}
}

func TestLoadRejectsInvalidServerlessConfiguration(t *testing.T) {
	baseEnv := func(t *testing.T) {
		t.Helper()
		t.Chdir(t.TempDir())
		t.Setenv("AOTA_ADMIN_TOKEN", "prod-admin-secret-token")
		t.Setenv("AOTA_DB_DRIVER", "")
		t.Setenv("DATABASE_URL", "")
		t.Setenv("AOTA_DATABASE_URL", "")
		t.Setenv("AOTA_D1_ACCOUNT_ID", "")
		t.Setenv("AOTA_D1_DATABASE_ID", "")
		t.Setenv("AOTA_D1_API_TOKEN", "")
		t.Setenv("AOTA_SERVERLESS_SECRET", "")
		t.Setenv("AOTA_GCP_CLOUD_TASKS_QUEUE", "")
		t.Setenv("AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN", "")
		t.Setenv("AOTA_TASK_DISPATCH_URL", "")
		t.Setenv("AOTA_STORAGE_TYPE", "")
	}

	t.Run("bad db driver", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "mysql")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted unsupported driver")
		}
	})
	t.Run("postgres missing dsn", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "postgres")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted postgres without DATABASE_URL")
		}
	})
	t.Run("postgres invalid dsn", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "postgres")
		t.Setenv("DATABASE_URL", "mysql://user:pass@localhost/aota")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted non-postgres DATABASE_URL with postgres driver")
		}
	})
	t.Run("d1 missing creds", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "d1")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted d1 without credentials")
		}
	})
	t.Run("short serverless secret", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_SERVERLESS_SECRET", "short")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted short serverless secret")
		}
	})
	t.Run("placeholder serverless secret", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_SERVERLESS_SECRET", "change-me")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted placeholder serverless secret")
		}
	})
	t.Run("invalid cloud tasks queue", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_SERVERLESS_SECRET", "serverless-secret-12345")
		t.Setenv("AOTA_GCP_CLOUD_TASKS_QUEUE", "bad-queue-name")
		t.Setenv("AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN", "https://aota.run.app")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted invalid cloud tasks queue")
		}
	})
	t.Run("cloud tasks missing secret", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_GCP_CLOUD_TASKS_QUEUE", "projects/p/locations/us-central1/queues/q")
		t.Setenv("AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN", "https://aota.run.app")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted cloud tasks without serverless secret")
		}
	})
	t.Run("invalid storage type", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_STORAGE_TYPE", "gcs")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted invalid storage type")
		}
	})
	t.Run("invalid task dispatch url", func(t *testing.T) {
		baseEnv(t)
		t.Setenv("AOTA_TASK_DISPATCH_URL", "ftp://example.com/dispatch")
		if _, err := Load(""); err == nil {
			t.Fatal("accepted invalid task dispatch url")
		}
	})
}

func TestLoadSupportsPostgresAndCloudSQLDatabaseURL(t *testing.T) {
	resetEnv := func(t *testing.T) {
		t.Helper()
		t.Chdir(t.TempDir())
		t.Setenv("AOTA_ADMIN_TOKEN", "prod-admin-secret-token")
		t.Setenv("AOTA_DB_DRIVER", "")
		t.Setenv("DATABASE_URL", "")
		t.Setenv("AOTA_DATABASE_URL", "")
		t.Setenv("AOTA_D1_ACCOUNT_ID", "")
		t.Setenv("AOTA_D1_DATABASE_ID", "")
		t.Setenv("AOTA_D1_API_TOKEN", "")
	}

	cases := []struct {
		name      string
		envKey    string
		dsn       string
		wantPass  string
		wantExtra string
	}{
		{
			name:     "postgres URI",
			envKey:   "DATABASE_URL",
			dsn:      "postgres://aota:s3cr3tPass!@db.example.com:5432/aota?sslmode=require",
			wantPass: "s3cr3tPass!",
		},
		{
			name:     "postgresql URI",
			envKey:   "DATABASE_URL",
			dsn:      "postgresql://aota:anotherSecret@10.0.0.5:5432/aota",
			wantPass: "anotherSecret",
		},
		{
			name:      "Cloud SQL Unix socket URI",
			envKey:    "DATABASE_URL",
			dsn:       "postgres://aota:p%40ssword99@/aota?host=/cloudsql/my-proj:us-central1:aota-pg&sslmode=disable",
			wantPass:  "p@ssword99",
			wantExtra: "p%40ssword99",
		},
		{
			name:     "libpq key=value with quoted password",
			envKey:   "DATABASE_URL",
			dsn:      "host=/cloudsql/my-proj:us-central1:aota-pg user=aota password='my secret pass' dbname=aota sslmode=disable",
			wantPass: "my secret pass",
		},
		{
			name:     "AOTA_DATABASE_URL fallback",
			envKey:   "AOTA_DATABASE_URL",
			dsn:      "postgres://aota:fallbackSecret@db.example.com:5432/aota",
			wantPass: "fallbackSecret",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetEnv(t)
			t.Setenv(tc.envKey, tc.dsn)
			cfg, err := Load("")
			if err != nil {
				t.Fatalf("Load failed: %v", err)
			}
			if cfg.Server.Database.Driver != "postgres" {
				t.Fatalf("Driver = %q, want postgres", cfg.Server.Database.Driver)
			}
			if cfg.Server.Database.DSN != tc.dsn {
				t.Fatalf("DSN mismatch")
			}

			// Credentials must never serialize to JSON.
			raw, err := json.Marshal(cfg)
			if err != nil {
				t.Fatalf("json.Marshal: %v", err)
			}
			if strings.Contains(string(raw), tc.dsn) || strings.Contains(string(raw), tc.wantPass) {
				t.Fatalf("JSON serialization leaked database credentials: %s", string(raw))
			}

			secrets := cfg.Server.Database.RedactionSecrets()
			hasSecret := func(needle string) bool {
				for _, s := range secrets {
					if s == needle {
						return true
					}
				}
				return false
			}
			if !hasSecret(tc.dsn) || !hasSecret(tc.wantPass) {
				t.Fatalf("RedactionSecrets() = %v, missing DSN or password %q", secrets, tc.wantPass)
			}
			if tc.wantExtra != "" && !hasSecret(tc.wantExtra) {
				t.Fatalf("RedactionSecrets() = %v, missing encoded password %q", secrets, tc.wantExtra)
			}
		})
	}

	t.Run("DATABASE_URL wins over AOTA_DATABASE_URL", func(t *testing.T) {
		resetEnv(t)
		t.Setenv("DATABASE_URL", "postgres://aota:primaryPass@primary.example.com/aota")
		t.Setenv("AOTA_DATABASE_URL", "postgres://aota:secondaryPass@secondary.example.com/aota")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if !strings.Contains(cfg.Server.Database.DSN, "primary.example.com") {
			t.Fatalf("expected DATABASE_URL precedence, got %q", cfg.Server.Database.DSN)
		}
	})

	t.Run("default sqlite preserved when DATABASE_URL unset", func(t *testing.T) {
		resetEnv(t)
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Server.Database.Driver != "sqlite" || cfg.Server.Database.DSN != "" {
			t.Fatalf("got driver=%q dsn=%q, want sqlite / empty", cfg.Server.Database.Driver, cfg.Server.Database.DSN)
		}
	})

	t.Run("config.json sqlite driver still auto-selects postgres when DATABASE_URL set", func(t *testing.T) {
		resetEnv(t)
		if err := os.WriteFile("config.json", []byte(`{"server":{"database":{"driver":"sqlite"}}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("DATABASE_URL", "postgres://aota:pass1234@db.example.com/aota")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Server.Database.Driver != "postgres" {
			t.Fatalf("Driver = %q, want postgres", cfg.Server.Database.Driver)
		}
	})

	t.Run("explicit AOTA_DB_DRIVER=sqlite overrides DATABASE_URL", func(t *testing.T) {
		resetEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "sqlite")
		t.Setenv("DATABASE_URL", "postgres://aota:pass1234@db.example.com/aota")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Server.Database.Driver != "sqlite" {
			t.Fatalf("Driver = %q, want sqlite", cfg.Server.Database.Driver)
		}
	})

	t.Run("AOTA_DB_DRIVER=postgresql normalizes to postgres", func(t *testing.T) {
		resetEnv(t)
		t.Setenv("AOTA_DB_DRIVER", "postgresql")
		t.Setenv("DATABASE_URL", "postgres://aota:pass1234@db.example.com/aota")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Server.Database.Driver != "postgres" {
			t.Fatalf("Driver = %q, want postgres", cfg.Server.Database.Driver)
		}
	})

	t.Run("non-postgres DATABASE_URL does not auto-select postgres", func(t *testing.T) {
		resetEnv(t)
		t.Setenv("DATABASE_URL", "file:data/aota.db")
		cfg, err := Load("")
		if err != nil {
			t.Fatalf("Load failed: %v", err)
		}
		if cfg.Server.Database.Driver != "sqlite" {
			t.Fatalf("Driver = %q, want sqlite", cfg.Server.Database.Driver)
		}
	})

	t.Run("IsPostgresDSN edge cases", func(t *testing.T) {
		valid := []string{
			"postgres://user:pass@localhost:5432/aota",
			"postgresql://user@db.example.com/aota?sslmode=require",
			"postgres://user:pass@/aota?host=/cloudsql/p:r:i&sslmode=disable",
			"host=/cloudsql/p:r:i dbname=aota user=aota",
			"host=127.0.0.1 port=5432 user=postgres password='a b' dbname=aota",
		}
		for _, dsn := range valid {
			if !IsPostgresDSN(dsn) {
				t.Errorf("IsPostgresDSN(%q) = false, want true", dsn)
			}
		}
		invalid := []string{
			"",
			"data/aota.db",
			"file:data/aota.db?cache=shared",
			"mysql://user:pass@localhost/aota",
			"postgres:///aota",
			"host='unterminated",
			"not_a_dsn",
		}
		for _, dsn := range invalid {
			if IsPostgresDSN(dsn) {
				t.Errorf("IsPostgresDSN(%q) = true, want false", dsn)
			}
		}
	})
}
