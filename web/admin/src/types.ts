export type Platform = 'ios' | 'android' | 'macos' | 'windows' | 'linux'

export interface ProvisioningProfile {
  uuid: string
  name: string
  team_id: string
  team_name: string
  bundle_id: string
  platform: string
  profile_type: string
  provisions_all_devices: boolean
  creation_date: string
  expiration_date: string
  provisioned_devices?: string[]
  device_count?: number
}

export interface AdminRelease {
  id: string
  version: string
  build?: number
  created_at: string
  download_count?: number
  size_bytes?: number
  channel?: string
  min_os?: string
  changelog?: string
  file_ext?: string
  file_name?: string
  sha256?: string
  lan_only?: boolean
  provisioning_profile?: ProvisioningProfile
  variant_id?: string
}

/** Partial release update: omitted fields are unchanged, '' clears a field. */
export interface ReleaseUpdateInput {
  changelog?: string
  channel?: string
  min_os?: string
}

export interface ManualResignResult {
  release_id: string
  variant_id: string
  product_id: string
  version: string
  build: number
  status: string
  via: 'lan_cache' | 'server' | string
  sha256: string
}

export interface AdminVariant {
  id: string
  product_id?: string
  platform: Platform
  identifier: string
  display_name?: string
  arch?: string
  installer_type?: string
  min_os?: string
  published: boolean
  sort_order?: number
  releases: AdminRelease[]
}

export type AccessMode = 'public' | 'password' | 'link'

export type SparkleFeedState = 'available' | 'access_restricted' | 'unpublished' | 'no_macos_variant'

export interface SparkleFeedStatus {
  public_available: boolean
  status: SparkleFeedState
  feed_url?: string
  reason?: string
}

export interface AdminProduct {
  id: string
  slug: string
  name: string
  description?: string
  icon_url?: string
  icon_custom?: boolean
  published: boolean
  retain_releases?: number
  created_at?: string
  updated_at?: string
  access_mode?: AccessMode
  password_set?: boolean
}

export interface ShareLink {
  id: string
  label: string
  expires_at: string
  created_at: string
  expired: boolean
  url: string
}

export interface ProductSummary extends AdminProduct {
  variant_count: number
  platforms: Platform[]
  downloads: number
  ios_device_family?: string
  latest_version?: string
  latest_build?: number
  latest_release_at?: string
  sparkle_feed?: SparkleFeedStatus
}

export interface ProductDetail {
  product: AdminProduct
  variants: AdminVariant[]
  usage?: { size_bytes: number; release_count: number }
  sparkle_feed?: SparkleFeedStatus
}

export interface ProductIconResult {
  icon_url: string
  icon_custom: boolean
  release_id?: string
  variant_id?: string
  platform?: string
  version?: string
  build?: number
  width?: number
  height?: number
  size_bytes?: number
}

export interface IOSDevice {
  id: string
  udid: string
  device_name: string
  model: string
  model_name: string
  os_version: string
  created_at: string
  verified_at?: string
  apple_registered: boolean
  apple_registered_at?: string
  apple_device_id?: string
}

export interface IOSVariantOption {
  id: string
  identifier: string
  display_name: string
  product_id: string
  product_name: string
}

export interface VariantOption extends IOSVariantOption {
  platform: Platform
  arch?: string
  installer_type?: string
}

export interface EventItem {
  ts: string
  type: string
  product_id?: string
  app_id: string
  variant_id: string
  release_id: string
  session_id?: string
  device_id?: string
  device_name?: string
  status?: string
  error_code?: string
  duration_ms?: number
  ip: string
  ua: string
  extra: string
}

export interface TelemetryFunnelStep {
  key: string
  ios_only?: boolean
  sessions: number
  events: number
  rate_from_start: number
  rate_from_prev: number
}

export interface TelemetryLatencyStat {
  samples: number
  median_ms: number
  p90_ms: number
}

export interface TelemetryBucket {
  code: string
  type?: string
  count: number
  sessions: number
}

export interface TelemetryFeedbackItem {
  ts: string
  code: string
  note?: string
  phase?: string
  product_id?: string
  variant_id?: string
  release_id?: string
  session_id?: string
  device_id?: string
  device_name?: string
  model?: string
  model_name?: string
  os_version?: string
  ip?: string
  ua?: string
}

export interface TelemetrySessionSummary {
  session_id?: string
  device_id?: string
  device_name?: string
  model?: string
  model_name?: string
  os_version?: string
  product_id?: string
  product_name?: string
  variant_id?: string
  release_id?: string
  platform?: string
  last_stage: string
  outcome: 'completed' | 'waiting' | 'blocked' | 'issue' | 'dropped' | string
  download_channel?: string
  issue_code?: string
  retry_count: number
  event_count: number
  started_at: string
  last_seen_at: string
  ip?: string
}

export interface TelemetryDeliveryConfig {
  storage_type: string
  private_s3: boolean
  s3_bucket?: string
  s3_public_url_set?: boolean
  lan_cache_enabled: boolean
  lan_cache_origin?: string
  office_networks_count?: number
  default_download_sources: string[]
}

export interface TelemetrySpeedStat {
  samples: number
  median_bps: number
  p90_bps: number
  avg_bps: number
}

export interface TelemetryChannelPerf {
  code: string
  count: number
  duration: TelemetryLatencyStat
  speed: TelemetrySpeedStat
}

export interface TelemetryUploadRecord {
  ts: string
  release_id: string
  product_id?: string
  product_name?: string
  variant_id?: string
  platform?: string
  version?: string
  build?: number
  size_bytes?: number
  duration_ms?: number
  transfer_ms?: number
  speed_bps?: number
  transfer_speed_bps?: number
  upload_channel: string
  upload_source: string
  upload_mode?: string
  storage_target: string
  storage_state: string
  s3_synced?: boolean
  s3_synced_at?: string
  s3_sync_ms?: number
  s3_sync_speed_bps?: number
  deleted?: boolean
  download_sources: string[]
  downloads_total: number
  downloads_by_channel?: Record<string, number>
  ip?: string
}

export interface TelemetryDeliverySummary {
  config: TelemetryDeliveryConfig
  uploads: {
    total: number
    s3_synced: number
    lan_only_pending: number
    duration?: TelemetryLatencyStat
    speed?: TelemetrySpeedStat
    s3_sync_latency: TelemetryLatencyStat
    s3_sync_speed?: TelemetrySpeedStat
    by_channel: TelemetryBucket[]
    by_channel_perf?: TelemetryChannelPerf[]
    by_source: TelemetryBucket[]
    by_storage_target: TelemetryBucket[]
    by_current_storage: TelemetryBucket[]
    recent: TelemetryUploadRecord[]
  }
  downloads: {
    total: number
    by_channel: TelemetryBucket[]
  }
}

export interface TelemetrySummary {
  window: {
    from?: string
    to?: string
    days: number
    total_events: number
    total_sessions: number
    truncated?: boolean
    filtered_bot_events?: number
    include_bots?: boolean
  }
  funnel: TelemetryFunnelStep[]
  latencies: {
    profile_install: TelemetryLatencyStat
    admin_approval: TelemetryLatencyStat
    resign: TelemetryLatencyStat
    install_to_download: TelemetryLatencyStat
    lan_probe: TelemetryLatencyStat
  }
  blockers: TelemetryBucket[]
  failures: TelemetryBucket[]
  friction: TelemetryBucket[]
  feedback: {
    total: number
    by_code: TelemetryBucket[]
    recent: TelemetryFeedbackItem[]
  }
  delivery?: TelemetryDeliverySummary
  recent_sessions: TelemetrySessionSummary[]
}

export interface TelemetryTraceEvent {
  id: number
  ts: string
  type: string
  product_id?: string
  product_name?: string
  app_id?: string
  variant_id?: string
  platform?: string
  release_id?: string
  release_label?: string
  session_id?: string
  device_id?: string
  device_name?: string
  status?: string
  error_code?: string
  duration_ms?: number
  ip?: string
  ua?: string
  extra?: string
}

export interface TelemetryTrace {
  session_id?: string
  linked_sessions: string[]
  device?: IOSDevice | null
  total: number
  retry_count: number
  feedback_codes?: string[]
  total_duration_ms: number
  events: TelemetryTraceEvent[]
}

export interface SystemSettings {
  primary_domain: string
  secondary_domains: string[]
  organization: string
  updated_at: string
  storage_type: string
  upload_domain?: string
  s3_configured: boolean
  s3_access_key_set: boolean
  s3_endpoint?: string
  s3_bucket?: string
  s3_public_url?: string
  apple_configured: boolean
  apple_private_key_set: boolean
  apple_key_id?: string
  apple_issuer_id?: string
  apple_team_id?: string
  backup_enabled: boolean
  backup_interval_hours: number
  backup_keep: number
  last_backup_at?: string
  last_backup_key?: string
  last_backup_error?: string
}

export interface BackupResult {
  key: string
  size_bytes: number
  created_at: string
  deleted: number
}

export interface BatchRegisterResult {
  device_id: string
  success: boolean
  message?: string
  error?: string
  apple_device_id?: string
}

export type WebhookKind = 'dingtalk' | 'json'

/** A stored signing file or password; contents are never returned. Scope is 'team' or a variant ID. */
export interface SigningSecret {
  scope: string
  name: string
  updated_at: string
}

export interface SigningPolicy {
  variant_id: string
  identifier: string
  key_alias: string
  updated_at: string
}

export interface VariantSigning {
  enabled: boolean
  default?: boolean
  policy: SigningPolicy | null
}

export interface ProductWebhook {
  configured: boolean
  kind?: WebhookKind
  host?: string
  secret_set: boolean
}

export interface WhoAmI {
  scope: 'admin' | 'member'
  scopes: string[]
  token_id?: string
  name?: string
  product_ids?: string[]
}

export interface AccessToken {
  id: string
  name: string
  token_prefix: string
  product_ids: string[]
  products: Array<{ id: string; slug: string; name: string }>
  copyable: boolean
  created_at: string
  updated_at: string
  token?: string
}
