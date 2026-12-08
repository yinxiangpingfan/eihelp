-- =============================================================
-- ch06 · 意图识别与对话管理正式版 · 幂等迁移 DDL
-- 将 tickets.ticket_type 扩充加入 '退款',供退款单表单提交落库复用 tickets 表
-- 执行方式: make schema-ch06(幂等,可重复执行)
-- =============================================================

SET NAMES utf8mb4;

ALTER TABLE tickets
  MODIFY COLUMN ticket_type ENUM('售后','投诉','咨询','退款') NOT NULL COMMENT '工单类型';
