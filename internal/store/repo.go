package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"
)

// ErrNotFound 表示按 id 没查到。
var ErrNotFound = errors.New("记录不存在")

// ErrDB 是所有数据库错误的哨兵:上层据此回 503,而不是当成上游或请求错误。
var ErrDB = errors.New("数据库错误")

// Repo 封装四张表的访问;不包含业务判断(状态流转的规则在 tools / chat 里)。
type Repo struct {
	db *gorm.DB
}

func NewRepo(db *gorm.DB) *Repo { return &Repo{db: db} }

// ---- conversations ----

func (r *Repo) CreateConversation(ctx context.Context, userID string) (*Conversation, error) {
	c := &Conversation{UserID: userID, Status: ConversationStatusOpen}
	if err := r.db.WithContext(ctx).Create(c).Error; err != nil {
		return nil, err
	}
	return c, nil
}

func (r *Repo) GetConversation(ctx context.Context, id int64) (*Conversation, error) {
	var c Conversation
	err := r.db.WithContext(ctx).First(&c, "id = ?", id).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func (r *Repo) SetConversationStatus(ctx context.Context, id int64, status string) error {
	return r.db.WithContext(ctx).Model(&Conversation{}).Where("id = ?", id).Update("status", status).Error
}

// ---- messages ----

func (r *Repo) AppendMessage(ctx context.Context, m *Message) error {
	return r.db.WithContext(ctx).Create(m).Error
}

// AppendMessages 在一个事务里按顺序写入多条消息。
func (r *Repo) AppendMessages(ctx context.Context, ms []*Message) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		for _, m := range ms {
			if err := tx.Create(m).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// ListMessages 返回会话最早的 limit 条之后的消息——即"最新 limit 条",按 id 升序。
func (r *Repo) ListMessages(ctx context.Context, conversationID int64, limit int) ([]*Message, error) {
	var out []*Message
	err := r.db.WithContext(ctx).
		Where("conversation_id = ?", conversationID).
		Order("id DESC").Limit(limit).
		Find(&out).Error
	if err != nil {
		return nil, err
	}
	// 取出来是新→旧,翻回旧→新
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListReplayable 返回可以回放给模型的历史:只含 user 与"有正文且不带工具调用"的 assistant,
// tool 行和带 tool_calls 的 assistant 行只留在库里备查(跨轮回放会污染续接)。
func (r *Repo) ListReplayable(ctx context.Context, conversationID int64, limit int) ([]*Message, error) {
	var out []*Message
	err := r.db.WithContext(ctx).
		Where("conversation_id = ?", conversationID).
		Where("role = ? OR (role = ? AND tool_calls IS NULL AND content <> '')", RoleUser, RoleAssistant).
		Order("id DESC").Limit(limit).
		Find(&out).Error
	if err != nil {
		return nil, err
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ---- faq ----

func (r *Repo) CreateFAQ(ctx context.Context, f *FAQ) error {
	return r.db.WithContext(ctx).Create(f).Error
}

// SearchFAQ 用关键词对 question / answer 做 LIKE,最多 limit 条。关键词不转义,调用方传纯文本。
func (r *Repo) SearchFAQ(ctx context.Context, keyword string, limit int) ([]*FAQ, error) {
	var out []*FAQ
	pat := "%" + keyword + "%"
	err := r.db.WithContext(ctx).
		Where("question LIKE ? OR answer LIKE ?", pat, pat).
		Order("id ASC").Limit(limit).
		Find(&out).Error
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---- tickets ----

func (r *Repo) CreateTicket(ctx context.Context, t *Ticket) error {
	if t.Status == "" {
		t.Status = TicketStatusPending
	}
	return r.db.WithContext(ctx).Create(t).Error
}

func (r *Repo) GetTicket(ctx context.Context, ticketNo string) (*Ticket, error) {
	var t Ticket
	err := r.db.WithContext(ctx).First(&t, "ticket_no = ?", ticketNo).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return &t, nil
}

// CountTicketsSince 统计某个时间点之后创建的工单数,用来生成当日流水号。
func (r *Repo) CountTicketsSince(ctx context.Context, since time.Time) (int64, error) {
	var n int64
	err := r.db.WithContext(ctx).Model(&Ticket{}).Where("created_at >= ?", since).Count(&n).Error
	return n, err
}
