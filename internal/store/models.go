// Package store 是 ch02 的持久化层:gorm 连接、四张表的模型映射(conversations / messages / faq / tickets)
// 和 repository。MySQL 侧的表结构以 sql/ch02-ddl.sql 为准,这里只做映射;AutoMigrate 只给单测的 sqlite 用。
package store

import "time"

// 会话状态(conversations.status)。
const (
	ConversationStatusOpen      = "进行中"
	ConversationStatusHandedOff = "已转人工"
	ConversationStatusClosed    = "已结束"
)

// 消息角色(messages.role),对齐 Chat Completions 协议。
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// 工单类型(tickets.ticket_type)与处理状态(tickets.status)。
const (
	TicketTypeAfterSale = "售后"
	TicketTypeComplaint = "投诉"
	TicketTypeConsult   = "咨询"
	TicketStatusPending = "待处理"
	TicketStatusHandled = "已处理"
)

// TicketTypes 是工单类型的封闭枚举(与 DDL 的 ENUM 一致)。
var TicketTypes = []string{TicketTypeAfterSale, TicketTypeComplaint, TicketTypeConsult}

// Conversation 是会话壳:一通对话的统一身份,messages / tickets 都引用它。
type Conversation struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	UserID    string    `gorm:"column:user_id;type:varchar(64);not null;index"`
	Status    string    `gorm:"column:status;type:varchar(16);not null;default:'进行中'"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

// TableName 让 sqlite 单测和 MySQL 都用同一张表名(gorm 默认会复数成 conversations,这里显式写死以免两边漂移)。
func (Conversation) TableName() string { return "conversations" }

// Message 是消息流水。ToolCalls 是 assistant 带的工具调用申请单(JSON 文本,nil 表示没有);
// ToolCallID 是 tool 消息对应的申请单 id,回灌时对号入座。
type Message struct {
	ID             int64     `gorm:"primaryKey;autoIncrement"`
	ConversationID int64     `gorm:"column:conversation_id;not null;index"`
	Role           string    `gorm:"column:role;type:varchar(16);not null"`
	Content        string    `gorm:"column:content;type:text"`
	ToolCalls      *string   `gorm:"column:tool_calls;type:json"`
	ToolCallID     string    `gorm:"column:tool_call_id;type:varchar(64)"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (Message) TableName() string { return "messages" }

// FAQ 是常见问答对,query_faq 的数据源。
type FAQ struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	Question  string    `gorm:"column:question;type:varchar(512);not null"`
	Answer    string    `gorm:"column:answer;type:text;not null"`
	Category  string    `gorm:"column:category;type:varchar(64);not null;index"`
	CreatedAt time.Time `gorm:"column:created_at"`
	UpdatedAt time.Time `gorm:"column:updated_at"`
}

func (FAQ) TableName() string { return "faq" }

// Ticket 是人工工单,工单号当业务主键。
type Ticket struct {
	TicketNo       string    `gorm:"column:ticket_no;type:varchar(32);primaryKey"`
	ConversationID int64     `gorm:"column:conversation_id;not null;index"`
	Description    string    `gorm:"column:description;type:text;not null"`
	TicketType     string    `gorm:"column:ticket_type;type:varchar(16);not null"`
	Status         string    `gorm:"column:status;type:varchar(16);not null;default:'待处理'"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (Ticket) TableName() string { return "tickets" }

// SeedFAQs 与 sql/ch02-seed.sql 一致:书面语、问题里不含品类词,
// 让"退货政策"能命中、"邮费是多少"对不上"运费怎么算"(验收 3 的预期漏召回)。
var SeedFAQs = []FAQ{
	{Question: "退货政策", Answer: "支持 7 天无理由退货,商品需保持完好、不影响二次销售,具体以平台售后规则为准。", Category: "售后"},
	{Question: "如何申请退款", Answer: "在「我的订单」找到对应订单点击「申请退款」,按提示提交,审核通过后原路退回。", Category: "售后"},
	{Question: "换货流程", Answer: "收到商品 7 天内可申请换货,联系客服登记后将商品寄回,平台核验无误后补发新品。", Category: "售后"},
	{Question: "发货时效", Answer: "现货商品付款后 48 小时内发货,预售商品以商品详情页标注的发货时间为准。", Category: "物流"},
	{Question: "运费怎么算", Answer: "单笔订单满 99 元包邮,未满收取 10 元运费,偏远地区运费另计。", Category: "物流"},
	{Question: "发票如何开具", Answer: "在「我的订单」-「申请开票」提交抬头与税号,电子发票将于 3 个工作日内发送至邮箱。", Category: "账务"},
}
