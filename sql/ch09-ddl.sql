-- =============================================================
-- ch09 · 可观测性与数据飞轮 · 建表 DDL
-- 本章新建: review_queue(待审队列,标准化去重后的知识缺口)
--          eval_runs(自动化评估流水线每轮结果,连起来看趋势)
-- 并给 ch04 的 low_confidence_questions 幂等加两列:
--   retrieved_chunks  存落池时的召回片段快照(Top 几条原文和得分),没走检索为 NULL
--   matched_review_id 记这条原话查重后归并到哪个缺口,指向 review_queue.id
-- 本脚本可重复幂等执行(MySQL 8.0 兼容)。
-- =============================================================

SET NAMES utf8mb4;

-- 待审队列:一行 = 一个去重后的知识缺口;查重命中就累加 occurrence_count,不新建行
CREATE TABLE IF NOT EXISTS review_queue (
  id                  BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '缺口主键,也是查重命中要返回的 matched_question_id',
  normalized_question VARCHAR(512)    NOT NULL                COMMENT '标准化后的 FAQ 式问题',
  ai_suggested_answer TEXT            NULL                    COMMENT '模型生成的示例答案,备查',
  occurrence_count    INT UNSIGNED    NOT NULL DEFAULT 1      COMMENT '出现次数,查重命中累加,越高越该优先补',
  review_status       ENUM('待审','通过','驳回') NOT NULL DEFAULT '待审' COMMENT '人工审核状态',
  approved_answer     TEXT            NULL                    COMMENT '审核通过时补的核准答案,走 ch03 落库流程写回知识库',
  created_at          DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '首次入队时间',
  updated_at          DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP COMMENT '更新时间',
  PRIMARY KEY (id),
  KEY idx_review_status (review_status)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='飞轮待审队列';

-- 评估轮次:一行 = 评估流水线跑完的一轮,各指标分数收进 metrics JSON,按时间连起来就是趋势线
CREATE TABLE IF NOT EXISTS eval_runs (
  id           BIGINT UNSIGNED NOT NULL AUTO_INCREMENT COMMENT '评估轮次主键',
  triggered_by ENUM('定时','手动') NOT NULL DEFAULT '定时' COMMENT '这轮怎么起的:定时任务,或某次改动后手动跑',
  dataset_size INT UNSIGNED    NOT NULL                COMMENT '这轮跑的评估集条数',
  metrics      JSON            NOT NULL                COMMENT '各指标分数,如 {"recall_at_5":0.82,"mrr":0.71,"faithfulness":0.90,"refusal_rate":0.95}',
  created_at   DATETIME        NOT NULL DEFAULT CURRENT_TIMESTAMP COMMENT '跑完落表时间',
  PRIMARY KEY (id),
  KEY idx_created_at (created_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COMMENT='自动化评估流水线轮次结果';

-- 幂等添加 low_confidence_questions.retrieved_chunks
SET @col_chunks := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'low_confidence_questions'
    AND COLUMN_NAME = 'retrieved_chunks'
);
SET @sql := IF(
  @col_chunks = 0,
  'ALTER TABLE low_confidence_questions ADD COLUMN retrieved_chunks JSON NULL COMMENT ''落池时的召回片段快照:Top 几条的原文与得分,审核页展示用;没走检索为 NULL'' AFTER reason',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- 幂等添加 low_confidence_questions.matched_review_id
SET @col_matched := (
  SELECT COUNT(*) FROM information_schema.COLUMNS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'low_confidence_questions'
    AND COLUMN_NAME = 'matched_review_id'
);
SET @sql := IF(
  @col_matched = 0,
  'ALTER TABLE low_confidence_questions ADD COLUMN matched_review_id BIGINT UNSIGNED NULL COMMENT ''查重后归并到的缺口,指向 review_queue.id'' AFTER retrieved_chunks',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- 幂等添加索引 idx_matched_review_id
SET @idx_matched := (
  SELECT COUNT(*) FROM information_schema.STATISTICS
  WHERE TABLE_SCHEMA = DATABASE()
    AND TABLE_NAME = 'low_confidence_questions'
    AND INDEX_NAME = 'idx_matched_review_id'
);
SET @sql := IF(
  @idx_matched = 0,
  'ALTER TABLE low_confidence_questions ADD KEY idx_matched_review_id (matched_review_id)',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;

-- 幂等添加外键 fk_lcq_review
SET @fk_review := (
  SELECT COUNT(*) FROM information_schema.TABLE_CONSTRAINTS
  WHERE CONSTRAINT_SCHEMA = DATABASE()
    AND TABLE_NAME = 'low_confidence_questions'
    AND CONSTRAINT_NAME = 'fk_lcq_review'
    AND CONSTRAINT_TYPE = 'FOREIGN KEY'
);
SET @sql := IF(
  @fk_review = 0,
  'ALTER TABLE low_confidence_questions ADD CONSTRAINT fk_lcq_review FOREIGN KEY (matched_review_id) REFERENCES review_queue (id) ON DELETE SET NULL',
  'SELECT 1'
);
PREPARE stmt FROM @sql;
EXECUTE stmt;
DEALLOCATE PREPARE stmt;
