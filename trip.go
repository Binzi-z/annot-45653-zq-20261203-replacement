package shuttle

import "sort"

// waitEntry is a booking that could not be satisfied and is queued for the
// next capacity-releasing mutation.
type waitEntry struct {
	orderID string
	parts   []Part
}

// Trip holds one scheduled service along a route. Occupancy is kept as a
// per-segment ledger so a mutation only touches the segments its parts span.
type Trip struct {
	ID        string
	RouteID   string
	VehicleID string
	Stops     []string

	// cap[i] is the vehicle capacity on segment i (stops[i] -> stops[i+1]).
	cap []int
	// ledger[i] maps order id to seats held on segment i.
	ledger []map[string]int

	// advanced is the number of segments already driven through. Segments
	// with index < advanced are settled and immutable.
	advanced int
	// segCount is the current (possibly truncated) number of segments.
	segCount int

	version int64

	// waitlist is FIFO; order ids are unique within it.
	waitlist []waitEntry

	// accesses counts ledger/capacity cell touches since the last reset. The
	// service resets it at the start of every public mutation/query so a
	// result reports how many segment cells that call actually visited.
	accesses int64
}

func newTrip(id, routeID, vehicleID string, stops []string, caps []int) (*Trip, error) {
	if len(stops) < 2 {
		return nil, ErrInvalid
	}
	if len(caps) != len(stops)-1 {
		return nil, ErrInvalid
	}
	for _, c := range caps {
		if c <= 0 {
			return nil, ErrInvalid
		}
	}
	t := &Trip{
		ID:        id,
		RouteID:   routeID,
		VehicleID: vehicleID,
		Stops:     append([]string(nil), stops...),
		cap:       append([]int(nil), caps...),
		ledger:    make([]map[string]int, len(caps)),
		segCount:  len(caps),
		version:   1,
	}
	for i := range t.ledger {
		t.ledger[i] = map[string]int{}
	}
	return t, nil
}

// SegmentCount is the number of segments currently served (after truncation).
func (t *Trip) SegmentCount() int { return t.segCount }

// Version returns the current optimistic-concurrency version.
func (t *Trip) Version() int64 { return t.version }

// Advanced is the number of segments the trip has already driven.
func (t *Trip) Advanced() int { return t.advanced }

// Accesses returns the segment-cell touches recorded since the last reset.
func (t *Trip) Accesses() int64 { return t.accesses }

func (t *Trip) resetAccesses() { t.accesses = 0 }

func (t *Trip) touch(segment int) { t.accesses++ }

// StopIdx resolves a stop name, or -1.
func (t *Trip) StopIdx(name string) int {
	for i, s := range t.Stops {
		if s == name {
			return i
		}
	}
	return -1
}

func (t *Trip) segmentName(i int) string {
	return t.Stops[i] + "->" + t.Stops[i+1]
}

// validateParts checks shape and that no part touches a settled segment or
// reaches beyond the currently served route.
func (t *Trip) validateParts(parts []Part) error {
	if len(parts) == 0 {
		return ErrInvalid
	}
	for _, p := range parts {
		if p.People <= 0 || p.FromIdx < 0 || p.ToIdx <= p.FromIdx {
			return ErrInvalid
		}
		if p.ToIdx > t.segCount {
			return ErrInvalid
		}
		if p.FromIdx < t.advanced {
			return ErrSettled
		}
	}
	return nil
}

// segmentDemand aggregates how many seats the parts need per segment and
// records every touched cell. Returns the touched index range [lo, hi).
func (t *Trip) segmentDemand(parts []Part) (demand map[int]int, lo, hi int) {
	demand = map[int]int{}
	lo, hi = t.segCount, 0
	for _, p := range parts {
		if p.FromIdx < lo {
			lo = p.FromIdx
		}
		if p.ToIdx > hi {
			hi = p.ToIdx
		}
		for i := p.FromIdx; i < p.ToIdx; i++ {
			t.touch(i)
			demand[i] += p.People
		}
	}
	return demand, lo, hi
}

func (t *Trip) used(segment int) int {
	t.touch(segment)
	used := 0
	for _, n := range t.ledger[segment] {
		used += n
	}
	return used
}

// checkCapacity walks only the segments the parts span, from the lowest index
// so the returned failing segment is provably the earliest one.
func (t *Trip) checkCapacity(parts []Part) *CapacityError {
	demand, lo, hi := t.segmentDemand(parts)
	for i := lo; i < hi; i++ {
		need := demand[i]
		if need == 0 {
			continue
		}
		used := t.used(i)
		if used+need > t.cap[i] {
			return &CapacityError{
				TripID:       t.ID,
				SegmentIndex: i,
				FromStop:     t.Stops[i],
				ToStop:       t.Stops[i+1],
				Remaining:    t.cap[i] - used,
				Demand:       need,
				Capacity:     t.cap[i],
				Version:      t.version,
			}
		}
	}
	return nil
}

// applyParts adds (delta > 0) or removes (delta < 0) seats on every spanned
// segment. Cells for zero/removed entries are kept empty, never negative.
func (t *Trip) applyParts(orderID string, parts []Part, delta int) {
	for _, p := range parts {
		for i := p.FromIdx; i < p.ToIdx; i++ {
			t.touch(i)
			cur := t.ledger[i][orderID]
			if delta > 0 {
				t.ledger[i][orderID] = cur + p.People
			} else {
				next := cur - p.People
				if next < 0 {
					next = 0
				}
				if next == 0 {
					delete(t.ledger[i], orderID)
				} else {
					t.ledger[i][orderID] = next
				}
			}
		}
	}
}

// orderOnSegment reports seats held by one order on one segment.
func (t *Trip) orderOnSegment(orderID string, segment int) int {
	t.touch(segment)
	return t.ledger[segment][orderID]
}

// processWaitlist is the deterministic候补 routine. Entries are visited in
// FIFO order; each is confirmed as soon as all of its parts fit as one atomic
// unit, kept queued (in place) if not, and expired if its boarding stop has
// already been passed or its route was truncated away. Returns the order ids
// confirmed and expired, in queue order.
func (t *Trip) processWaitlist() (confirmed, expired []string) {
	kept := t.waitlist[:0]
	for _, e := range t.waitlist {
		minFrom, maxTo := t.segCount, 0
		for _, p := range e.parts {
			if p.FromIdx < minFrom {
				minFrom = p.FromIdx
			}
			if p.ToIdx > maxTo {
				maxTo = p.ToIdx
			}
		}
		// Touches the cells the entry spans; expiry checks are part of the
		// real work the waitlist scan performs.
		if minFrom < t.advanced || maxTo > t.segCount {
			for _, p := range e.parts {
				for i := p.FromIdx; i < p.ToIdx && i < t.segCount; i++ {
					t.touch(i)
				}
			}
			expired = append(expired, e.orderID)
			continue
		}
		if cerr := t.checkCapacity(e.parts); cerr != nil {
			kept = append(kept, e)
			continue
		}
		t.applyParts(e.orderID, e.parts, +1)
		confirmed = append(confirmed, e.orderID)
	}
	t.waitlist = kept
	return confirmed, expired
}

// ordersOnSegments returns the sorted order ids holding any seat on segments
// [lo, hi). Used by truncation to update only the affected orders.
func (t *Trip) ordersOnSegments(lo, hi int) []string {
	seen := map[string]struct{}{}
	for i := lo; i < hi && i < t.segCount; i++ {
		t.touch(i)
		for id := range t.ledger[i] {
			seen[id] = struct{}{}
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// releaseSegments removes all occupancy on segments [lo, hi).
func (t *Trip) releaseSegments(lo, hi int) {
	for i := lo; i < hi; i++ {
		t.touch(i)
		t.ledger[i] = map[string]int{}
	}
}

// Remaining is the remaining seat count on one segment; -1 if the index is
// not served.
func (t *Trip) Remaining(segment int) int {
	if segment < 0 || segment >= t.segCount {
		return -1
	}
	t.touch(segment)
	used := 0
	for _, n := range t.ledger[segment] {
		used += n
	}
	return t.cap[segment] - used
}

// Snapshot is a point-in-time copy of trip state for differential testing.
type Snapshot struct {
	ID        string
	RouteID   string
	VehicleID string
	Stops     []string
	Capacity  []int
	Used      []int
	Advanced  int
	SegCount  int
	Version   int64
	Waitlist  []string
}

// Snapshot reads every cell of the trip; that cost is charged to the caller
// explicitly and is not part of mutation access accounting.
func (t *Trip) Snapshot() Snapshot {
	used := make([]int, t.segCount)
	for i := 0; i < t.segCount; i++ {
		for _, n := range t.ledger[i] {
			used[i] += n
		}
	}
	wl := make([]string, len(t.waitlist))
	for i, e := range t.waitlist {
		wl[i] = e.orderID
	}
	return Snapshot{
		ID:        t.ID,
		RouteID:   t.RouteID,
		VehicleID: t.VehicleID,
		Stops:     append([]string(nil), t.Stops...),
		Capacity:  append([]int(nil), t.cap[:t.segCount]...),
		Used:      used,
		Advanced:  t.advanced,
		SegCount:  t.segCount,
		Version:   t.version,
		Waitlist:  wl,
	}
}
