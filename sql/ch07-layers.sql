-- =============================================================
-- ch07 · 分层上下文 · 建表 DDL（第二步，共两步）
-- 两件事：conversations 加一列记层 1 起点；新建一张分段摘要表。
--
-- 层的边界靠消息 id 表达，不搬数据：
--   id <= summary_upto_msg_id           已进摘要
--   summary_upto < id <= layer1_from    层 2，渲染成半压形态
--   id > layer1_from                    层 1，原样
--
-- 摘要一段一行、只追加：压完的段落不再回炉重压，一个事实只经历一次有损压缩。
-- 本脚本可重复幂等执行（MySQL 8.0 兼容）。
-- =============================================================

SET NAMES utf8mb4;

SET @col_layer1 := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'conversations'
    AND COLUMN_NAME = 'layer1_from_msg_id'
);
SET @sql := IF(
  @col_layer1 = 0,
  'ALTER TABLE conversations ADD COLUMN layer1_from_msg_id BIGINT UNSIGNED NULL COMMENT ''层1(原文)起点;此 id 之后原样,之前渲染成半压形态'' AFTER summary_upto_msg_id',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

CREATE TABLE IF NOT EXISTS conversation_summaries (
  id              BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
  conversation_id BIGINT UNSIGNED NOT NULL,
  seq             INT             NOT NULL COMMENT '第几段,从 1 开始',
  from_msg_id     BIGINT UNSIGNED NOT NULL COMMENT '这段覆盖的消息区间,闭区间',
  upto_msg_id     BIGINT UNSIGNED NOT NULL,
  content         TEXT            NOT NULL,
  created_at      DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP,
  PRIMARY KEY (id),
  UNIQUE KEY uk_conv_seq (conversation_id, seq),
  KEY idx_conv_upto (conversation_id, upto_msg_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='分段摘要,一段一行只追加';
