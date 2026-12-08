package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"gorm.io/gorm"
)

const (
	maxAuditToolCallIDRunes = 64
	maxAuditToolNameRunes   = 128
	maxAuditMCPServerRunes  = 64
	maxAuditErrorRunes      = 500
	maxAuditSummaryRunes    = 2000
)

// ToolAuditInput 是写入 tool_audit_logs 的不可变输入载荷。
type ToolAuditInput struct {
	ConversationID int64
	ToolCallID     string
	ToolName       string
	ToolSource     string
	MCPServer      string
	Arguments      string // 原始 JSON 或非 JSON 文本(非法 JSON 时会自动包装成合法 JSON 对象以防 MySQL JSON 列报错)
	ResultSummary  string
	Status         string
	ErrorMessage   string
	RetryCount     int
	DurationMs     int
}

// InsertToolAudit 写入一条工具调用审计日志,按表列宽安全收口,避免模型构造超长名称/错误导致落库失败。
func (r *Repo) InsertToolAudit(ctx context.Context, in ToolAuditInput) (*ToolAuditLog, error) {
	if r == nil || r.db == nil {
		return nil, errors.New("audit repo 未初始化")
	}
	name := capRunes(strings.TrimSpace(in.ToolName), maxAuditToolNameRunes)
	if name == "" {
		name = "unknown"
	}
	source := in.ToolSource
	if source != ToolSourceBuiltin && source != ToolSourceMCP {
		source = ToolSourceBuiltin
	}
	status := in.Status
	if !isValidAuditStatus(status) {
		status = ToolAuditStatusFailed
	}
	retry := in.RetryCount
	if retry < 0 {
		retry = 0
	}
	if retry > 255 {
		retry = 255
	}
	dur := in.DurationMs
	if dur < 0 {
		dur = 0
	}

	row := &ToolAuditLog{
		ToolName:   name,
		ToolSource: source,
		Status:     status,
		RetryCount: retry,
		DurationMs: &dur,
	}
	if in.ConversationID > 0 {
		cid := in.ConversationID
		row.ConversationID = &cid
	}
	if id := capRunes(strings.TrimSpace(in.ToolCallID), maxAuditToolCallIDRunes); id != "" {
		row.ToolCallID = &id
	}
	if srv := capRunes(strings.TrimSpace(in.MCPServer), maxAuditMCPServerRunes); srv != "" {
		row.MCPServer = &srv
	}
	if rawArgs := strings.TrimSpace(in.Arguments); rawArgs != "" {
		normalized := normalizeAuditJSON(rawArgs)
		row.Arguments = &normalized
	}
	if sum := capRunes(in.ResultSummary, maxAuditSummaryRunes); sum != "" {
		row.ResultSummary = &sum
	}
	if errMsg := capRunes(strings.TrimSpace(in.ErrorMessage), maxAuditErrorRunes); errMsg != "" {
		row.ErrorMessage = &errMsg
	}

	if err := r.db.WithContext(ctx).Create(row).Error; err != nil {
		return nil, err
	}
	return row, nil
}

// ListToolAuditsByConversation 按时间倒序列出某会话的工具调用审计(最多 limit 条,<=0 默认 100)。
func (r *Repo) ListToolAuditsByConversation(ctx context.Context, conversationID int64, limit int) ([]*ToolAuditLog, error) {
	if limit <= 0 {
		limit = 100
	}
	var rows []*ToolAuditLog
	err := r.db.WithContext(ctx).
		Where("conversation_id = ?", conversationID).
		Order("id DESC").
		Limit(limit).
		Find(&rows).Error
	return rows, err
}

// LatestToolAudit 返回指定工具名的最新一条审计记录;无记录时返回 ErrNotFound。
func (r *Repo) LatestToolAudit(ctx context.Context, toolName string) (*ToolAuditLog, error) {
	var row ToolAuditLog
	err := r.db.WithContext(ctx).
		Where("tool_name = ?", strings.TrimSpace(toolName)).
		Order("id DESC").
		First(&row).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &row, nil
}

func isValidAuditStatus(s string) bool {
	switch s {
	case ToolAuditStatusSuccess,
		ToolAuditStatusFailed,
		ToolAuditStatusTimeout,
		ToolAuditStatusValidationError,
		ToolAuditStatusPermissionDeny:
		return true
	default:
		return false
	}
}

func normalizeAuditJSON(raw string) string {
	if json.Valid([]byte(raw)) {
		return raw
	}
	b, err := json.Marshal(map[string]string{"_raw": capRunes(raw, maxAuditSummaryRunes)})
	if err != nil {
		return `{"_raw":"<marshal_error>"}`
	}
	return string(b)
}

func capRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	rs := []rune(s)
	return string(rs[:max])
}
