package config

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const defaultReadCacheTTL = 30 * time.Second

var cloudTasksQueueRe = regexp.MustCompile(`^projects/[^/]+/locations/[^/]+/queues/[^/]+$`)

type DatabaseConfig struct {
	Driver       string `json:"driver"`
	D1ProxyURL   string `json:"d1_proxy_url"`
	D1AccountID  string `json:"d1_account_id"`
	D1DatabaseID string `json:"d1_database_id"`
	// D1ProxySecret authenticates Go -> Cloudflare Worker D1 bridge requests.
	D1ProxySecret []byte `json:"-"`
	// D1APIToken authenticates direct Go -> Cloudflare D1 REST API requests.
	D1APIToken string `json:"-"`
}

type StorageBootstrapConfig struct {
	Type         string `json:"type"`
	S3Endpoint   string `json:"s3_endpoint"`
	S3Bucket     string `json:"s3_bucket"`
	S3PublicURL  string `json:"s3_public_url"`
	UploadDomain string `json:"upload_domain"`
	S3AccessKey  string `json:"-"`
	S3SecretKey  string `json:"-"`
}

type CloudTasksConfig struct {
	Queue          string `json:"queue"`
	TargetOrigin   string `json:"target_origin"`
	ServiceAccount string `json:"service_account"`
}

type Config struct {
	Server struct {
		Port                string                 `json:"port"`
		BaseURL             string                 `json:"base_url"`
		PrimaryDomain       string                 `json:"primary_domain"`
		SecondaryDomains    []string               `json:"secondary_domains"`
		Organization        string                 `json:"organization"`
		BundleIDPrefix      string                 `json:"bundle_id_prefix"`
		DataDir             string                 `json:"data_dir"`
		DBPath              string                 `json:"db_path"`
		DevProxyFront       string                 `json:"dev_proxy_front"`
		DevProxyAdmin       string                 `json:"dev_proxy_admin"`
		MCPEnabled          bool                   `json:"mcp_enabled"`
		SigningDir          string                 `json:"signing_dir"`
		PrivateS3           bool                   `json:"private_s3"`
		Serverless          bool                   `json:"serverless"`
		AutoMigrate         *bool                  `json:"auto_migrate"`
		ReadCacheTTLSeconds *int                   `json:"read_cache_ttl_seconds"`
		Database            DatabaseConfig         `json:"database"`
		Storage             StorageBootstrapConfig `json:"storage"`
		TaskDispatchURL     string                 `json:"task_dispatch_url"`
		CloudTasks          CloudTasksConfig       `json:"cloud_tasks"`
		LANCache            LANCache               `json:"lan_cache"`
		// SecretKey encrypts signing material in the database. It is read
		// only from AOTA_SECRET_KEY so it never lands in config files or /data.
		SecretKey []byte `json:"-"`
		// ServerlessSecret authenticates /internal/serverless/* invocations.
		ServerlessSecret []byte `json:"-"`
		// EdgeSecret, when set, requires requests proxied from the edge Worker
		// to carry a matching X-AOTA-Edge-Secret header (excluding /healthz and
		// /internal/serverless/*).
		EdgeSecret string `json:"-"`
		// GitHubIssueRepo is the target GitHub repository ("owner/repo") for
		// auto-detected issue reports (default: "Ahua9527/AOTA").
		GitHubIssueRepo string `json:"-"`
		// GitHubToken is an optional GitHub PAT read only from AOTA_GITHUB_TOKEN
		// so MCP aota_report_issue can create issues directly after user approval.
		GitHubToken string `json:"-"`
	} `json:"server"`
	Auth struct {
		AdminTokens []string `json:"admin_tokens"`
	} `json:"auth"`
}

type LANCache struct {
	Origin         string   `json:"origin"`
	OfficeNetworks []string `json:"office_networks"`
	TrustedProxies []string `json:"trusted_proxies"`
	Key            []byte   `json:"-"`
}

func Default() *Config {
	c := &Config{}
	c.Server.Port = "8000"
	c.Server.PrimaryDomain = "http://localhost:8000"
	c.Server.SecondaryDomains = []string{}
	c.Server.Organization = "AOTA Distribution"
	c.Server.BundleIDPrefix = "com.aota.profile"
	c.Server.DataDir = "data"
	c.Server.Database.Driver = "sqlite"
	c.Server.LANCache.OfficeNetworks = []string{}
	c.Server.LANCache.TrustedProxies = []string{}
	return c
}

func Load(path string) (*Config, error) {
	required := path != ""
	if !required {
		path = "config.json"
	}
	c := Default()
	portFromFile := false
	if b, err := os.ReadFile(path); err == nil {
		var raw struct {
			Server struct {
				Port string `json:"port"`
			} `json:"server"`
		}
		_ = json.Unmarshal(b, &raw)
		portFromFile = strings.TrimSpace(raw.Server.Port) != ""
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("parse %s: %w", path, err)
		}
		if c == nil {
			return nil, fmt.Errorf("parse %s: expected a configuration object", path)
		}
	} else if required || !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read server configuration: %w", err)
	}
	if c.Server.PrimaryDomain == "" && c.Server.BaseURL != "" {
		c.Server.PrimaryDomain = c.Server.BaseURL
	}
	if err := applyEnv(c, portFromFile); err != nil {
		return nil, err
	}
	if err := c.validateDatabase(); err != nil {
		return nil, err
	}
	if err := c.validateStorageBootstrap(); err != nil {
		return nil, err
	}
	if err := c.validateServerless(); err != nil {
		return nil, err
	}
	if err := c.validateLANCache(); err != nil {
		return nil, err
	}
	if c.Server.MCPEnabled {
		u, err := url.Parse(c.GetPrimaryDomain())
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
			u.User != nil || (u.Path != "" && u.EscapedPath() != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
			return nil, errors.New("MCP requires server.primary_domain to be an HTTP or HTTPS origin, such as https://ota.example.com")
		}
	}
	if len(c.Auth.AdminTokens) == 0 {
		return nil, errors.New("configure AOTA_ADMIN_TOKEN or auth.admin_tokens before starting the server")
	}
	for _, token := range c.Auth.AdminTokens {
		switch strings.TrimSpace(token) {
		case "", "dev-admin-token", "dev-upload-token", "change-me":
			return nil, errors.New("server credentials contain an empty or example token; provide your own token")
		}
	}
	return c, nil
}

func applyEnv(c *Config, portFromFile bool) error {
	if !portFromFile && strings.TrimSpace(os.Getenv("AOTA_PORT")) == "" {
		if v := strings.TrimSpace(os.Getenv("PORT")); v != "" {
			c.Server.Port = v
		}
	}
	for _, pair := range []struct {
		key string
		dst *string
	}{
		{"AOTA_PORT", &c.Server.Port},
		{"AOTA_DB_PATH", &c.Server.DBPath},
		{"AOTA_SIGNING_DIR", &c.Server.SigningDir},
		{"AOTA_PRIMARY_DOMAIN", &c.Server.PrimaryDomain},
		{"AOTA_ORGANIZATION", &c.Server.Organization},
		{"AOTA_BUNDLE_ID_PREFIX", &c.Server.BundleIDPrefix},
		{"AOTA_DB_DRIVER", &c.Server.Database.Driver},
		{"AOTA_D1_PROXY_URL", &c.Server.Database.D1ProxyURL},
		{"AOTA_D1_ACCOUNT_ID", &c.Server.Database.D1AccountID},
		{"AOTA_D1_DATABASE_ID", &c.Server.Database.D1DatabaseID},
		{"AOTA_D1_API_TOKEN", &c.Server.Database.D1APIToken},
		{"AOTA_STORAGE_TYPE", &c.Server.Storage.Type},
		{"AOTA_S3_ENDPOINT", &c.Server.Storage.S3Endpoint},
		{"AOTA_S3_BUCKET", &c.Server.Storage.S3Bucket},
		{"AOTA_S3_ACCESS_KEY", &c.Server.Storage.S3AccessKey},
		{"AOTA_S3_SECRET_KEY", &c.Server.Storage.S3SecretKey},
		{"AOTA_S3_PUBLIC_URL", &c.Server.Storage.S3PublicURL},
		{"AOTA_UPLOAD_DOMAIN", &c.Server.Storage.UploadDomain},
		{"AOTA_TASK_DISPATCH_URL", &c.Server.TaskDispatchURL},
		{"AOTA_GCP_CLOUD_TASKS_QUEUE", &c.Server.CloudTasks.Queue},
		{"AOTA_GCP_CLOUD_TASKS_TARGET_ORIGIN", &c.Server.CloudTasks.TargetOrigin},
		{"AOTA_GCP_CLOUD_TASKS_SERVICE_ACCOUNT", &c.Server.CloudTasks.ServiceAccount},
		{"AOTA_EDGE_SECRET", &c.Server.EdgeSecret},
		{"AOTA_LAN_CACHE_ORIGIN", &c.Server.LANCache.Origin},
		{"AOTA_GITHUB_ISSUE_REPO", &c.Server.GitHubIssueRepo},
		{"AOTA_GITHUB_TOKEN", &c.Server.GitHubToken},
	} {
		if v := strings.TrimSpace(os.Getenv(pair.key)); v != "" {
			*pair.dst = v
		}
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_D1_PROXY_SECRET")); v != "" {
		c.Server.Database.D1ProxySecret = []byte(v)
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_SERVERLESS_SECRET")); v != "" {
		c.Server.ServerlessSecret = []byte(v)
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_SECONDARY_DOMAINS")); v != "" {
		c.Server.SecondaryDomains = parseCSVEnv(v)
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_OFFICE_NETWORKS")); v != "" {
		c.Server.LANCache.OfficeNetworks = parseCSVEnv(v)
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_TRUSTED_PROXIES")); v != "" {
		c.Server.LANCache.TrustedProxies = parseCSVEnv(v)
	}
	if v := os.Getenv("AOTA_DATA_DIR"); v != "" {
		c.Server.DataDir = v
		if os.Getenv("AOTA_DB_PATH") == "" {
			c.Server.DBPath = ""
		}
	}
	if v := os.Getenv("AOTA_ADMIN_TOKEN"); v != "" {
		c.Auth.AdminTokens = []string{v}
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_MCP_ENABLED")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("AOTA_MCP_ENABLED must be true or false")
		}
		c.Server.MCPEnabled = enabled
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_PRIVATE_S3")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("AOTA_PRIVATE_S3 must be true or false")
		}
		c.Server.PrivateS3 = enabled
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_SERVERLESS")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("AOTA_SERVERLESS must be true or false")
		}
		c.Server.Serverless = enabled
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_AUTO_MIGRATE")); v != "" {
		enabled, err := strconv.ParseBool(v)
		if err != nil {
			return errors.New("AOTA_AUTO_MIGRATE must be true or false")
		}
		c.Server.AutoMigrate = &enabled
	}
	if v := strings.TrimSpace(os.Getenv("AOTA_READ_CACHE_TTL_SECONDS")); v != "" {
		secs, err := strconv.Atoi(v)
		if err != nil || secs < 0 {
			return errors.New("AOTA_READ_CACHE_TTL_SECONDS must be a non-negative integer")
		}
		c.Server.ReadCacheTTLSeconds = &secs
	}
	if v := os.Getenv("AOTA_SECRET_KEY"); v != "" {
		key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v))
		if err != nil || len(key) != 32 {
			return errors.New("AOTA_SECRET_KEY must be 32 random bytes in base64 (openssl rand -base64 32)")
		}
		c.Server.SecretKey = key
	}
	return nil
}

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
}

func (c *Config) validateDatabase() error {
	driver := strings.ToLower(strings.TrimSpace(c.Server.Database.Driver))
	if driver == "" {
		driver = "sqlite"
	}
	c.Server.Database.Driver = driver
	switch driver {
	case "sqlite":
		return nil
	case "d1":
		db := &c.Server.Database
		db.D1ProxyURL = strings.TrimRight(strings.TrimSpace(db.D1ProxyURL), "/")
		if db.D1ProxyURL != "" {
			if !isValidHTTPURL(db.D1ProxyURL) {
				return errors.New("database.d1_proxy_url must be a valid HTTP or HTTPS URL")
			}
			if len(db.D1ProxySecret) == 0 {
				return errors.New("AOTA_D1_PROXY_SECRET is required when database.d1_proxy_url is set")
			}
			return nil
		}
		if db.D1AccountID == "" || db.D1DatabaseID == "" || db.D1APIToken == "" {
			return errors.New("database.driver=d1 requires either d1_proxy_url + AOTA_D1_PROXY_SECRET, or all of d1_account_id, d1_database_id, and AOTA_D1_API_TOKEN")
		}
		return nil
	default:
		return fmt.Errorf("unsupported database.driver %q (expected sqlite or d1)", driver)
	}
}

func (c *Config) validateStorageBootstrap() error {
	st := strings.ToLower(strings.TrimSpace(c.Server.Storage.Type))
	c.Server.Storage.Type = st
	if st != "" && st != "local" && st != "s3" {
		return fmt.Errorf("unsupported storage.type %q (expected local or s3)", st)
	}
	c.Server.Storage.S3PublicURL = strings.TrimRight(strings.TrimSpace(c.Server.Storage.S3PublicURL), "/")
	c.Server.Storage.UploadDomain = strings.TrimRight(strings.TrimSpace(c.Server.Storage.UploadDomain), "/")
	return nil
}

func (c *Config) validateServerless() error {
	if c.Server.ReadCacheTTLSeconds != nil && *c.Server.ReadCacheTTLSeconds < 0 {
		return errors.New("server.read_cache_ttl_seconds must be non-negative")
	}
	if len(c.Server.ServerlessSecret) > 0 {
		s := strings.TrimSpace(string(c.Server.ServerlessSecret))
		switch s {
		case "change-me", "dev-secret":
			return errors.New("AOTA_SERVERLESS_SECRET must not use a placeholder value")
		}
		if len(s) < 16 {
			return errors.New("AOTA_SERVERLESS_SECRET must be at least 16 bytes")
		}
	}
	if raw := strings.TrimSpace(c.Server.TaskDispatchURL); raw != "" {
		if !isValidHTTPURL(raw) {
			return errors.New("server.task_dispatch_url must be a valid HTTP or HTTPS URL")
		}
		c.Server.TaskDispatchURL = raw
	}
	ct := &c.Server.CloudTasks
	if strings.TrimSpace(ct.Queue) != "" {
		ct.Queue = strings.TrimSpace(ct.Queue)
		ct.TargetOrigin = strings.TrimRight(strings.TrimSpace(ct.TargetOrigin), "/")
		if !cloudTasksQueueRe.MatchString(ct.Queue) {
			return errors.New("cloud_tasks.queue must match projects/<project>/locations/<location>/queues/<queue>")
		}
		if !IsHTTPSOrigin(ct.TargetOrigin) {
			return errors.New("cloud_tasks.target_origin must be an HTTPS origin")
		}
		if len(c.Server.ServerlessSecret) == 0 {
			return errors.New("AOTA_SERVERLESS_SECRET is required when cloud_tasks.queue is configured")
		}
	}
	return nil
}

func (c *Config) ShouldAutoMigrate() bool {
	if c.Server.AutoMigrate == nil {
		return true
	}
	return *c.Server.AutoMigrate
}

func (c *Config) ReadCacheTTL() time.Duration {
	if c.Server.ReadCacheTTLSeconds != nil {
		return time.Duration(*c.Server.ReadCacheTTLSeconds) * time.Second
	}
	if c.Server.Serverless {
		return 0
	}
	return defaultReadCacheTTL
}

func parseCSVEnv(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		if item := strings.TrimSpace(part); item != "" {
			out = append(out, item)
		}
	}
	return out
}

func (c *Config) validateLANCache() error {
	cache := &c.Server.LANCache
	if cache.Origin == "" {
		return nil
	}
	cache.Origin = strings.TrimRight(cache.Origin, "/")
	if !c.Server.PrivateS3 || !IsHTTPSOrigin(cache.Origin) || len(cache.OfficeNetworks) == 0 {
		return errors.New("lan_cache requires private_s3, an HTTPS origin and office_networks")
	}
	for _, network := range cache.OfficeNetworks {
		if _, err := netip.ParsePrefix(network); err != nil {
			return fmt.Errorf("invalid office network %q: use CIDR notation", network)
		}
	}
	var err error
	cache.Key, err = LANCacheKey()
	return err
}

func IsHTTPSOrigin(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		u.EscapedPath() == "" && u.RawQuery == "" && !u.ForceQuery && !strings.Contains(raw, "#")
}

func LANCacheKey() ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(os.Getenv("AOTA_LAN_CACHE_KEY"))
	if err != nil || len(key) != 32 {
		return nil, errors.New("AOTA_LAN_CACHE_KEY must be 32 random bytes in base64 (openssl rand -base64 32)")
	}
	return key, nil
}

func (c *Config) GetPrimaryDomain() string {
	if c.Server.PrimaryDomain != "" {
		return c.Server.PrimaryDomain
	}
	if c.Server.BaseURL != "" {
		return c.Server.BaseURL
	}
	return "http://localhost:8000"
}

func (c *Config) GetSecondaryDomains() []string { return c.Server.SecondaryDomains }

func (c *Config) GetOrganization() string {
	if c.Server.Organization != "" {
		return c.Server.Organization
	}
	return "AOTA Distribution"
}

func (c *Config) GetBundleIDPrefix() string {
	if c.Server.BundleIDPrefix != "" {
		return c.Server.BundleIDPrefix
	}
	return "com.aota.profile"
}

func (c *Config) GetGitHubIssueRepo() string {
	if r := strings.Trim(strings.TrimSpace(c.Server.GitHubIssueRepo), "/"); r != "" {
		return r
	}
	return "Ahua9527/AOTA"
}
