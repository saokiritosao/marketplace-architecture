package infra

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gocql/gocql"
	"warehouse/internal/stock"
)

type DB struct {
	Session    *gocql.Session
	epoch      int64
	WriteError func()
}

func env(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

func connect(keyspace string) (*gocql.Session, error) {
	nodes := strings.Split(env("CASSANDRA_HOSTS", "cassandra-1,cassandra-2,cassandra-3"), ",")
	c := gocql.NewCluster(nodes...)
	c.Keyspace = keyspace
	c.ProtoVersion = 4
	c.Consistency = gocql.Quorum
	c.Timeout = 8 * time.Second
	c.ConnectTimeout = 5 * time.Second
	c.PoolConfig.HostSelectionPolicy = gocql.TokenAwareHostPolicy(gocql.DCAwareRoundRobinPolicy("dc1"))
	return c.CreateSession()
}

func OpenDB() (*DB, error) {
	s, err := connect("warehouse")
	if err != nil {
		return nil, err
	}
	db := &DB{Session: s}
	err = s.Query("SELECT epoch_us FROM stream_clock WHERE topic=?", Topic).Scan(&db.epoch)
	if err != nil {
		s.Close()
		return nil, err
	}
	return db, nil
}

func Migrate(ctx context.Context) error {
	s, err := connect("")
	if err != nil {
		return err
	}
	defer s.Close()
	first, err := os.ReadFile("migrations/001_initial.cql")
	if err != nil {
		return err
	}
	for _, stmt := range strings.Split(string(first), ";") {
		if strings.TrimSpace(stmt) == "" {
			continue
		}
		if err := s.Query(stmt).WithContext(ctx).Exec(); err != nil {
			return fmt.Errorf("001: %w", err)
		}
	}
	var name string
	err = s.Query("SELECT column_name FROM system_schema.columns WHERE keyspace_name=? AND table_name=? AND column_name=?",
		"warehouse", "processed_events", "supplier_id").Consistency(gocql.One).WithContext(ctx).Scan(&name)
	if errors.Is(err, gocql.ErrNotFound) {
		ddl, err := os.ReadFile("migrations/002_supplier.cql")
		if err != nil {
			return err
		}
		if err := s.Query(string(ddl)).WithContext(ctx).Exec(); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	return s.Query("INSERT INTO warehouse.stream_clock (topic,epoch_us) VALUES (?,?) IF NOT EXISTS", Topic, time.Now().UnixMicro()).WithContext(ctx).Exec()
}

func found[T any](row *T, err error) (*T, error) {
	if errors.Is(err, gocql.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

func (db *DB) Cell(ctx context.Context, k stock.Key) (*stock.Cell, error) {
	r := stock.Cell{Key: k}
	err := db.Session.Query("SELECT available_quantity,reserved_quantity,order_reserved,last_us FROM inventory_by_product_zone WHERE product_id=? AND zone_id=?", k.Product, k.Zone).
		WithContext(ctx).Scan(&r.Available, &r.Reserved, &r.Linked, &r.Last)
	return found(&r, err)
}

func (db *DB) Total(ctx context.Context, product string) (*stock.Total, error) {
	r := stock.Total{Product: product}
	err := db.Session.Query("SELECT total_available,total_reserved FROM inventory_by_product WHERE product_id=?", product).
		WithContext(ctx).Scan(&r.Available, &r.Reserved)
	return found(&r, err)
}

func (db *DB) Zone(ctx context.Context, zone string) (*stock.Zone, error) {
	r := stock.Zone{ID: zone}
	err := db.Session.Query("SELECT capacity,occupied FROM zones WHERE zone_id=?", zone).WithContext(ctx).Scan(&r.Capacity, &r.Occupied)
	return found(&r, err)
}

func (db *DB) Order(ctx context.Context, id string) (*stock.Order, error) {
	r := stock.Order{ID: id}
	var items string
	err := db.Session.Query("SELECT status,items,last_us FROM orders WHERE order_id=?", id).WithContext(ctx).Scan(&r.Status, &items, &r.Last)
	if err == nil {
		err = json.Unmarshal([]byte(items), &r.Items)
	}
	return found(&r, err)
}

func (db *DB) Done(ctx context.Context, id string) (*int64, error) {
	var offset int64
	err := db.Session.Query("SELECT source_offset FROM processed_events WHERE event_id=?", id).WithContext(ctx).Scan(&offset)
	return found(&offset, err)
}

func (db *DB) Pending(ctx context.Context, id string) (*stock.Plan, error) {
	var saved string
	err := db.Session.Query("SELECT payload FROM event_plans WHERE event_id=?", id).WithContext(ctx).Scan(&saved)
	var p stock.Plan
	if err == nil {
		err = json.Unmarshal([]byte(saved), &p)
	}
	return found(&p, err)
}

func (db *DB) failed(err error) error {
	if err != nil && db.WriteError != nil {
		db.WriteError()
	}
	return err
}

func (db *DB) Claim(ctx context.Context, id string, p *stock.Plan) (*stock.Plan, error) {
	b, err := json.Marshal(p)
	if err != nil {
		return nil, err
	}
	values := map[string]interface{}{}
	applied, err := db.Session.Query("INSERT INTO event_plans (event_id,source_offset,payload) VALUES (?,?,?) IF NOT EXISTS", id, p.Audit.Offset, string(b)).
		SerialConsistency(gocql.Serial).WithContext(ctx).MapScanCAS(values)
	if err != nil {
		return nil, db.failed(err)
	}
	if applied {
		return p, nil
	}
	stored, ok := values["payload"].(string)
	if !ok {
		return nil, fmt.Errorf("в сохранённом плане %s нет payload", id)
	}
	var winner stock.Plan
	if err := json.Unmarshal([]byte(stored), &winner); err != nil {
		return nil, err
	}
	return &winner, nil
}

func (db *DB) Project(ctx context.Context, id string, p *stock.Plan) error {
	a := p.Audit
	b := db.Session.NewBatch(gocql.LoggedBatch).WithContext(ctx).WithTimestamp(db.epoch + a.Offset)
	b.SetConsistency(gocql.Quorum)
	for _, c := range p.Cells {
		b.Query("INSERT INTO inventory_by_product_zone (product_id,zone_id,available_quantity,reserved_quantity,order_reserved,last_us) VALUES (?,?,?,?,?,?)",
			c.Product, c.Zone, c.Available, c.Reserved, c.Linked, c.Last)
		b.Query("INSERT INTO inventory_by_zone (zone_id,product_id,available_quantity,reserved_quantity) VALUES (?,?,?,?)",
			c.Zone, c.Product, c.Available, c.Reserved)
	}
	for _, t := range p.Totals {
		b.Query("INSERT INTO inventory_by_product (product_id,total_available,total_reserved) VALUES (?,?,?)", t.Product, t.Available, t.Reserved)
	}
	for _, z := range p.Zones {
		b.Query("UPDATE zones SET occupied=? WHERE zone_id=?", z.Occupied, z.ID)
	}
	if o := p.Order; o != nil {
		items, err := json.Marshal(o.Items)
		if err != nil {
			return err
		}
		b.Query("INSERT INTO orders (order_id,status,items,last_us) VALUES (?,?,?,?)", o.ID, o.Status, string(items), o.Last)
	}
	b.Query(`INSERT INTO processed_events (event_id,event_type,result,source_offset,source_partition,occurred_at,schema_version,product_id,zone_id,order_id,supplier_id)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)`, id, a.Type, a.Result, a.Offset, a.Partition, a.Time, a.Version, a.Product, a.Zone, a.OrderID, a.Supplier)
	return db.failed(db.Session.ExecuteBatch(b))
}
