package tools

import "testing"

func TestListUserOrdersDeterministicAndDemoIncluded(t *testing.T) {
	a := ListUserOrders("u_ch06")
	b := ListUserOrders("u_ch06")
	if len(a) < 4 || len(a) > 6 {
		t.Fatalf("expected 4..6 orders, got %d", len(a))
	}
	if len(a) != len(b) {
		t.Fatalf("non-deterministic length: %d vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("order[%d] mismatch: %+v vs %+v", i, a[i], b[i])
		}
		if a[i].Product == "" || a[i].Status == "" || a[i].Amount <= 0 {
			t.Fatalf("order[%d] missing fields: %+v", i, a[i])
		}
	}
	if a[0].OrderID != "1001" || a[1].OrderID != "2002" {
		t.Fatalf("expected demo orders 1001/2002 first, got %q/%q", a[0].OrderID, a[1].OrderID)
	}
	if got := ListUserOrders(""); len(got) != 0 {
		t.Fatalf("empty user_id should return empty orders, got %v", got)
	}
}

func TestOwnsOrder(t *testing.T) {
	if !OwnsOrder("u_ch06", "1001") || !OwnsOrder("u_ch06", "2002") {
		t.Fatalf("expected user to own demo orders 1001 and 2002")
	}
	if OwnsOrder("", "1001") || OwnsOrder("u_ch06", "") {
		t.Fatalf("empty user_id or order_id must be rejected")
	}
	// 找一个不在该用户名下的订单号,应拒绝
	orders := ListUserOrders("u_ch06")
	owned := map[string]bool{}
	for _, o := range orders {
		owned[o.OrderID] = true
	}
	unowned := "9999"
	if owned[unowned] {
		unowned = "9998"
	}
	if OwnsOrder("u_ch06", unowned) {
		t.Fatalf("expected unowned order %s to be rejected", unowned)
	}
}
