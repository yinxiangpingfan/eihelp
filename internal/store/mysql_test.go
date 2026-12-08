//go:build mysql

package store_test

import (
	"os"
	"testing"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"github.com/yinxiangpingfan/eihelp/internal/store"
)

// TestRepo_MySQL 对 Docker 里的 MySQL 跑同一套用例:make test-mysql。
// 需要 MYSQL_TEST_DSN;没设就跳过。用独立的库,跑前按外键依赖顺序清空表。
func TestRepo_MySQL(t *testing.T) {
	dsn := os.Getenv("MYSQL_TEST_DSN")
	if dsn == "" {
		t.Skip("MYSQL_TEST_DSN 未设置,跳过 MySQL 集成测试")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if db.Migrator().HasTable(&store.LowConfidenceQuestion{}) {
		if err := db.Where("1 = 1").Delete(&store.LowConfidenceQuestion{}).Error; err != nil {
			t.Fatalf("truncate low_confidence_questions: %v", err)
		}
	}
	for _, m := range []any{&Message{}, &Ticket{}, &Conversation{}, &FAQ{}} {
		if err := db.Where("1 = 1").Delete(m).Error; err != nil {
			t.Fatalf("truncate %T: %v", m, err)
		}
	}
	runRepoTests(t, db)
}
