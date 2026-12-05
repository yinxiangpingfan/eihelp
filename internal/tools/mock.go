package tools

import (
	"hash/fnv"
	"math/rand"
	"strconv"
	"time"
)

// mock 是演示用的"公司电商系统 / 物流系统":真实场景应调对方 API,这里按入参做种子随机生成,
// 同一个订单号 / 商品名每次查到同样的数据,演示可复现。不建表、不持久化。
type mock struct {
	rng  *rand.Rand
	seed uint64
}

func newMock(key string) *mock {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	seed := h.Sum64()
	return &mock{rng: rand.New(rand.NewSource(int64(seed))), seed: seed}
}

func (m *mock) pick(list []string) string { return list[m.rng.Intn(len(list))] }
func (m *mock) amount(min, max float64) float64 {
	return float64(m.rng.Intn(int((max-min)*10))+int(min*10)) / 10
}

var (
	orderStatuses = []string{"待发货", "已发货", "已签收", "已完成", "已取消"}
	productNames  = []string{"蓝牙耳机 Pro", "无线充电器", "机械键盘 87 键", "便携咖啡机", "羽绒冲锋衣", "智能台灯"}
	carriers      = []string{"顺丰速运", "中通快递", "圆通速递", "京东物流"}
	logiStatuses  = []string{"已揽收", "运输中", "派送中", "已签收"}
	cities        = []string{"深圳", "广州", "杭州", "上海", "南京", "武汉", "北京", "成都"}
	productAdjs   = []string{"经典款", "升级款", "青春版", "旗舰版"}
	colors        = []string{"黑色", "白色", "深蓝", "浅灰"}
)

func (m *mock) order(orderID string) OrderOutput {
	now := time.Now()
	created := now.Add(-time.Duration(m.rng.Intn(30*24)) * time.Hour)
	status := m.pick(orderStatuses)
	items := productNames[m.rng.Intn(len(productNames))]
	qty := 1 + m.rng.Intn(2)
	price := m.amount(29.9, 699)
	return OrderOutput{
		OrderID:   orderID,
		Status:    status,
		Amount:    float64(qty) * price,
		Items:     []OrderItem{{Name: items, Qty: qty, Price: price}},
		CreatedAt: created.Format(time.DateTime),
		PaidAt:    created.Add(5 * time.Minute).Format(time.DateTime),
	}
}

// carrierPrefix 让运单号前缀和快递公司对得上(顺丰 SF / 中通 ZT / 圆通 YT / 京东 JD),免得模型替 mock 数据的不一致操心。
var carrierPrefix = map[string]string{"顺丰速运": "SF", "中通快递": "ZT", "圆通速递": "YT", "京东物流": "JD"}

func (m *mock) logistics(orderID string) LogisticsOutput {
	now := time.Now()
	carrier := m.pick(carriers)
	status := m.pick(logiStatuses)
	nodes := []LogisticsNode{}
	// 时间线:从发货到现在,2~4 个节点
	n := 2 + m.rng.Intn(3)
	origin, cur := m.pick(cities), m.pick(cities)
	for i := 0; i < n; i++ {
		at := now.Add(-time.Duration(n-i) * 12 * time.Hour)
		where := origin
		if i > 0 {
			where = m.pick(cities)
		}
		desc := "快件已到达 " + where + "转运中心"
		if i == 0 {
			desc = "商家已发货,快递员已揽收(" + carrier + ")"
		}
		if i == n-1 {
			where = cur
			switch status {
			case "已签收":
				desc = "已签收,签收人:本人或代收点"
			case "派送中":
				desc = "快递员正在派送,请保持电话畅通"
			default:
				desc = "快件已到达 " + where + ",正在发往目的地"
			}
		}
		nodes = append(nodes, LogisticsNode{Time: at.Format(time.DateTime), Location: where, Description: desc})
	}
	return LogisticsOutput{
		OrderID:       orderID,
		Carrier:       carrier,
		TrackingNo:    carrierPrefix[carrier] + strconv.FormatUint(m.seed%1e12, 10),
		Status:        status,
		CurrentCity:   cur,
		EstimatedTime: now.Add(time.Duration(m.rng.Intn(72)) * time.Hour).Format("2006-01-02 15:04"),
		Nodes:         nodes,
	}
}

func (m *mock) product(name string) ProductOutput {
	price := m.amount(19.9, 1299)
	return ProductOutput{
		Name:     m.pick(productAdjs) + " " + name,
		Price:    price,
		Stock:    m.rng.Intn(500),
		Variants: []string{"颜色:" + m.pick(colors), "规格:标准装"},
		Rating:   m.amount(3.5, 5.0),
		Sales30d: m.rng.Intn(20000),
	}
}

// 输出结构体:字段名直接成为回灌给模型的 JSON 键,中文值便于模型组织回答。

type OrderItem struct {
	Name  string  `json:"name"`
	Qty   int     `json:"qty"`
	Price float64 `json:"price"`
}

type OrderOutput struct {
	OrderID   string      `json:"order_id"`
	Status    string      `json:"status"`
	Amount    float64     `json:"amount"`
	Items     []OrderItem `json:"items"`
	CreatedAt string      `json:"created_at"`
	PaidAt    string      `json:"paid_at"`
}

type LogisticsNode struct {
	Time        string `json:"time"`
	Location    string `json:"location"`
	Description string `json:"description"`
}

type LogisticsOutput struct {
	OrderID       string          `json:"order_id"`
	Carrier       string          `json:"carrier"`
	TrackingNo    string          `json:"tracking_no"`
	Status        string          `json:"status"`
	CurrentCity   string          `json:"current_city"`
	EstimatedTime string          `json:"estimated_delivery_time"`
	Nodes         []LogisticsNode `json:"timeline"`
}

type ProductOutput struct {
	Name     string   `json:"name"`
	Price    float64  `json:"price"`
	Stock    int      `json:"stock"`
	Variants []string `json:"variants"`
	Rating   float64  `json:"rating"`
	Sales30d int      `json:"sales_last_30d"`
}
