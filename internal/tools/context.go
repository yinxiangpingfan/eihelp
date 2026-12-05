package tools

import "context"

type ctxKey struct{}

// WithConversationID 把当前会话 id 放进 ctx,供 create_ticket 这类需要会话身份的工具读取——
// 相当于参考项目里的 InjectedToolArg:后端注入,不暴露给模型。
func WithConversationID(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// ConversationFromContext 取出当前会话 id;没有就返回 false。
func ConversationFromContext(ctx context.Context) (int64, bool) {
	id, ok := ctx.Value(ctxKey{}).(int64)
	return id, ok && id > 0
}
