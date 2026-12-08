-- =============================================================
-- ch07 · 会话上下文管理 · 建表 DDL（第一步，共两步）
-- 给 conversations 表加两列：一段投影用的摘要，和摘要覆盖到哪条的锚点。
-- 分层要用的另一个锚点和分段摘要表在 ch07-layers.sql，两个文件都要 apply。
-- 本脚本可重复幂等执行（MySQL 8.0 兼容）。
-- =============================================================

SET NAMES utf8mb4;

SET @col_summary := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'conversations'
    AND COLUMN_NAME = 'summary'
);
SET @sql := IF(
  @col_summary = 0,
  'ALTER TABLE conversations ADD COLUMN summary TEXT NULL COMMENT ''最近几段梗概拼成的投影,拼装时跟证据一起挂在用户那句之后'' AFTER status',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

SET @col_upto := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'conversations'
    AND COLUMN_NAME = 'summary_upto_msg_id'
);
SET @sql := IF(
  @col_upto = 0,
  'ALTER TABLE conversations ADD COLUMN summary_upto_msg_id BIGINT UNSIGNED NULL COMMENT ''摘要已覆盖到哪条消息,滑窗从其后接原文'' AFTER summary',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
