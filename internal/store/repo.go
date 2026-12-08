package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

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
	if err := r.db.WithContext(ctx).Create(m).Error; err != nil {
		return err
	}
	if m.ConversationID > 0 {
		_ = r.db.WithContext(ctx).Model(&Conversation{}).
			Where("id = ?", m.ConversationID).
			Update("updated_at", time.Now()).Error
	}
	return nil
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

// SearchFAQ 拿用户的问题原话查 FAQ,逐级放宽关键词,哪一级先命中就返回(最多 limit 条):
//  1. 整句 LIKE;2) 按标点 / 空格切出的词段;3) 每段连续中日韩文字的相邻两字。
//
// 仍是 SQL LIKE,不走向量:"发票怎么开" 靠第 3 级碰到"发票如何开具",而"邮费是多少"三级都碰不到"运费怎么算"
// (验收 3 的预期漏召回,留给向量检索那一章)。关键词不转义,调用方传纯文本。
func (r *Repo) SearchFAQ(ctx context.Context, question string, limit int) ([]*FAQ, error) {
	q := strings.TrimSpace(question)
	if q == "" {
		return nil, nil
	}
	for _, terms := range faqTermSets(q) {
		out, err := r.likeFAQ(ctx, terms, limit)
		if err != nil {
			return nil, err
		}
		if len(out) > 0 {
			return out, nil
		}
	}
	return nil, nil
}

// faqTermSets 给出逐级放宽的词组,第 0 级最严。
func faqTermSets(q string) [][]string {
	sets := [][]string{{q}}
	if segs := splitTerms(q); len(segs) > 1 {
		sets = append(sets, segs)
	}
	if grams := cjkBigrams(q); len(grams) > 0 && !(len(grams) == 1 && grams[0] == q) {
		sets = append(sets, grams)
	}
	return sets
}

// splitTerms 按标点、空白和其他非文字字符把问题切成词段。
func splitTerms(q string) []string {
	return strings.FieldsFunc(q, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func (r *Repo) likeFAQ(ctx context.Context, terms []string, limit int) ([]*FAQ, error) {
	var out []*FAQ
	// 每个 term 一组 (question LIKE OR answer LIKE),组间 OR,用括号包起来避免和别的条件串味
	conds := make([]string, 0, len(terms))
	args := make([]any, 0, len(terms)*2)
	for _, t := range terms {
		conds = append(conds, "(question LIKE ? OR answer LIKE ?)")
		args = append(args, "%"+t+"%", "%"+t+"%")
	}
	err := r.db.WithContext(ctx).
		Where(strings.Join(conds, " OR "), args...).
		Order("id ASC").Limit(limit).
		Find(&out).Error
	if err != nil {
		return nil, err
	}
	return out, nil
}

// faqStopwords 是问句里的虚词 / 语气词,拿去 LIKE 只会带来噪声("怎么" 会碰到"运费怎么算")。
var faqStopwords = map[string]bool{
	"怎么": true, "怎样": true, "如何": true, "什么": true, "多少": true, "可以": true, "是否": true,
	"有没有": true, "请问": true, "一下": true, "吗": true, "呢": true, "吧": true, "啊": true, "呀": true,
	"的": true, "了": true, "是": true, "不": true, "我": true, "我的": true, "你": true, "你们": true, "想": true,
}

// cjkBigrams 取关键词里每段连续中日韩文字的相邻两字组合(去掉虚词,最多 6 个),没有 CJK 就返回原词。
func cjkBigrams(keyword string) []string {
	var grams []string
	run := []rune{}
	flush := func() {
		if len(run) == 1 {
			grams = append(grams, string(run))
		}
		for i := 0; i+1 < len(run) && len(grams) < 6; i++ {
			if g := string(run[i : i+2]); !faqStopwords[g] {
				grams = append(grams, g)
			}
		}
		run = run[:0]
	}
	for _, r := range keyword {
		if unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) || unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r) {
			run = append(run, r)
			continue
		}
		flush()
	}
	flush()
	if len(grams) == 0 {
		return []string{keyword}
	}
	return grams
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

// CreateTicketAtomic 在单个事务内生成当日唯一工单号(按当日最大流水号 +1,避免删单/并发冲突)、
// 写入 tickets 表并将 conversations.status 更新为「已转人工」。
func (r *Repo) CreateTicketAtomic(ctx context.Context, convID int64, desc, ticketType, datePrefix string) (*Ticket, error) {
	var created *Ticket
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		prefix := "TK" + datePrefix
		var last Ticket
		err := tx.Model(&Ticket{}).
			Where("ticket_no LIKE ?", prefix+"%").
			Order("ticket_no DESC").
			Limit(1).
			First(&last).Error
		seq := 1
		if err == nil && len(last.TicketNo) > len(prefix) {
			suffix := last.TicketNo[len(prefix):]
			var parsed int
			for _, ch := range suffix {
				if ch < '0' || ch > '9' {
					parsed = 0
					break
				}
				parsed = parsed*10 + int(ch-'0')
			}
			if parsed > 0 {
				seq = parsed + 1
			}
		} else if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}

		// 若遇并发主键冲突最多顺序递增重试 5 次
		for attempt := 0; attempt < 5; attempt++ {
			t := &Ticket{
				TicketNo:       fmt.Sprintf("%s%03d", prefix, seq+attempt),
				ConversationID: convID,
				Description:    desc,
				TicketType:     ticketType,
				Status:         TicketStatusPending,
			}
			if err := tx.Create(t).Error; err != nil {
				if attempt < 4 && isDuplicateKeyErr(err) {
					continue
				}
				return err
			}
			if err := tx.Model(&Conversation{}).Where("id = ?", convID).Update("status", ConversationStatusHandedOff).Error; err != nil {
				return err
			}
			created = t
			return nil
		}
		return errors.New("生成唯一工单号重试耗尽")
	})
	return created, err
}

func isDuplicateKeyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "duplicate") || strings.Contains(msg, "unique constraint")
}
