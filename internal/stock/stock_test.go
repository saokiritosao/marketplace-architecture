package stock

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"
)

type memory struct {
	cells          map[Key]Cell
	totals         map[string]Total
	zones          map[string]Zone
	orders         map[string]Order
	plans          map[string]*Plan
	markers        map[string]int64
	mirror         map[Key]Cell
	failAfterAudit bool
}

func newMemory() *memory {
	return &memory{cells: map[Key]Cell{}, totals: map[string]Total{}, zones: map[string]Zone{
		"A": {ID: "A", Capacity: 1000}, "B": {ID: "B", Capacity: 1000}},
		orders: map[string]Order{}, plans: map[string]*Plan{}, markers: map[string]int64{}, mirror: map[Key]Cell{}}
}

func (m *memory) Cell(_ context.Context, k Key) (*Cell, error) {
	v, ok := m.cells[k]
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (m *memory) Zone(_ context.Context, k string) (*Zone, error) {
	v, ok := m.zones[k]
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (m *memory) Total(_ context.Context, k string) (*Total, error) {
	v, ok := m.totals[k]
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (m *memory) Order(_ context.Context, k string) (*Order, error) {
	v, ok := m.orders[k]
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (m *memory) Pending(_ context.Context, id string) (*Plan, error) { return m.plans[id], nil }
func (m *memory) Done(_ context.Context, id string) (*int64, error) {
	v, ok := m.markers[id]
	if !ok {
		return nil, nil
	}
	return &v, nil
}
func (m *memory) Claim(_ context.Context, id string, p *Plan) (*Plan, error) {
	if v := m.plans[id]; v != nil {
		return v, nil
	}
	m.plans[id] = p
	return p, nil
}
func (m *memory) Project(_ context.Context, id string, p *Plan) error {
	m.markers[id] = p.Audit.Offset
	for _, c := range p.Cells {
		m.cells[c.Key] = c
	}
	if m.failAfterAudit {
		return errors.New("timeout after partial projection")
	}
	for _, c := range p.Cells {
		m.mirror[c.Key] = c
	}
	for _, z := range p.Zones {
		m.zones[z.ID] = z
	}
	for _, v := range p.Totals {
		m.totals[v.Product] = v
	}
	if p.Order != nil {
		m.orders[p.Order.ID] = *p.Order
	}
	return nil
}

type fixture struct {
	t      *testing.T
	m      *memory
	offset int64
}

func fixtureFor(t *testing.T) *fixture { return &fixture{t: t, m: newMemory()} }
func (f *fixture) event(kind string, n int32) Event {
	return Event{Type: kind, ID: NewID(), Time: time.Unix(100+f.offset, 0).UTC().Format(time.RFC3339),
		Key: Key{"P", "A"}, Quantity: &n}
}
func (f *fixture) send(e Event) string {
	f.t.Helper()
	f.offset++
	r, err := Apply(context.Background(), f.m, e, 1, 0, f.offset)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}
func (f *fixture) reject(e Event) {
	f.t.Helper()
	f.offset++
	_, err := Apply(context.Background(), f.m, e, 1, 0, f.offset)
	if !errors.Is(err, ErrInvalid) {
		f.t.Fatalf("ожидалась ошибка данных, получено %v", err)
	}
}
func (f *fixture) check(k Key, a, r int64) {
	f.t.Helper()
	cell := f.m.cells[k]
	if cell.Available != a || cell.Reserved != r || f.m.mirror[k] != cell {
		f.t.Fatalf("%v: %+v, ожидалось %d/%d", k, cell, a, r)
	}
}

func TestWarehouseCycle(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 100))
	f.send(f.event(Reserved, 30))
	e := f.event(Moved, 20)
	e.To = "B"
	f.send(e)
	f.send(f.event(Shipped, 10))
	f.check(Key{"P", "A"}, 40, 30)
	f.check(Key{"P", "B"}, 20, 0)
	o := f.event(Created, 0)
	o.OrderID = "42"
	o.Items = []Item{{Key{"P", "A"}, 15}}
	f.send(o)
	f.check(Key{"P", "A"}, 25, 45)
	end := f.event(Completed, 0)
	end.OrderID = "42"
	f.send(end)
	f.check(Key{"P", "A"}, 25, 30)
	if f.m.orders["42"].Status != "COMPLETED" || f.m.totals["P"].Available != 45 || f.m.zones["A"].Occupied != 55 {
		t.Fatal(f.m)
	}
}

func TestCountAndRelease(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 10))
	f.send(f.event(Reserved, 4))
	e := f.event(Counted, 0)
	zero := int32(0)
	e.Count = &zero
	f.send(e)
	f.check(Key{"P", "A"}, 0, 4)
	f.send(f.event(Released, 2))
	f.check(Key{"P", "A"}, 2, 2)
	if f.m.zones["A"].Occupied != 4 {
		t.Fatal(f.m.zones)
	}
}

func TestOrderAcrossProducts(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 20))
	q := f.event(Received, 10)
	q.Key = Key{"Q", "B"}
	f.send(q)
	o := f.event(Created, 0)
	o.OrderID = "42"
	o.Items = []Item{{Key{"P", "A"}, 3}, {Key{"P", "A"}, 3}, {q.Key, 4}}
	f.send(o)
	f.check(Key{"P", "A"}, 14, 6)
	f.check(q.Key, 6, 4)
	end := f.event(Completed, 0)
	end.OrderID = "42"
	f.send(end)
	f.check(Key{"P", "A"}, 14, 0)
	f.check(q.Key, 6, 0)
}

func TestOrderOwnsItsReserve(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 20))
	for _, id := range []string{"x", "y"} {
		o := f.event(Created, 0)
		o.OrderID = id
		o.Items = []Item{{Key{"P", "A"}, 5}}
		f.send(o)
	}
	f.reject(f.event(Released, 1))
	e := f.event(Released, 6)
	e.OrderID = "x"
	f.reject(e)
	e = f.event(Reserved, 2)
	e.OrderID = "x"
	f.send(e)
	e = f.event(Released, 3)
	e.OrderID = "x"
	f.send(e)
	end := f.event(Completed, 0)
	end.OrderID = "x"
	f.send(end)
	f.check(Key{"P", "A"}, 11, 5)
}

func TestInvalidOrderIsAtomic(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 10))
	o := f.event(Created, 0)
	o.OrderID = "x"
	o.Items = []Item{{Key{"P", "A"}, 4}, {Key{"X", "B"}, 7}}
	f.reject(o)
	f.check(Key{"P", "A"}, 10, 0)
	if len(f.m.orders) != 0 || len(f.m.plans) != 1 {
		t.Fatal("частичный заказ")
	}
}

func TestCapacityAndUnknownZone(t *testing.T) {
	f := fixtureFor(t)
	f.reject(f.event(Received, 1001))
	e := f.event(Received, 1)
	e.Zone = "X"
	f.reject(e)
	f.send(f.event(Received, 10))
	e = f.event(Received, 1000)
	e.Zone = "B"
	f.send(e)
	e = f.event(Moved, 1)
	e.To = "B"
	f.reject(e)
	f.check(Key{"P", "A"}, 10, 0)
	f.check(Key{"P", "B"}, 1000, 0)
}

func TestInvalidInputs(t *testing.T) {
	f := fixtureFor(t)
	for _, change := range []func(*Event){
		func(e *Event) { e.ID = "bad" }, func(e *Event) { e.Time = "2026-04-01 12:00" },
		func(e *Event) { e.Type = "other" }, func(e *Event) { e.Product = " " },
		func(e *Event) { e.Quantity = nil }, func(e *Event) { e.Type = Counted },
		func(e *Event) { e.Type = Moved; e.To = e.Zone },
	} {
		e := f.event(Received, 1)
		change(&e)
		f.reject(e)
	}
	f.reject(f.event(Shipped, -5))
}

func TestDuplicateAndEqualTime(t *testing.T) {
	f := fixtureFor(t)
	e := f.event(Received, 50)
	f.send(e)
	if r := f.send(e); r != "duplicate" {
		t.Fatal(r)
	}
	e.ID = NewID()
	if r := f.send(e); r != "stale" {
		t.Fatal(r)
	}
	f.check(Key{"P", "A"}, 50, 0)
}

func TestOldMoveSkipsBothZones(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 20))
	dest := f.event(Received, 10)
	dest.Zone = "B"
	dest.Time = "2030-01-01T00:00:00Z"
	f.send(dest)
	e := f.event(Moved, 3)
	e.To = "B"
	if r := f.send(e); r != "stale" {
		t.Fatal(r)
	}
	f.check(Key{"P", "A"}, 20, 0)
	f.check(Key{"P", "B"}, 10, 0)
}

func TestReplayAfterVisibleMarker(t *testing.T) {
	f := fixtureFor(t)
	e := f.event(Received, 50)
	f.m.failAfterAudit = true
	_, err := Apply(context.Background(), f.m, e, 1, 0, 7)
	if err == nil || f.m.markers[e.ID] != 7 || len(f.m.mirror) != 0 {
		t.Fatal("не воспроизведён обрыв batch")
	}
	f.m.failAfterAudit = false
	_, err = Apply(context.Background(), f.m, e, 1, 0, 7)
	if err != nil {
		t.Fatal(err)
	}
	f.check(e.Key, 50, 0)
	if f.m.totals["P"].Available != 50 || f.m.zones["A"].Occupied != 50 {
		t.Fatal("повтор не восстановил проекции")
	}
}

func TestDeterministicPlan(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 50))
	e := f.event(Moved, 7)
	e.To = "B"
	first, err := MakePlan(context.Background(), f.m, e, Audit{})
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20; i++ {
		p, err := MakePlan(context.Background(), f.m, e, Audit{})
		if err != nil || !reflect.DeepEqual(first, p) {
			t.Fatal("результат зависит от порядка обхода map")
		}
	}
}

func TestLateReceiptKeepsShippedBalance(t *testing.T) {
	f := fixtureFor(t)
	first := f.event(Received, 100)
	first.Time = "2026-04-01T12:00:00Z"
	f.send(first)
	shipment := f.event(Shipped, 20)
	shipment.Time = "2026-04-01T12:05:00Z"
	f.send(shipment)
	late := f.event(Received, 50)
	late.Time = "2026-04-01T15:02:00+03:00"
	if r := f.send(late); r != "stale" {
		t.Fatal(r)
	}
	f.check(first.Key, 80, 0)
}

func TestStaleOrderReleaseSkipsQuantityCheck(t *testing.T) {
	f := fixtureFor(t)
	f.send(f.event(Received, 10))
	o := f.event(Created, 0)
	o.OrderID = "x"
	o.Items = []Item{{Key{"P", "A"}, 2}}
	f.send(o)
	newer := f.event(Received, 1)
	newer.Time = "2030-01-01T00:00:00Z"
	f.send(newer)
	old := f.event(Released, 4)
	old.OrderID = "x"
	if result := f.send(old); result != "stale" {
		t.Fatal(result)
	}
	f.check(old.Key, 9, 2)
}
