package tools

import (
	"slices"
	"strconv"
	"strings"
)

// DemoOrderIDs 是文档、演示和验收脚本共用的固定订单号:每个登录用户名下都包含这两笔,
// 便于任意账号即开即测;想测试归属校验拦截,随便报一个不在该用户名下的单号(如 9999)即可。
var DemoOrderIDs = []string{"1001", "2002"}

// OrderSummary 是发给前端订单选择器卡片的精简订单摘要。
type OrderSummary struct {
	OrderID string  `json:"order_id"`
	Product string  `json:"product"`
	Status  string  `json:"status"`
	Amount  float64 `json:"amount"`
}

// OrderSnapshot 返回指定订单号的确定性订单快照(与 query_order 同源)。
func OrderSnapshot(orderID string) OrderOutput {
	id := strings.TrimSpace(orderID)
	return newMock("order:"+id).order(id, "")
}

// ListUserOrders 按 user_id 稳定列出该用户的订单(不落库):两笔演示单 + 2~4 笔确定性订单。
// 每笔均来自 OrderSnapshot,前端点选回填 order_id 后与 query_order / fetch_order 完全一致。
func ListUserOrders(userID string) []OrderSummary {
	uid := strings.TrimSpace(userID)
	if uid == "" {
		return nil
	}
	m := newMock("user_orders:" + uid)
	ids := make([]string, 0, len(DemoOrderIDs)+4)
	ids = append(ids, DemoOrderIDs...)
	extra := 2 + m.rng.Intn(3) // 2~4 笔
	for len(ids) < len(DemoOrderIDs)+extra {
		oid := strconv.Itoa(1000 + m.rng.Intn(9000))
		if !slices.Contains(ids, oid) {
			ids = append(ids, oid)
		}
	}
	out := make([]OrderSummary, 0, len(ids))
	for _, oid := range ids {
		s := OrderSnapshot(oid)
		product := "未知商品"
		if len(s.Items) > 0 && s.Items[0].Name != "" {
			product = s.Items[0].Name
		}
		out = append(out, OrderSummary{
			OrderID: s.OrderID,
			Product: product,
			Status:  s.Status,
			Amount:  s.Amount,
		})
	}
	return out
}

// OwnsOrder 判断该订单是否属于指定用户。归属判断全系统唯一来源:fetch_order、submit_refund 与 create-refund 共用。
// 空 user_id 或空 order_id 一律拒绝,防止未注入身份时误放行。
func OwnsOrder(userID, orderID string) bool {
	uid := strings.TrimSpace(userID)
	oid := strings.TrimSpace(orderID)
	if uid == "" || oid == "" {
		return false
	}
	for _, o := range ListUserOrders(uid) {
		if o.OrderID == oid {
			return true
		}
	}
	return false
}
