// Package storetest 给其他包的单测提供一个开箱即用的 sqlite 内存库(纯 Go 驱动,不需要 Docker),
// 并按 GORM 模型 AutoMigrate 四张表。只在测试里 import。
package storetest

import (
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// NewDB 返回一个已建表的内存库;失败直接 t.Fatal。
func NewDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	// :memory: SQLite 每个连接都是独立空库,限制单连接确保并发 goroutine 共享同一张内存库。
	if sqlDB, err := db.DB(); err == nil {
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	if err := store.AutoMigrate(db); err != nil {
		t.Fatalf("automigrate: %v", err)
	}
	return db
}

// SeedFAQ 灌入与 sql/ch02-seed.sql 相同的 6 条 FAQ。
func SeedFAQ(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, f := range store.SeedFAQs {
		f := f
		if err := db.Create(&f).Error; err != nil {
			t.Fatalf("seed faq: %v", err)
		}
	}
}
