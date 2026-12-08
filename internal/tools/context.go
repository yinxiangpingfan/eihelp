package tools

import (
	"context"
	"strings"
)

type convCtxKey struct{}
type userCtxKey struct{}

// WithConversationID 把当前会话 id 放进 ctx,供 create_ticket 这类需要会话身份的工具读取——
// 相当于参考项目里的 InjectedToolArg:后端注入,不暴露给模型。
func WithConversationID(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, convCtxKey{}, id)
}

// ConversationFromContext 取出当前会话 id;没有就返回 false。
func ConversationFromContext(ctx context.Context) (int64, bool) {
	id, ok := ctx.Value(convCtxKey{}).(int64)
	return id, ok && id > 0
}

// WithUserID 把当前登录用户的 user_id 注入工具上下文,供纵深归属校验读取。
func WithUserID(ctx context.Context, userID string) context.Context {
	return context.WithValue(ctx, userCtxKey{}, strings.TrimSpace(userID))
}

// UserFromContext 取出注入的 user_id;为空返回 false。
func UserFromContext(ctx context.Context) (string, bool) {
	uid, ok := ctx.Value(userCtxKey{}).(string)
	uid = strings.TrimSpace(uid)
	return uid, ok && uid != ""
}
