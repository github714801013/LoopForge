-- Idempotent MySQL migration for the S3 object storage rollout.
--
-- Adds the assistant attachment metadata table, the cross-instance attachment
-- GC queue, and nullable/defaulted storage columns on the existing byte-holding
-- tables. No data is migrated or seeded here; loopforge-s3-migrate copies
-- historical content and leaves the old columns readable.
--
-- Every statement can be re-run: tables use CREATE TABLE IF NOT EXISTS and
-- column additions are guarded by information_schema.COLUMNS.

SET NAMES utf8mb4;

CREATE TABLE IF NOT EXISTS `assistant_attachment_objects` (
  `owner_user_id` BIGINT NOT NULL COMMENT '附件属主用户 ID',
  `id` VARCHAR(32) NOT NULL COMMENT '附件 ID（32 位十六进制）',
  `project_id` VARCHAR(64) NOT NULL DEFAULT '' COMMENT '所属项目 ID，空表示工作台私有附件',
  `name` VARCHAR(240) NOT NULL COMMENT '原始文件名',
  `mime_type` VARCHAR(255) NOT NULL COMMENT '内容类型',
  `size_bytes` BIGINT NOT NULL COMMENT '正文字节数',
  `sha256` CHAR(64) NOT NULL COMMENT '正文 SHA-256（小写十六进制）',
  `storage_key` VARCHAR(512) NOT NULL COMMENT '对象存储 key',
  `create_time` DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '创建时间',
  `create_by` VARCHAR(50) NULL COMMENT '创建人登录名',
  `update_time` DATETIME NULL COMMENT '更新时间',
  `update_by` VARCHAR(50) NULL COMMENT '更新人登录名',
  `is_deleted` TINYINT NOT NULL DEFAULT 0 COMMENT '软删除标识：0 未删除，1 已删除',
  PRIMARY KEY (`owner_user_id`, `id`),
  KEY `idx_assistant_attachment_deleted` (`is_deleted`, `owner_user_id`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='助手附件对象元数据（正文在 S3）';

CREATE TABLE IF NOT EXISTS `assistant_attachment_gc` (
  `owner_user_id` BIGINT NOT NULL COMMENT '附件属主用户 ID',
  `attachment_id` VARCHAR(32) NOT NULL COMMENT '待回收附件 ID',
  `attempts` INT NOT NULL DEFAULT 0 COMMENT '已尝试次数',
  `next_attempt_at` DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '下次可处理时间',
  `last_error` VARCHAR(255) NOT NULL DEFAULT '' COMMENT '最近一次失败原因',
  `create_time` DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '入队时间',
  PRIMARY KEY (`owner_user_id`, `attachment_id`),
  KEY `idx_assistant_attachment_gc_due` (`next_attempt_at`)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci COMMENT='助手附件回收队列（跨实例共享）';

SET @skill_files_storage_key = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'skill_files' AND COLUMN_NAME = 'storage_key'),
  'DO 0',
  'ALTER TABLE `skill_files` ADD COLUMN `storage_key` VARCHAR(512) NOT NULL DEFAULT '''' COMMENT ''对象存储 key；空表示正文仍在 content 列''');
PREPARE skill_files_storage_key_stmt FROM @skill_files_storage_key;
EXECUTE skill_files_storage_key_stmt;
DEALLOCATE PREPARE skill_files_storage_key_stmt;

SET @mcp_files_storage_key = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'mcp_files' AND COLUMN_NAME = 'storage_key'),
  'DO 0',
  'ALTER TABLE `mcp_files` ADD COLUMN `storage_key` VARCHAR(512) NOT NULL DEFAULT '''' COMMENT ''对象存储 key；空表示正文仍在 content 列''');
PREPARE mcp_files_storage_key_stmt FROM @mcp_files_storage_key;
EXECUTE mcp_files_storage_key_stmt;
DEALLOCATE PREPARE mcp_files_storage_key_stmt;

SET @run_artifact_blobs_storage_key = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'run_artifact_blobs' AND COLUMN_NAME = 'storage_key'),
  'DO 0',
  'ALTER TABLE `run_artifact_blobs` ADD COLUMN `storage_key` VARCHAR(512) NOT NULL DEFAULT '''' COMMENT ''对象存储 key；空表示正文仍在 chunks 表''');
PREPARE run_artifact_blobs_storage_key_stmt FROM @run_artifact_blobs_storage_key;
EXECUTE run_artifact_blobs_storage_key_stmt;
DEALLOCATE PREPARE run_artifact_blobs_storage_key_stmt;

SET @issue_images_storage_key = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'issue_images' AND COLUMN_NAME = 'storage_key'),
  'DO 0',
  'ALTER TABLE `issue_images` ADD COLUMN `storage_key` VARCHAR(512) NOT NULL DEFAULT '''' COMMENT ''对象存储 key；空表示正文仍在 data 列''');
PREPARE issue_images_storage_key_stmt FROM @issue_images_storage_key;
EXECUTE issue_images_storage_key_stmt;
DEALLOCATE PREPARE issue_images_storage_key_stmt;

SET @issue_images_size_bytes = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'issue_images' AND COLUMN_NAME = 'size_bytes'),
  'DO 0',
  'ALTER TABLE `issue_images` ADD COLUMN `size_bytes` BIGINT NOT NULL DEFAULT 0 COMMENT ''正文字节数''');
PREPARE issue_images_size_bytes_stmt FROM @issue_images_size_bytes;
EXECUTE issue_images_size_bytes_stmt;
DEALLOCATE PREPARE issue_images_size_bytes_stmt;

SET @issue_images_sha256 = IF(
  EXISTS (SELECT 1 FROM information_schema.COLUMNS
          WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'issue_images' AND COLUMN_NAME = 'sha256'),
  'DO 0',
  'ALTER TABLE `issue_images` ADD COLUMN `sha256` CHAR(64) NOT NULL DEFAULT '''' COMMENT ''正文 SHA-256（小写十六进制）''');
PREPARE issue_images_sha256_stmt FROM @issue_images_sha256;
EXECUTE issue_images_sha256_stmt;
DEALLOCATE PREPARE issue_images_sha256_stmt;
