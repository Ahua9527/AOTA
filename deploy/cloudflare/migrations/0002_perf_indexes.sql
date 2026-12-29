-- Index hygiene & composite performance indexes (10WH).
-- Safe, idempotent, index-only DDL (zero table or row mutations).
-- Must match internal/store/models.go + reconcileSchemaIndexes in migrations.go.

-- 1. Drop poisoned low-cardinality boolean index on releases(lan_only).
DROP INDEX IF EXISTS `idx_releases_lan_only`;

-- 2. Drop indexes superseded by upgraded composite indexes.
DROP INDEX IF EXISTS `idx_events_status`;
DROP INDEX IF EXISTS `idx_events_error_code`;
DROP INDEX IF EXISTS `idx_releases_app_created`;
DROP INDEX IF EXISTS `idx_upload_sessions_status`;

-- 3. Drop strictly redundant single-column left-prefix indexes.
DROP INDEX IF EXISTS `idx_events_variant_id`;
DROP INDEX IF EXISTS `idx_releases_variant_id`;
DROP INDEX IF EXISTS `idx_releases_app_id`;
DROP INDEX IF EXISTS `idx_device_app_bindings_variant_id`;
DROP INDEX IF EXISTS `idx_ud_id_nonces_browser_token_hash`;
DROP INDEX IF EXISTS `idx_variants_platform`;
DROP INDEX IF EXISTS `idx_variants_product_id`;

-- 4. Create composite, covering, expression, and partial indexes.
CREATE INDEX IF NOT EXISTS `idx_events_status_ts` ON `events`(`status`,`ts` desc);
CREATE INDEX IF NOT EXISTS `idx_events_error_code_ts` ON `events`(`error_code`,`ts` desc);

CREATE INDEX IF NOT EXISTS `idx_ios_devices_reg_created` ON `ios_devices`(`apple_registered`,`created_at` desc);
CREATE INDEX IF NOT EXISTS `idx_ios_devices_ud_id_lower` ON `ios_devices`(LOWER(`ud_id`));

CREATE INDEX IF NOT EXISTS `idx_releases_var_lan_build_created` ON `releases`(`variant_id`,`lan_only`,`build` desc,`created_at` desc,`id` desc);
CREATE INDEX IF NOT EXISTS `idx_releases_lan_only_active` ON `releases`(`id`,`sha256`,`size_bytes`,`lan_only`) WHERE `lan_only`;
CREATE INDEX IF NOT EXISTS `idx_releases_var_created` ON `releases`(`variant_id`,`created_at` desc);
CREATE INDEX IF NOT EXISTS `idx_releases_var_dl` ON `releases`(`variant_id`,`download_count`);
CREATE INDEX IF NOT EXISTS `idx_releases_app_build_created` ON `releases`(`app_id`,`build` desc,`created_at` desc);

CREATE INDEX IF NOT EXISTS `idx_upload_sessions_status_created` ON `upload_sessions`(`status`,`created_at`);
CREATE INDEX IF NOT EXISTS `idx_upload_sessions_status_updated` ON `upload_sessions`(`status`,`updated_at`);

CREATE INDEX IF NOT EXISTS `idx_variants_prod_plat_pub_sort` ON `variants`(`product_id`,`platform`,`published`,`sort_order`,`created_at`);
