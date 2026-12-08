-- ch05: Eino Graph CheckPointStore 持久化表(幂等建表,可重复执行)
-- 按 conversation_id 维度保存图状态快照(key 约定 conv:<conversation_id>),
-- 供状态审计与后续 ch08 interrupt/resume 复用。

CREATE TABLE IF NOT EXISTS graph_checkpoints (
    checkpoint_id VARCHAR(64) NOT NULL PRIMARY KEY,
    data          LONGBLOB    NOT NULL,
    updated_at    DATETIME    NOT NULL DEFAULT CURRENT_TIMESTAMP ON UPDATE CURRENT_TIMESTAMP
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
