package client

import (
	"encoding/json"
	"time"

	"github.com/Ahua9527/AOTA/internal/issuereport"
)

type apiEnvelope struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data,omitempty"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

type HealthData struct {
	Status string `json:"status"`
}
type WhoAmIData struct {
	Scope      string   `json:"scope"`
	Scopes     []string `json:"scopes"`
	TokenID    string   `json:"token_id,omitempty"`
	Name       string   `json:"name,omitempty"`
	ProductIDs []string `json:"product_ids,omitempty"`
}

// AccessToken is a personal token; Token holds the plaintext only on creation.
type AccessToken struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	TokenPrefix string   `json:"token_prefix"`
	Token       string   `json:"token,omitempty"`
	Copyable    bool     `json:"copyable"`
	ProductIDs  []string `json:"product_ids"`
	Products    []struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
		Name string `json:"name"`
	} `json:"products"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// AccessTokenInput omits a field (nil) to keep it; ProductIDs replaces all grants.
type AccessTokenInput struct {
	Name       *string   `json:"name,omitempty"`
	ProductIDs *[]string `json:"product_ids,omitempty"`
}
type UploadConfigData struct {
	StorageType  string `json:"storage_type"`
	UploadDomain string `json:"upload_domain,omitempty"`
	// LANCacheOrigin is the office cache that can publish packages first.
	LANCacheOrigin string `json:"lan_cache_origin,omitempty"`
	// UploadReceipts means uploads take a request key and the server can tell
	// whether one was recorded (UploadReceipt).
	UploadReceipts bool `json:"upload_receipts,omitempty"`
}

type SparkleFeedStatus struct {
	PublicAvailable bool   `json:"public_available"`
	Status          string `json:"status"`
	FeedURL         string `json:"feed_url,omitempty"`
	Reason          string `json:"reason,omitempty"`
}

type ProductSummary struct {
	ID              string             `json:"id"`
	Slug            string             `json:"slug"`
	Name            string             `json:"name"`
	Description     string             `json:"description,omitempty"`
	IconURL         string             `json:"icon_url,omitempty"`
	IconCustom      bool               `json:"icon_custom,omitempty"`
	Published       bool               `json:"published"`
	AccessMode      string             `json:"access_mode,omitempty"`
	PasswordSet     bool               `json:"password_set,omitempty"`
	PageURL         string             `json:"page_url,omitempty"`
	SparkleFeed     *SparkleFeedStatus `json:"sparkle_feed,omitempty"`
	VariantCount    int                `json:"variant_count,omitempty"`
	Platforms       []string           `json:"platforms,omitempty"`
	Downloads       int64              `json:"downloads,omitempty"`
	LatestVersion   string             `json:"latest_version,omitempty"`
	LatestBuild     int64              `json:"latest_build,omitempty"`
	LatestReleaseAt *time.Time         `json:"latest_release_at,omitempty"`
	CreatedAt       time.Time          `json:"created_at"`
	UpdatedAt       time.Time          `json:"updated_at"`
}

type ProductListData struct {
	Items []ProductSummary `json:"items"`
	Total int64            `json:"total"`
}

type ProvisioningProfile struct {
	Name          string `json:"name,omitempty"`
	UUID          string `json:"uuid,omitempty"`
	TeamID        string `json:"team_id,omitempty"`
	TeamName      string `json:"team_name,omitempty"`
	ProfileType   string `json:"profile_type,omitempty"`
	CreationDate  string `json:"creation_date,omitempty"`
	ExpiryDate    string `json:"expiration_date,omitempty"`
	IsExpired     bool   `json:"is_expired,omitempty"`
	DeviceCount   int    `json:"device_count,omitempty"`
	AllDevices    bool   `json:"provisions_all_devices,omitempty"`
	BundleIDMatch string `json:"bundle_id,omitempty"`
}

type Release struct {
	ID                  string               `json:"id"`
	VariantID           string               `json:"variant_id,omitempty"`
	Version             string               `json:"version"`
	Build               int64                `json:"build"`
	CreatedAt           time.Time            `json:"created_at"`
	DownloadCount       int64                `json:"download_count"`
	SizeBytes           int64                `json:"size_bytes,omitempty"`
	Channel             string               `json:"channel,omitempty"`
	MinOS               string               `json:"min_os,omitempty"`
	Changelog           string               `json:"changelog,omitempty"`
	SparkleEdSignature  string               `json:"sparkle_ed_signature,omitempty"`
	FileExt             string               `json:"file_ext,omitempty"`
	FileName            string               `json:"file_name,omitempty"`
	SHA256              string               `json:"sha256,omitempty"`
	LANOnly             bool                 `json:"lan_only,omitempty"`
	ReleaseURL          string               `json:"release_url,omitempty"`
	ProvisioningProfile *ProvisioningProfile `json:"provisioning_profile,omitempty"`
}

// ReleaseUpdateInput is a partial release update: nil fields are unchanged and "" clears a field.
type ReleaseUpdateInput struct {
	Changelog          *string `json:"changelog,omitempty"`
	Channel            *string `json:"channel,omitempty"`
	MinOS              *string `json:"min_os,omitempty"`
	SparkleEdSignature *string `json:"sparkle_ed_signature,omitempty"`
}

type Variant struct {
	ID            string    `json:"id"`
	ProductID     string    `json:"product_id,omitempty"`
	ProductName   string    `json:"product_name,omitempty"`
	Platform      string    `json:"platform"`
	Identifier    string    `json:"identifier,omitempty"`
	LegacyAppID   *string   `json:"legacy_app_id,omitempty"`
	DisplayName   string    `json:"display_name,omitempty"`
	Arch          string    `json:"arch,omitempty"`
	InstallerType string    `json:"installer_type,omitempty"`
	MinOS         string    `json:"min_os,omitempty"`
	Published     bool      `json:"published"`
	SortOrder     int       `json:"sort_order"`
	Releases      []Release `json:"releases,omitempty"`
}

type ProductDetail struct {
	Product     ProductSummary     `json:"product"`
	Variants    []Variant          `json:"variants"`
	SparkleFeed *SparkleFeedStatus `json:"sparkle_feed,omitempty"`
}

type ProductCreateInput struct {
	Name        string  `json:"name,omitempty"`
	Slug        string  `json:"slug,omitempty"`
	Description *string `json:"description,omitempty"`
	Published   *bool   `json:"published,omitempty"`
}

type ProductUpdateInput = ProductCreateInput

type VariantInput struct {
	Platform      string `json:"platform,omitempty"`
	Identifier    string `json:"identifier,omitempty"`
	DisplayName   string `json:"display_name,omitempty"`
	Arch          string `json:"arch,omitempty"`
	InstallerType string `json:"installer_type,omitempty"`
	MinOS         string `json:"min_os,omitempty"`
	Published     *bool  `json:"published,omitempty"`
	SortOrder     *int   `json:"sort_order,omitempty"`
}

type VariantStatsData struct {
	Product  ProductSummary `json:"product"`
	Variant  Variant        `json:"variant"`
	PageURL  string         `json:"page_url,omitempty"`
	Releases []Release      `json:"releases"`
}

type ResignReleaseResult struct {
	ReleaseID  string `json:"release_id"`
	VariantID  string `json:"variant_id"`
	ProductID  string `json:"product_id"`
	Version    string `json:"version"`
	Build      int64  `json:"build"`
	Status     string `json:"status"`
	Via        string `json:"via"`
	SHA256     string `json:"sha256"`
	PageURL    string `json:"page_url,omitempty"`
	ReleaseURL string `json:"release_url,omitempty"`
}

type ProductIconResult struct {
	IconURL    string `json:"icon_url"`
	IconCustom bool   `json:"icon_custom"`
	ReleaseID  string `json:"release_id,omitempty"`
	VariantID  string `json:"variant_id,omitempty"`
	Platform   string `json:"platform,omitempty"`
	Version    string `json:"version,omitempty"`
	Build      int64  `json:"build,omitempty"`
	Width      int    `json:"width,omitempty"`
	Height     int    `json:"height,omitempty"`
	SizeBytes  int64  `json:"size_bytes,omitempty"`
}

type UploadRequest struct {
	VariantID, FilePath, Version, Channel, MinOS, Changelog string
	SparkleEdSignature                                      string
	Build                                                   int64
	Smart, NoLANCache, UpdateIcon                           bool // NoLANCache skips the office cache; UpdateIcon replaces any existing product icon
	OnProgress                                              func(sent, total int64)
	// RequestKey names this upload, so that the server records one release
	// however often and by whichever path it is retried; SourceSHA256 is the
	// package's lowercase hex SHA-256. Send them only to a server whose
	// UploadConfigData has UploadReceipts.
	RequestKey, SourceSHA256 string
}

type UploadResult struct {
	App struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Platform  string `json:"platform"`
		BundleID  string `json:"bundle_id"`
		ProductID string `json:"product_id"`
		VariantID string `json:"variant_id"`
	} `json:"app"`
	Release struct {
		ID        string    `json:"id"`
		Version   string    `json:"version"`
		Build     int64     `json:"build"`
		CreatedAt time.Time `json:"created_at"`
		// LANOnly means the office cache published it and is still uploading it
		// to S3: only office networks can download it until then.
		LANOnly            bool   `json:"lan_only"`
		SparkleEdSignature string `json:"sparkle_ed_signature,omitempty"`
	} `json:"release"`
	URLs struct {
		Page        string `json:"page"`
		ReleasePage string `json:"release_page"`
	} `json:"urls"`
	// Replayed means an earlier attempt with the same request key recorded
	// this release; this one recorded nothing.
	Replayed bool `json:"replayed,omitempty"`
}

type IOSDevice struct {
	ID                string     `json:"id"`
	UDID              string     `json:"udid"`
	DeviceName        string     `json:"device_name"`
	Model             string     `json:"model"`
	ModelName         string     `json:"model_name,omitempty"`
	OSVersion         string     `json:"os_version"`
	CreatedAt         time.Time  `json:"created_at"`
	VerifiedAt        *time.Time `json:"verified_at,omitempty"`
	AppleRegistered   bool       `json:"apple_registered"`
	AppleRegisteredAt *time.Time `json:"apple_registered_at,omitempty"`
	AppleDeviceID     string     `json:"apple_device_id,omitempty"`
	ApplePortalSynced *bool      `json:"apple_portal_synced,omitempty"`
	Note              string     `json:"note,omitempty"`
}
type IOSDeviceListData struct {
	Items []IOSDevice `json:"items"`
	Total int64       `json:"total"`
}
type AppleStatusData struct {
	Configured bool   `json:"configured"`
	Connected  bool   `json:"connected"`
	Message    string `json:"message"`
}
type BatchRegisterDeviceItem struct {
	DeviceID      string `json:"device_id"`
	Success       bool   `json:"success"`
	Message       string `json:"message,omitempty"`
	Error         string `json:"error,omitempty"`
	AppleDeviceID string `json:"apple_device_id,omitempty"`
}
type BatchRegisterResult struct {
	SuccessCount int                       `json:"success_count"`
	FailCount    int                       `json:"fail_count"`
	Results      []BatchRegisterDeviceItem `json:"results"`
}
type EventItem struct {
	Ts         time.Time `json:"ts"`
	Type       string    `json:"type"`
	ProductID  string    `json:"product_id,omitempty"`
	AppID      string    `json:"app_id,omitempty"`
	VariantID  string    `json:"variant_id,omitempty"`
	ReleaseID  string    `json:"release_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	DeviceID   string    `json:"device_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	Status     string    `json:"status,omitempty"`
	ErrorCode  string    `json:"error_code,omitempty"`
	DurationMs int64     `json:"duration_ms,omitempty"`
	IP         string    `json:"ip,omitempty"`
	UA         string    `json:"ua,omitempty"`
	Extra      string    `json:"extra,omitempty"`
}
type EventListData struct {
	Items []EventItem `json:"items"`
	Total int64       `json:"total"`
}

type TelemetryWindow struct {
	From          string `json:"from,omitempty"`
	To            string `json:"to,omitempty"`
	Days          int    `json:"days"`
	TotalEvents   int    `json:"total_events"`
	TotalSessions int    `json:"total_sessions"`
	Truncated     bool   `json:"truncated,omitempty"`
}

type TelemetryFunnelStep struct {
	Key           string  `json:"key"`
	IOSOnly       bool    `json:"ios_only,omitempty"`
	Sessions      int     `json:"sessions"`
	Events        int     `json:"events"`
	RateFromStart float64 `json:"rate_from_start"`
	RateFromPrev  float64 `json:"rate_from_prev"`
}

type TelemetryLatencyStat struct {
	Samples  int   `json:"samples"`
	MedianMs int64 `json:"median_ms"`
	P90Ms    int64 `json:"p90_ms"`
}

type TelemetryLatencies struct {
	ProfileInstall    TelemetryLatencyStat `json:"profile_install"`
	AdminApproval     TelemetryLatencyStat `json:"admin_approval"`
	Resign            TelemetryLatencyStat `json:"resign"`
	InstallToDownload TelemetryLatencyStat `json:"install_to_download"`
	LANProbe          TelemetryLatencyStat `json:"lan_probe"`
}

type TelemetryBucket struct {
	Code     string `json:"code"`
	Type     string `json:"type,omitempty"`
	Count    int    `json:"count"`
	Sessions int    `json:"sessions"`
}

type TelemetryFeedbackItem struct {
	Ts         time.Time `json:"ts"`
	Code       string    `json:"code"`
	Note       string    `json:"note,omitempty"`
	Phase      string    `json:"phase,omitempty"`
	ProductID  string    `json:"product_id,omitempty"`
	VariantID  string    `json:"variant_id,omitempty"`
	ReleaseID  string    `json:"release_id,omitempty"`
	SessionID  string    `json:"session_id,omitempty"`
	DeviceID   string    `json:"device_id,omitempty"`
	DeviceName string    `json:"device_name,omitempty"`
	Model      string    `json:"model,omitempty"`
	ModelName  string    `json:"model_name,omitempty"`
	OSVersion  string    `json:"os_version,omitempty"`
	IP         string    `json:"ip,omitempty"`
	UA         string    `json:"ua,omitempty"`
}

type TelemetryFeedbackSummary struct {
	Total  int                     `json:"total"`
	ByCode []TelemetryBucket       `json:"by_code"`
	Recent []TelemetryFeedbackItem `json:"recent"`
}

type TelemetrySessionSummary struct {
	SessionID       string    `json:"session_id,omitempty"`
	DeviceID        string    `json:"device_id,omitempty"`
	DeviceName      string    `json:"device_name,omitempty"`
	Model           string    `json:"model,omitempty"`
	ModelName       string    `json:"model_name,omitempty"`
	OSVersion       string    `json:"os_version,omitempty"`
	ProductID       string    `json:"product_id,omitempty"`
	ProductName     string    `json:"product_name,omitempty"`
	VariantID       string    `json:"variant_id,omitempty"`
	ReleaseID       string    `json:"release_id,omitempty"`
	Platform        string    `json:"platform,omitempty"`
	LastStage       string    `json:"last_stage"`
	Outcome         string    `json:"outcome"`
	DownloadChannel string    `json:"download_channel,omitempty"`
	IssueCode       string    `json:"issue_code,omitempty"`
	RetryCount      int       `json:"retry_count"`
	EventCount      int       `json:"event_count"`
	StartedAt       time.Time `json:"started_at"`
	LastSeenAt      time.Time `json:"last_seen_at"`
	IP              string    `json:"ip,omitempty"`
}

type TelemetryDeliveryConfig struct {
	StorageType            string   `json:"storage_type"`
	PrivateS3              bool     `json:"private_s3"`
	S3Bucket               string   `json:"s3_bucket,omitempty"`
	S3PublicURLSet         bool     `json:"s3_public_url_set,omitempty"`
	LANCacheEnabled        bool     `json:"lan_cache_enabled"`
	LANCacheOrigin         string   `json:"lan_cache_origin,omitempty"`
	OfficeNetworksCount    int      `json:"office_networks_count,omitempty"`
	DefaultDownloadSources []string `json:"default_download_sources"`
}

type TelemetrySpeedStat struct {
	Samples   int   `json:"samples"`
	MedianBps int64 `json:"median_bps"`
	P90Bps    int64 `json:"p90_bps"`
	AvgBps    int64 `json:"avg_bps"`
}

type TelemetryChannelPerf struct {
	Code     string               `json:"code"`
	Count    int                  `json:"count"`
	Duration TelemetryLatencyStat `json:"duration"`
	Speed    TelemetrySpeedStat   `json:"speed"`
}

type TelemetryUploadRecord struct {
	Ts                 time.Time      `json:"ts"`
	ReleaseID          string         `json:"release_id"`
	ProductID          string         `json:"product_id,omitempty"`
	ProductName        string         `json:"product_name,omitempty"`
	VariantID          string         `json:"variant_id,omitempty"`
	Platform           string         `json:"platform,omitempty"`
	Version            string         `json:"version,omitempty"`
	Build              int64          `json:"build,omitempty"`
	SizeBytes          int64          `json:"size_bytes,omitempty"`
	DurationMs         int64          `json:"duration_ms,omitempty"`
	TransferMs         int64          `json:"transfer_ms,omitempty"`
	SpeedBps           int64          `json:"speed_bps,omitempty"`
	TransferSpeedBps   int64          `json:"transfer_speed_bps,omitempty"`
	UploadChannel      string         `json:"upload_channel"`
	UploadSource       string         `json:"upload_source"`
	UploadMode         string         `json:"upload_mode,omitempty"`
	StorageTarget      string         `json:"storage_target"`
	StorageState       string         `json:"storage_state"`
	S3Synced           bool           `json:"s3_synced,omitempty"`
	S3SyncedAt         *time.Time     `json:"s3_synced_at,omitempty"`
	S3SyncMs           int64          `json:"s3_sync_ms,omitempty"`
	S3SyncSpeedBps     int64          `json:"s3_sync_speed_bps,omitempty"`
	Deleted            bool           `json:"deleted,omitempty"`
	DownloadSources    []string       `json:"download_sources"`
	DownloadsTotal     int            `json:"downloads_total"`
	DownloadsByChannel map[string]int `json:"downloads_by_channel,omitempty"`
	IP                 string         `json:"ip,omitempty"`
}

type TelemetryUploadsSummary struct {
	Total            int                     `json:"total"`
	S3Synced         int                     `json:"s3_synced"`
	LANOnlyPending   int                     `json:"lan_only_pending"`
	Duration         TelemetryLatencyStat    `json:"duration"`
	Speed            TelemetrySpeedStat      `json:"speed"`
	S3SyncLatency    TelemetryLatencyStat    `json:"s3_sync_latency"`
	S3SyncSpeed      TelemetrySpeedStat      `json:"s3_sync_speed"`
	ByChannel        []TelemetryBucket       `json:"by_channel"`
	ByChannelPerf    []TelemetryChannelPerf  `json:"by_channel_perf"`
	BySource         []TelemetryBucket       `json:"by_source"`
	ByStorageTarget  []TelemetryBucket       `json:"by_storage_target"`
	ByCurrentStorage []TelemetryBucket       `json:"by_current_storage"`
	Recent           []TelemetryUploadRecord `json:"recent"`
}

type TelemetryDownloadsSummary struct {
	Total     int               `json:"total"`
	ByChannel []TelemetryBucket `json:"by_channel"`
}

type TelemetryDeliverySummary struct {
	Config    TelemetryDeliveryConfig   `json:"config"`
	Uploads   TelemetryUploadsSummary   `json:"uploads"`
	Downloads TelemetryDownloadsSummary `json:"downloads"`
}

type TelemetrySummaryData struct {
	Window         TelemetryWindow           `json:"window"`
	Funnel         []TelemetryFunnelStep     `json:"funnel"`
	Latencies      TelemetryLatencies        `json:"latencies"`
	Blockers       []TelemetryBucket         `json:"blockers"`
	Failures       []TelemetryBucket         `json:"failures"`
	Friction       []TelemetryBucket         `json:"friction"`
	Feedback       TelemetryFeedbackSummary  `json:"feedback"`
	Delivery       TelemetryDeliverySummary  `json:"delivery"`
	RecentSessions []TelemetrySessionSummary `json:"recent_sessions"`
}

type TelemetryTraceEvent struct {
	ID           uint      `json:"id"`
	Ts           time.Time `json:"ts"`
	Type         string    `json:"type"`
	ProductID    string    `json:"product_id,omitempty"`
	ProductName  string    `json:"product_name,omitempty"`
	AppID        string    `json:"app_id,omitempty"`
	VariantID    string    `json:"variant_id,omitempty"`
	Platform     string    `json:"platform,omitempty"`
	ReleaseID    string    `json:"release_id,omitempty"`
	ReleaseLabel string    `json:"release_label,omitempty"`
	SessionID    string    `json:"session_id,omitempty"`
	DeviceID     string    `json:"device_id,omitempty"`
	DeviceName   string    `json:"device_name,omitempty"`
	Status       string    `json:"status,omitempty"`
	ErrorCode    string    `json:"error_code,omitempty"`
	DurationMs   int64     `json:"duration_ms,omitempty"`
	IP           string    `json:"ip,omitempty"`
	UA           string    `json:"ua,omitempty"`
	Extra        string    `json:"extra,omitempty"`
}

type TelemetryTraceData struct {
	SessionID       string                `json:"session_id,omitempty"`
	LinkedSessions  []string              `json:"linked_sessions"`
	Device          *IOSDevice            `json:"device,omitempty"`
	Total           int                   `json:"total"`
	RetryCount      int                   `json:"retry_count"`
	FeedbackCodes   []string              `json:"feedback_codes,omitempty"`
	TotalDurationMs int64                 `json:"total_duration_ms"`
	Events          []TelemetryTraceEvent `json:"events"`
}

type SystemSettings struct {
	PrimaryDomain      string   `json:"primary_domain"`
	SecondaryDomains   []string `json:"secondary_domains"`
	Organization       string   `json:"organization"`
	UpdatedAt          string   `json:"updated_at,omitempty"`
	StorageType        string   `json:"storage_type"`
	UploadDomain       string   `json:"upload_domain,omitempty"`
	S3Configured       bool     `json:"s3_configured"`
	S3AccessKeySet     bool     `json:"s3_access_key_set"`
	S3Endpoint         string   `json:"s3_endpoint,omitempty"`
	S3Bucket           string   `json:"s3_bucket,omitempty"`
	S3PublicURL        string   `json:"s3_public_url,omitempty"`
	AppleConfigured    bool     `json:"apple_configured"`
	ApplePrivateKeySet bool     `json:"apple_private_key_set"`
	AppleKeyID         string   `json:"apple_key_id,omitempty"`
	AppleIssuerID      string   `json:"apple_issuer_id,omitempty"`
	AppleTeamID        string   `json:"apple_team_id,omitempty"`
}

type SystemSettingsUpdate struct {
	PrimaryDomain    string   `json:"primary_domain"`
	SecondaryDomains []string `json:"secondary_domains"`
	Organization     string   `json:"organization"`
	StorageType      *string  `json:"storage_type,omitempty"`
	UploadDomain     *string  `json:"upload_domain,omitempty"`
	S3Endpoint       *string  `json:"s3_endpoint,omitempty"`
	S3Bucket         *string  `json:"s3_bucket,omitempty"`
	S3AccessKey      *string  `json:"s3_access_key,omitempty"`
	S3SecretKey      *string  `json:"s3_secret_key,omitempty"`
	S3PublicURL      *string  `json:"s3_public_url,omitempty"`
	AppleKeyID       string   `json:"apple_key_id,omitempty"`
	AppleIssuerID    string   `json:"apple_issuer_id,omitempty"`
	ApplePrivateKey  string   `json:"apple_private_key,omitempty"`
	AppleTeamID      string   `json:"apple_team_id,omitempty"`
}

type WebhookConfig struct {
	Configured bool   `json:"configured"`
	Kind       string `json:"kind,omitempty"`
	Host       string `json:"host,omitempty"`
	SecretSet  bool   `json:"secret_set"`
}

type WebhookInput struct {
	Kind   string `json:"kind"`
	URL    string `json:"url,omitempty"`
	Secret string `json:"secret,omitempty"`
}

type WebhookTestResult struct {
	Sent bool `json:"sent"`
}

type DetectedIssueItem struct {
	Issue             issuereport.Record `json:"issue"`
	GitHubRepo        string             `json:"github_repo"`
	GitHubNewIssueURL string             `json:"github_new_issue_url"`
}

type DetectedIssueListData struct {
	Items      []DetectedIssueItem `json:"items"`
	Total      int64               `json:"total"`
	GitHubRepo string              `json:"github_repo"`
}

type DetectedIssueDetail struct {
	Issue issuereport.Record `json:"issue"`
	Draft issuereport.Draft  `json:"draft"`
}
