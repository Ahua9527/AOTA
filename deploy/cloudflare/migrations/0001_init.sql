-- Generated from internal/store/models.go via AutoMigrate.
-- Compatible with Cloudflare D1 (SQLite).

CREATE TABLE IF NOT EXISTS `access_token_products` (`token_id` text,`product_id` text,PRIMARY KEY (`token_id`,`product_id`));

CREATE TABLE IF NOT EXISTS `access_tokens` (`id` text,`name` text,`token_hash` text,`token_prefix` text,`token_ciphertext` blob,`created_at` datetime,`updated_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `admin_webhooks` (`id` text,`kind` text,`url` text,`secret` text,`updated_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `apps` (`id` text,`platform` text,`bundle_id` text,`application_id` text,`name` text,`icon_path` text,`published` numeric DEFAULT true,`created_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `auth_tokens` (`token` text,`label` text,`scopes` text,`rate_limit` integer DEFAULT 0,`created_at` datetime,`revoked_at` datetime,PRIMARY KEY (`token`));

CREATE TABLE IF NOT EXISTS `detected_issues` (`id` text,`fingerprint` text,`source` text,`operation` text,`category` text,`severity` text,`error_code` text,`error_message` text,`summary` text,`suggested_title` text,`labels` text,`product_id` text,`variant_id` text,`release_id` text,`owner_token_id` text,`context_json` text,`occurrences` integer DEFAULT 1,`status` text DEFAULT "open",`reported_url` text,`first_seen_at` datetime,`last_seen_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `device_app_bindings` (`id` text,`device_id` text,`ud_id` text,`app_id` text,`variant_id` text,`created_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `device_sessions` (`token_hash` text,`device_id` text,`created_at` datetime,`expires_at` datetime,PRIMARY KEY (`token_hash`));

CREATE TABLE IF NOT EXISTS `events` (`id` integer PRIMARY KEY AUTOINCREMENT,`ts` datetime,`type` text,`product_id` text,`app_id` text,`variant_id` text,`release_id` text,`session_id` text,`device_id` text,`status` text,`error_code` text,`duration_ms` integer DEFAULT 0,`ip` text,`ua` text,`extra` text);

CREATE TABLE IF NOT EXISTS `ios_devices` (`id` text,`ud_id` text,`device_name` text,`model` text,`os_version` text,`created_at` datetime,`verified_at` datetime,`last_ip` text,`apple_registered` numeric DEFAULT false,`apple_registered_at` datetime,`apple_device_id` text,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `object_cleanup_tasks` (`object_key` text,`s3_endpoint` text,`s3_bucket` text,`created_at` datetime,PRIMARY KEY (`object_key`,`s3_endpoint`,`s3_bucket`));

CREATE TABLE IF NOT EXISTS `product_webhooks` (`product_id` text,`kind` text,`url` text,`secret` text,`notified_at` datetime,`updated_at` datetime,PRIMARY KEY (`product_id`));

CREATE TABLE IF NOT EXISTS `products` (`id` text,`slug` text,`name` text,`description` text,`icon_path` text,`icon_variant_id` text,`icon_custom` numeric DEFAULT false,`published` numeric DEFAULT true,`legacy_app_id` text,`created_at` datetime,`updated_at` datetime,`retain_releases` integer DEFAULT 0,`access_mode` text,`password_hash` text,`access_version` integer,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `provisioning_profiles` (`id` text,`release_id` text,`uuid` text,`name` text,`team_id` text,`team_name` text,`app_id_name` text,`app_id_prefix` text,`bundle_id` text,`platform` text,`profile_type` text,`provisions_all_devices` numeric,`creation_date` datetime,`expiration_date` datetime,`certificates` text,`provisioned_devices` text,`entitlements` text,`created_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `releases` (`id` text,`app_id` text,`variant_id` text,`version` text,`build` integer,`changelog` text,`min_os` text,`size_bytes` integer,`sha256` text,`storage_path` text,`file_name` text,`file_ext` text,`mime_type` text,`notarized` numeric,`sparkle_ed_signature` text,`download_count` integer,`channel` text,`device_family` text,`lan_only` numeric DEFAULT false,`created_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `resign_jobs` (`id` text,`release_id` text,`variant_id` text,`status` text,`device_ids_json` text,`via` text,`attempts` integer DEFAULT 0,`last_error` text,`lease_until` datetime,`created_at` datetime,`updated_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `server_keys` (`name` text,`value` blob,PRIMARY KEY (`name`));

CREATE TABLE IF NOT EXISTS `share_links` (`id` text,`product_id` text,`token` text,`label` text,`expires_at` datetime,`created_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `signing_policies` (`variant_id` text,`identifier` text,`key_alias` text,`disabled` numeric DEFAULT false,`updated_at` datetime,PRIMARY KEY (`variant_id`));

CREATE TABLE IF NOT EXISTS `signing_secrets` (`scope` text,`name` text,`ciphertext` blob,`updated_at` datetime,PRIMARY KEY (`scope`,`name`));

CREATE TABLE IF NOT EXISTS `system_settings` (`id` text,`primary_domain` text,`secondary_domains` text,`organization` text,`updated_at` datetime,`storage_type` text DEFAULT "local",`upload_domain` text,`s3_endpoint` text,`s3_bucket` text,`s3_access_key` text,`s3_secret_key` text,`s3_public_url` text,`apple_key_id` text,`apple_issuer_id` text,`apple_private_key` text,`apple_team_id` text,`backup_enabled` numeric DEFAULT false,`backup_interval_hours` integer DEFAULT 24,`backup_keep` integer DEFAULT 7,`last_backup_at` datetime,`last_backup_key` text,`last_backup_error` text,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `ud_id_nonces` (`nonce` text,`app_id` text,`variant_id` text,`release_id` text,`device_name` text,`device_id` text,`session_id` text,`browser_token_hash` text,`claim_token_hash` text,`claim_expires_at` datetime,`claim_used` numeric DEFAULT false,`created_at` datetime,`expires_at` datetime,`used` numeric DEFAULT false,PRIMARY KEY (`nonce`));

CREATE TABLE IF NOT EXISTS `upload_receipts` (`variant_id` text,`request_key` text,`source_sha256` text,`fingerprint` text,`release_id` text,`created_at` datetime,PRIMARY KEY (`variant_id`,`request_key`));

CREATE TABLE IF NOT EXISTS `upload_sessions` (`id` text,`product_id` text,`variant_id` text,`release_id` text,`file_name` text,`size_bytes` integer,`part_size` integer,`object_key` text,`multipart_id` text,`s3_endpoint` text,`s3_bucket` text,`smart` numeric,`update_icon` numeric,`version` text,`build` integer,`channel` text,`min_os` text,`changelog` text,`sparkle_ed_signature` text,`client_ip` text,`user_agent` text,`identifier` text,`request_key` text,`source_sha256` text,`transfer_ms` integer,`status` text,`lease_until` datetime,`error_status` integer,`error_code` text,`error_message` text,`created_at` datetime,`updated_at` datetime,PRIMARY KEY (`id`));

CREATE TABLE IF NOT EXISTS `variants` (`id` text,`product_id` text,`platform` text,`identifier` text,`display_name` text,`arch` text,`installer_type` text,`min_os` text,`published` numeric DEFAULT true,`sort_order` integer DEFAULT 0,`legacy_app_id` text,`created_at` datetime,`updated_at` datetime,PRIMARY KEY (`id`));

CREATE INDEX IF NOT EXISTS `idx_access_token_products_product_id` ON `access_token_products`(`product_id`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_access_tokens_token_hash` ON `access_tokens`(`token_hash`);

CREATE INDEX IF NOT EXISTS `idx_apps_application_id` ON `apps`(`application_id`);

CREATE INDEX IF NOT EXISTS `idx_apps_bundle_id` ON `apps`(`bundle_id`);

CREATE INDEX IF NOT EXISTS `idx_apps_platform` ON `apps`(`platform`);

CREATE INDEX IF NOT EXISTS `idx_apps_published` ON `apps`(`published`);

CREATE INDEX IF NOT EXISTS `idx_bindings_var_udid` ON `device_app_bindings`(`variant_id`,`ud_id`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_fingerprint` ON `detected_issues`(`fingerprint`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_last_seen_at` ON `detected_issues`(`last_seen_at`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_operation` ON `detected_issues`(`operation`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_owner_token_id` ON `detected_issues`(`owner_token_id`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_product_id` ON `detected_issues`(`product_id`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_source` ON `detected_issues`(`source`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_status` ON `detected_issues`(`status`);

CREATE INDEX IF NOT EXISTS `idx_detected_issues_variant_id` ON `detected_issues`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_device_app_bindings_app_id` ON `device_app_bindings`(`app_id`);

CREATE INDEX IF NOT EXISTS `idx_device_app_bindings_device_id` ON `device_app_bindings`(`device_id`);

CREATE INDEX IF NOT EXISTS `idx_device_app_bindings_ud_id` ON `device_app_bindings`(`ud_id`);

CREATE INDEX IF NOT EXISTS `idx_device_app_bindings_variant_id` ON `device_app_bindings`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_device_sessions_device_id` ON `device_sessions`(`device_id`);

CREATE INDEX IF NOT EXISTS `idx_device_sessions_expires_at` ON `device_sessions`(`expires_at`);

CREATE INDEX IF NOT EXISTS `idx_events_app_ts` ON `events`(`app_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_dev_ts` ON `events`(`device_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_error_code` ON `events`(`error_code`);

CREATE INDEX IF NOT EXISTS `idx_events_prod_ts` ON `events`(`product_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_rel_ts` ON `events`(`release_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_sess_ts` ON `events`(`session_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_status` ON `events`(`status`);

CREATE INDEX IF NOT EXISTS `idx_events_ts` ON `events`(`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_type_ts` ON `events`(`type`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_var_ts` ON `events`(`variant_id`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_events_variant_id` ON `events`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_ios_devices_created_at` ON `ios_devices`(`created_at`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_ios_devices_ud_id` ON `ios_devices`(`ud_id`);

CREATE INDEX IF NOT EXISTS `idx_nonces_token_used` ON `ud_id_nonces`(`browser_token_hash`,`used`,`created_at` desc);

CREATE INDEX IF NOT EXISTS `idx_products_created_at` ON `products`(`created_at`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_products_legacy_app_id` ON `products`(`legacy_app_id`);

CREATE INDEX IF NOT EXISTS `idx_products_published` ON `products`(`published`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_products_slug` ON `products`(`slug`);

CREATE INDEX IF NOT EXISTS `idx_provisioning_profiles_bundle_id` ON `provisioning_profiles`(`bundle_id`);

CREATE INDEX IF NOT EXISTS `idx_provisioning_profiles_expiration_date` ON `provisioning_profiles`(`expiration_date`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_provisioning_profiles_release_id` ON `provisioning_profiles`(`release_id`);

CREATE INDEX IF NOT EXISTS `idx_provisioning_profiles_team_id` ON `provisioning_profiles`(`team_id`);

CREATE INDEX IF NOT EXISTS `idx_provisioning_profiles_uuid` ON `provisioning_profiles`(`uuid`);

CREATE INDEX IF NOT EXISTS `idx_releases_app_created` ON `releases`(`app_id`,`created_at` desc);

CREATE INDEX IF NOT EXISTS `idx_releases_app_id` ON `releases`(`app_id`);

CREATE INDEX IF NOT EXISTS `idx_releases_build` ON `releases`(`build`);

CREATE INDEX IF NOT EXISTS `idx_releases_created_at` ON `releases`(`created_at`);

CREATE INDEX IF NOT EXISTS `idx_releases_download_count` ON `releases`(`download_count`);

CREATE INDEX IF NOT EXISTS `idx_releases_lan_only` ON `releases`(`lan_only`);

CREATE INDEX IF NOT EXISTS `idx_releases_var_build_created` ON `releases`(`variant_id`,`build` desc,`created_at` desc);

CREATE INDEX IF NOT EXISTS `idx_releases_variant_id` ON `releases`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_resign_jobs_created_at` ON `resign_jobs`(`created_at`);

CREATE INDEX IF NOT EXISTS `idx_resign_jobs_lease_until` ON `resign_jobs`(`lease_until`);

CREATE INDEX IF NOT EXISTS `idx_resign_jobs_release_id` ON `resign_jobs`(`release_id`);

CREATE INDEX IF NOT EXISTS `idx_resign_jobs_status` ON `resign_jobs`(`status`);

CREATE INDEX IF NOT EXISTS `idx_resign_jobs_variant_id` ON `resign_jobs`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_share_links_product_id` ON `share_links`(`product_id`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_share_links_token` ON `share_links`(`token`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_app_id` ON `ud_id_nonces`(`app_id`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_browser_token_hash` ON `ud_id_nonces`(`browser_token_hash`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_claim_token_hash` ON `ud_id_nonces`(`claim_token_hash`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_device_id` ON `ud_id_nonces`(`device_id`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_expires_at` ON `ud_id_nonces`(`expires_at`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_session_id` ON `ud_id_nonces`(`session_id`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_used` ON `ud_id_nonces`(`used`);

CREATE INDEX IF NOT EXISTS `idx_ud_id_nonces_variant_id` ON `ud_id_nonces`(`variant_id`);

CREATE INDEX IF NOT EXISTS `idx_upload_sessions_lease_until` ON `upload_sessions`(`lease_until`);

CREATE INDEX IF NOT EXISTS `idx_upload_sessions_status` ON `upload_sessions`(`status`);

CREATE INDEX IF NOT EXISTS `idx_variants_identifier` ON `variants`(`identifier`);

CREATE UNIQUE INDEX IF NOT EXISTS `idx_variants_legacy_app_id` ON `variants`(`legacy_app_id`);

CREATE INDEX IF NOT EXISTS `idx_variants_plat_created` ON `variants`(`platform`,`created_at`);

CREATE INDEX IF NOT EXISTS `idx_variants_platform` ON `variants`(`platform`);

CREATE INDEX IF NOT EXISTS `idx_variants_prod_pub_sort` ON `variants`(`product_id`,`published`,`sort_order`,`created_at`);

CREATE INDEX IF NOT EXISTS `idx_variants_product_id` ON `variants`(`product_id`);

CREATE INDEX IF NOT EXISTS `idx_variants_published` ON `variants`(`published`);

INSERT OR IGNORE INTO `system_settings` (`id`, `primary_domain`, `secondary_domains`, `organization`, `updated_at`, `storage_type`, `backup_enabled`, `backup_interval_hours`, `backup_keep`)
VALUES ('default', 'http://localhost:8000', '[]', 'AOTA Distribution', '2026-01-01T00:00:00.000Z', 's3', 0, 24, 7);
