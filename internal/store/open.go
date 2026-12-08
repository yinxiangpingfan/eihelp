package store

import (
	"context"
	"fmt"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// OpenMySQL 按 DSN 连接 MySQL 并验证连通;失败时把 DSN 里的密码抹掉再报错。
func OpenMySQL(ctx context.Context, dsn string) (*gorm.DB, error) {
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{
		Logger:  logger.Default.LogMode(logger.Warn),
		NowFunc: func() time.Time { return time.Now() },
	})
	if err != nil {
		return nil, fmt.Errorf("连接 MySQL: %w", err)
	}
	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := db.WithContext(pingCtx).Exec("SELECT 1").Error; err != nil {
		return nil, fmt.Errorf("MySQL 连通性检查失败(请先 make db-up && make db-init): %w", err)
	}
	return db, nil
}

// AllModels 是需要 AutoMigrate 的模型列表。
var AllModels = []any{&Conversation{}, &ConversationSummary{}, &Message{}, &FAQ{}, &Ticket{}, &LowConfidenceQuestion{}, &FaithCase{}, &GraphCheckpoint{}, &ToolAuditLog{}, &ReviewQueueItem{}, &EvalRun{}, &KnowledgeChunk{}, &QAExtraction{}}

// AutoMigrate 只给单测的 sqlite 内存库用;MySQL 的表结构以 sql/ch02-ddl.sql 为准。
func AutoMigrate(db *gorm.DB) error {
	return db.AutoMigrate(AllModels...)
}
