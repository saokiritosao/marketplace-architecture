package stock

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

const (
	Received  = "PRODUCT_RECEIVED"
	Shipped   = "PRODUCT_SHIPPED"
	Moved     = "PRODUCT_MOVED"
	Reserved  = "PRODUCT_RESERVED"
	Released  = "PRODUCT_RELEASED"
	Counted   = "INVENTORY_COUNTED"
	Created   = "ORDER_CREATED"
	Completed = "ORDER_COMPLETED"
)

var Kinds = []string{Received, Shipped, Moved, Reserved, Released, Counted, Created, Completed}
var ErrInvalid = errors.New("некорректное событие")

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func validID(s string) bool {
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	_, err := hex.DecodeString(strings.ReplaceAll(s, "-", ""))
	return err == nil && strings.Count(s, "-") == 4
}

type Key struct {
	Product string `json:"product_id"`
	Zone    string `json:"zone_id"`
}

type Item struct {
	Key
	Quantity int64 `json:"quantity"`
}

type Event struct {
	ID   string `json:"event_id"`
	Type string `json:"event_type"`
	Time string `json:"timestamp"`
	Key
	To       string  `json:"to_zone_id,omitempty"`
	OrderID  string  `json:"order_id,omitempty"`
	Quantity *int32  `json:"quantity,omitempty"`
	Count    *int32  `json:"counted_quantity,omitempty"`
	Items    []Item  `json:"items,omitempty"`
	Supplier *string `json:"supplier_id,omitempty"`
}

type Cell struct {
	Key
	Available int64 `json:"available_quantity"`
	Reserved  int64 `json:"reserved_quantity"`
	Linked    int64 `json:"order_reserved"`
	Last      int64 `json:"last_us"`
}

type Total struct {
	Product   string `json:"product_id"`
	Available int64  `json:"total_available"`
	Reserved  int64  `json:"total_reserved"`
}

type Zone struct {
	ID       string `json:"zone_id"`
	Capacity int64  `json:"capacity,omitempty"`
	Occupied int64  `json:"occupied"`
}

type Order struct {
	ID     string `json:"order_id"`
	Status string `json:"status"`
	Items  []Item `json:"items"`
	Last   int64  `json:"last_us"`
}

type Audit struct {
	Type      string  `json:"event_type"`
	Time      string  `json:"occurred_at"`
	Partition int     `json:"source_partition"`
	Offset    int64   `json:"source_offset"`
	Version   int     `json:"schema_version"`
	Product   string  `json:"product_id"`
	Zone      string  `json:"zone_id"`
	OrderID   string  `json:"order_id"`
	Supplier  *string `json:"supplier_id"`
	Result    string  `json:"result"`
}

type Plan struct {
	Cells  []Cell  `json:"cells"`
	Totals []Total `json:"totals"`
	Zones  []Zone  `json:"zones"`
	Order  *Order  `json:"order"`
	Audit  Audit   `json:"audit"`
}

type State interface {
	Cell(context.Context, Key) (*Cell, error)
	Total(context.Context, string) (*Total, error)
	Zone(context.Context, string) (*Zone, error)
	Order(context.Context, string) (*Order, error)
}

type Store interface {
	State
	Done(context.Context, string) (*int64, error)
	Pending(context.Context, string) (*Plan, error)
	Claim(context.Context, string, *Plan) (*Plan, error)
	Project(context.Context, string, *Plan) error
}
