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
	TicketTypeRefund    = "退款"
	TicketStatusPending = "待处理"
	TicketStatusHandled = "已处理"
)

// TicketTypes 是普通建工单允许的封闭枚举(售后/投诉/咨询);退款单由 create-refund 专用写 TicketTypeRefund。
var TicketTypes = []string{TicketTypeAfterSale, TicketTypeComplaint, TicketTypeConsult}

// AllTicketTypes 是 tickets.ticket_type 在 MySQL ENUM 中的全量值。
var AllTicketTypes = []string{TicketTypeAfterSale, TicketTypeComplaint, TicketTypeConsult, TicketTypeRefund}

// 工具调用审计来源(tool_audit_logs.tool_source)与状态(tool_audit_logs.status)。
const (
	ToolSourceBuiltin = "builtin"
	ToolSourceMCP     = "mcp"

	ToolAuditStatusSuccess         = "成功"
	ToolAuditStatusFailed          = "失败"
	ToolAuditStatusTimeout         = "超时"
	ToolAuditStatusValidationError = "校验拦下"
	ToolAuditStatusPermissionDeny  = "权限拒绝"
)

// Conversation 是会话壳:一通对话的统一身份,messages / tickets 都引用它。
type Conversation struct {
	ID               int64     `gorm:"primaryKey;autoIncrement"`
	UserID           string    `gorm:"column:user_id;type:varchar(64);not null;index"`
	Status           string    `gorm:"column:status;type:varchar(16);not null;default:'进行中'"`
	Summary          *string   `gorm:"column:summary;type:text"`
	SummaryUptoMsgID *int64    `gorm:"column:summary_upto_msg_id"`
	Layer1FromMsgID  *int64    `gorm:"column:layer1_from_msg_id"`
	CreatedAt        time.Time `gorm:"column:created_at"`
	UpdatedAt        time.Time `gorm:"column:updated_at"`
}

// TableName 让 sqlite 单测和 MySQL 都用同一张表名(gorm 默认会复数成 conversations,这里显式写死以免两边漂移)。
func (Conversation) TableName() string { return "conversations" }

// ConversationSummary 是 ch07 分段摘要表的一行:一段一行只追加,压完不回头重写。
type ConversationSummary struct {
	ID             int64     `gorm:"primaryKey;autoIncrement"`
	ConversationID int64     `gorm:"column:conversation_id;not null;uniqueIndex:uk_conv_seq,priority:1;index:idx_conv_upto,priority:1"`
	Seq            int       `gorm:"column:seq;not null;uniqueIndex:uk_conv_seq,priority:2"`
	FromMsgID      int64     `gorm:"column:from_msg_id;not null"`
	UptoMsgID      int64     `gorm:"column:upto_msg_id;not null;index:idx_conv_upto,priority:2"`
	Content        string    `gorm:"column:content;type:text;not null"`
	CreatedAt      time.Time `gorm:"column:created_at"`
}

func (ConversationSummary) TableName() string { return "conversation_summaries" }

// ConversationListItem 是侧栏会话列表只读接口的单条记录。
type ConversationListItem struct {
	ID               int64     `json:"id"`
	Status           string    `json:"status"`
	Preview          string    `json:"preview"`
	HasSummary       bool      `json:"has_summary"`
	SummaryUptoMsgID int64     `json:"summary_upto_msg_id,omitempty"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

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

// ToolAuditLog 是 ch08 工具调用审计流水:内置和 MCP 工具每次调用落一条,不挂外键。
type ToolAuditLog struct {
	ID             int64     `gorm:"primaryKey;autoIncrement" json:"id"`
	ConversationID *int64    `gorm:"column:conversation_id;index" json:"conversation_id,omitempty"`
	ToolCallID     *string   `gorm:"column:tool_call_id;type:varchar(64)" json:"tool_call_id,omitempty"`
	ToolName       string    `gorm:"column:tool_name;type:varchar(128);not null;index" json:"tool_name"`
	ToolSource     string    `gorm:"column:tool_source;type:varchar(16);not null" json:"tool_source"`
	MCPServer      *string   `gorm:"column:mcp_server;type:varchar(64)" json:"mcp_server,omitempty"`
	Arguments      *string   `gorm:"column:arguments;type:json" json:"arguments,omitempty"`
	ResultSummary  *string   `gorm:"column:result_summary;type:text" json:"result_summary,omitempty"`
	Status         string    `gorm:"column:status;type:varchar(16);not null;index" json:"status"`
	ErrorMessage   *string   `gorm:"column:error_message;type:varchar(512)" json:"error_message,omitempty"`
	RetryCount     int       `gorm:"column:retry_count;not null;default:0" json:"retry_count"`
	DurationMs     *int      `gorm:"column:duration_ms" json:"duration_ms,omitempty"`
	CreatedAt      time.Time `gorm:"column:created_at" json:"created_at"`
}

func (ToolAuditLog) TableName() string { return "tool_audit_logs" }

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
