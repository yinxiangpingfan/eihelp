package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cloudwego/eino/compose"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// GraphCheckpoint 映射 graph_checkpoints 表:保存 Eino 图状态快照 / interrupt checkpoint。
type GraphCheckpoint struct {
	CheckpointID string    `gorm:"column:checkpoint_id;type:varchar(64);primaryKey"`
	Data         []byte    `gorm:"column:data;type:longblob;not null"`
	UpdatedAt    time.Time `gorm:"column:updated_at"`
}

func (GraphCheckpoint) TableName() string { return "graph_checkpoints" }

// CheckpointStore 基于 GORM(MySQL / SQLite)实现 Eino compose.CheckPointStore。
type CheckpointStore struct {
	db *gorm.DB
}

var _ compose.CheckPointStore = (*CheckpointStore)(nil)

func NewCheckpointStore(db *gorm.DB) *CheckpointStore {
	return &CheckpointStore{db: db}
}

// CheckpointStore 返回与当前 Repo 共享连接池的 Eino CheckPointStore。
func (r *Repo) CheckpointStore() *CheckpointStore {
	return NewCheckpointStore(r.db)
}

func (s *CheckpointStore) Get(ctx context.Context, checkPointID string) ([]byte, bool, error) {
	id := strings.TrimSpace(checkPointID)
	if id == "" || len(id) > 64 {
		return nil, false, errors.New("checkpoint_id 长度必须在 1~64 之间")
	}
	var row GraphCheckpoint
	err := s.db.WithContext(ctx).First(&row, "checkpoint_id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("%w: 读取 checkpoint 失败: %w", ErrDB, err)
	}
	cp := make([]byte, len(row.Data))
	copy(cp, row.Data)
	return cp, true, nil
}

func (s *CheckpointStore) Set(ctx context.Context, checkPointID string, checkPoint []byte) error {
	id := strings.TrimSpace(checkPointID)
	if id == "" || len(id) > 64 {
		return errors.New("checkpoint_id 长度必须在 1~64 之间")
	}
	cp := make([]byte, len(checkPoint))
	copy(cp, checkPoint)
	row := GraphCheckpoint{
		CheckpointID: id,
		Data:         cp,
		UpdatedAt:    time.Now(),
	}
	if err := s.db.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "checkpoint_id"}},
		DoUpdates: clause.AssignmentColumns([]string{"data", "updated_at"}),
	}).Create(&row).Error; err != nil {
		return fmt.Errorf("%w: 写入 checkpoint 失败: %w", ErrDB, err)
	}
	return nil
}

// Delete 删除指定 checkpoint,满足 Eino 可选的 CheckPointDeleter 能力。
func (s *CheckpointStore) Delete(ctx context.Context, checkPointID string) error {
	id := strings.TrimSpace(checkPointID)
	if id == "" || len(id) > 64 {
		return errors.New("checkpoint_id 长度必须在 1~64 之间")
	}
	if err := s.db.WithContext(ctx).Delete(&GraphCheckpoint{}, "checkpoint_id = ?", id).Error; err != nil {
		return fmt.Errorf("%w: 删除 checkpoint 失败: %w", ErrDB, err)
	}
	return nil
}
