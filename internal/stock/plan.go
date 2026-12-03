package stock

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
)

const maxLines = 12

func nameOK(s string) bool { return strings.TrimSpace(s) != "" && len(s) <= 64 }
func keyOK(k Key) bool     { return nameOK(k.Product) && nameOK(k.Zone) }

type delta struct{ available, reserved, linked int64 }

func sortedKeys[V any](rows map[Key]V) []Key {
	keys := make([]Key, 0, len(rows))
	for k := range rows {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].Product == keys[j].Product {
			return keys[i].Zone < keys[j].Zone
		}
		return keys[i].Product < keys[j].Product
	})
	return keys
}

func sortedNames[V any](rows map[string]V) []string {
	names := make([]string, 0, len(rows))
	for name := range rows {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// Решаем, какие ячейки затрагивает операция. Все проверки идут до записи в БД.
func changes(e Event, old *Order) (map[Key]delta, *Order, error) {
	rows := make(map[Key]delta)
	lines := make(map[Key]int64)
	if old != nil {
		for _, item := range old.Items {
			lines[item.Key] = item.Quantity
		}
	}
	status := "CREATED"
	switch e.Type {
	case Created:
		if old != nil {
			return nil, nil, invalid("заказ %s уже существует", e.OrderID)
		}
		if len(e.Items) == 0 || len(e.Items) > maxLines {
			return nil, nil, invalid("ожидалось от 1 до %d позиций", maxLines)
		}
		for _, i := range e.Items {
			if !keyOK(i.Key) || i.Quantity <= 0 || i.Quantity > math.MaxInt32 {
				return nil, nil, invalid("недопустимая позиция заказа")
			}
			lines[i.Key] += i.Quantity
		}
		for key, n := range lines {
			rows[key] = delta{-n, n, n}
		}
	case Completed:
		if old == nil || old.Status != "CREATED" {
			return nil, nil, invalid("нет открытого заказа %s", e.OrderID)
		}
		status = "COMPLETED"
		for key, n := range lines {
			rows[key] = delta{0, -n, -n}
		}
	default:
		if !keyOK(e.Key) {
			return nil, nil, invalid("нужны product_id и zone_id")
		}
		if e.OrderID != "" && (e.Type != Reserved && e.Type != Released || old == nil || old.Status != "CREATED") {
			return nil, nil, invalid("операция не применима к заказу %s", e.OrderID)
		}
		if e.Type == Counted {
			if e.Count == nil || *e.Count < 0 {
				return nil, nil, invalid("counted_quantity должно быть неотрицательным")
			}
			rows[e.Key] = delta{}
			break
		}
		if e.Quantity == nil {
			return nil, nil, invalid("отсутствует quantity")
		}
		n := int64(*e.Quantity)
		if n <= 0 {
			return nil, nil, invalid("quantity=%d, требуется положительное число", n)
		}
		switch e.Type {
		case Received:
			rows[e.Key] = delta{available: n}
		case Shipped:
			rows[e.Key] = delta{available: -n}
		case Moved:
			if !nameOK(e.To) || e.To == e.Zone {
				return nil, nil, invalid("нужна другая зона назначения")
			}
			rows[e.Key] = delta{available: -n}
			rows[Key{e.Product, e.To}] = delta{available: n}
		case Reserved, Released:
			if e.Type == Released {
				n = -n
			}
			d := delta{available: -n, reserved: n}
			if old != nil {
				d.linked = n
				lines[e.Key] += n
			}
			rows[e.Key] = d
		default:
			return nil, nil, invalid("неизвестный event_type %q", e.Type)
		}
	}

	if e.OrderID == "" {
		return rows, nil, nil
	}
	order := &Order{ID: e.OrderID, Status: status, Items: []Item{}}
	for _, key := range sortedKeys(lines) {
		n := lines[key]
		if n != 0 {
			order.Items = append(order.Items, Item{Key: key, Quantity: n})
		}
	}
	return rows, order, nil
}

func MakePlan(ctx context.Context, db State, e Event, audit Audit) (*Plan, error) {
	when, err := time.Parse(time.RFC3339Nano, e.Time)
	if err != nil {
		return nil, invalid("timestamp должен быть в RFC3339 с часовым поясом")
	}
	stamp := when.UnixMicro()
	if e.Supplier != nil && !nameOK(*e.Supplier) {
		return nil, invalid("пустой или слишком длинный supplier_id")
	}
	var old *Order
	if e.OrderID != "" || e.Type == Created || e.Type == Completed {
		if !nameOK(e.OrderID) {
			return nil, invalid("нужен order_id")
		}
		old, err = db.Order(ctx, e.OrderID)
		if err != nil {
			return nil, err
		}
	}
	audit.Result = "stale"
	if old != nil && old.Last >= stamp {
		return &Plan{Audit: audit}, nil
	}
	rows, order, err := changes(e, old)
	if err != nil {
		return nil, err
	}
	if order != nil {
		order.Last = stamp
	}
	p := &Plan{Order: order}
	productChanges := make(map[string]delta)
	zoneChanges := make(map[string]int64)
	keys := sortedKeys(rows)
	cells := make(map[Key]Cell, len(keys))
	for _, k := range keys {
		cell, err := db.Cell(ctx, k)
		if err != nil {
			return nil, err
		}
		if cell != nil && cell.Last >= stamp {
			return &Plan{Audit: audit}, nil
		}
		if cell == nil {
			cells[k] = Cell{Key: k}
		} else {
			cells[k] = *cell
		}
	}
	if order != nil {
		if len(order.Items) > maxLines {
			return nil, invalid("слишком много позиций в заказе")
		}
		for _, item := range order.Items {
			if item.Quantity < 0 {
				return nil, invalid("резерв заказа меньше снимаемого количества")
			}
		}
	}
	for _, k := range keys {
		cell, d := cells[k], rows[k]
		if e.Type == Counted {
			d.available = int64(*e.Count) - cell.Available
		}
		cell.Available += d.available
		cell.Reserved += d.reserved
		cell.Linked += d.linked
		if cell.Available < 0 || cell.Linked < 0 || cell.Reserved < cell.Linked {
			return nil, invalid("не хватает остатка или резерва в %v", k)
		}
		cell.Last = stamp
		p.Cells = append(p.Cells, cell)
		sum := productChanges[k.Product]
		sum.available += d.available
		sum.reserved += d.reserved
		productChanges[k.Product] = sum
		zoneChanges[k.Zone] += d.available + d.reserved
	}
	for _, sku := range sortedNames(productChanges) {
		old, err := db.Total(ctx, sku)
		if err != nil {
			return nil, err
		}
		total := Total{Product: sku}
		if old != nil {
			total = *old
		}
		total.Available += productChanges[sku].available
		total.Reserved += productChanges[sku].reserved
		p.Totals = append(p.Totals, total)
	}
	for _, z := range sortedNames(zoneChanges) {
		row, err := db.Zone(ctx, z)
		if err != nil {
			return nil, err
		}
		if row == nil {
			return nil, invalid("неизвестная зона %s", z)
		}
		zone := *row
		zone.Occupied += zoneChanges[z]
		if zone.Occupied < 0 || zone.Occupied > zone.Capacity {
			return nil, invalid("превышена вместимость зоны %s", z)
		}
		if zoneChanges[z] != 0 {
			p.Zones = append(p.Zones, zone)
		}
	}
	audit.Result = "applied"
	p.Audit = audit
	return p, nil
}
