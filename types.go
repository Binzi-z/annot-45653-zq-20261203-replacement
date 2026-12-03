// Package shuttle implements an in-memory reservation service for commuter
// shuttles. A trip runs along a fixed sequence of stops; the legs between two
// adjacent stops each carry an independent capacity. Orders may be split into
// several parts that board at different stops, but an order is all-or-nothing:
// either every part gets its seats or none of them do.
package shuttle

import (
	"errors"
)

// OrderState is the lifecycle state of an order.
type OrderState int

const (
	OrderConfirmed OrderState = iota
	OrderCancelled
	// OrderRebooked means the future parts of the order were transferred to
	// another trip; the settled parts on the original trip are retained.
	OrderRebooked
)

func (s OrderState) String() string {
	switch s {
	case OrderConfirmed:
		return "confirmed"
	case OrderCancelled:
		return "cancelled"
	case OrderRebooked:
		return "rebooked"
	default:
		return "unknown"
	}
}

// Part is one slice of a group request: people passengers boarding at FromIdx
// and alighting at ToIdx. Half-open interval [FromIdx, ToIdx) over the trip's
// segments, so an alighting and a boarding group at the same stop never share
// a segment.
type Part struct {
	FromIdx int
	ToIdx   int
	People  int
}

// OrderPart records one held slice, including the stop names for callers.
type OrderPart struct {
	From    string
	To      string
	FromIdx int
	ToIdx   int
	People  int
}

// Order is one atomic reservation (possibly made of several parts).
type Order struct {
	ID     string
	TripID string
	Parts  []OrderPart
	State  OrderState
	// RebookedTo is the order id on the destination trip after a transfer.
	RebookedTo string
	// RebookedFrom is the original order id on a rebooked order.
	RebookedFrom string
}

// CapacityError reports the first (lowest-indexed) segment that did not have
// enough room, together with the remaining capacity observed on the same
// version of the trip. No reservation is applied when this is returned.
type CapacityError struct {
	TripID       string
	SegmentIndex int
	FromStop     string
	ToStop       string
	Remaining    int
	Demand       int
	Capacity     int
	Version      int64
}

func (e *CapacityError) Error() string {
	return "shuttle: insufficient capacity on segment " + e.FromStop + "->" +
		e.ToStop + ": need " + itoa(e.Demand) + " more, remaining " + itoa(e.Remaining) +
		" (version " + itoa64(e.Version) + ")"
}

// ErrConflict is returned when the caller-supplied version does not match the
// current trip version.
var ErrConflict = errors.New("shuttle: version conflict")

// ErrNotFound is returned for unknown trips or orders.
var ErrNotFound = errors.New("shuttle: not found")

// ErrInvalid is returned for malformed requests (bad indices, zero people...).
var ErrInvalid = errors.New("shuttle: invalid request")

// ErrSettled is returned when a mutation would touch a segment the trip has
// already driven through.
var ErrSettled = errors.New("shuttle: segment already settled")

// ErrImmutable is returned when a mutating operation targets an order that
// can no longer be changed (cancelled, or fully rebooked away).
var ErrImmutable = errors.New("shuttle: order is immutable")

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func itoa64(n int64) string { return itoa(int(n)) }
