package shuttle

import (
	"fmt"
	"sort"
	"sync"
)

// OrderWaiting marks an order parked on the deterministic waitlist.
const OrderWaiting OrderState = 10

// BookRequest is one group reservation. OrderID may be empty to have one
// generated. Waitlist enqueues the order instead of failing when no capacity
// is available. ExpectedVersion, when non-zero, enables optimistic locking.
type BookRequest struct {
	TripID          string
	OrderID         string
	Parts           []Part
	Waitlist        bool
	ExpectedVersion int64
}

// TransferRequest moves a whole group between two trips of the same route at
// a transfer stop. Segments before the stop stay on the original trip; the
// remainder is booked on the destination trip.
type TransferRequest struct {
	FromTrip    string
	ToTrip      string
	Group       []string
	AtStop      string
	NewOrderIDs []string // optional, one per group order
}

// Result reports what a call did. SegmentAccesses is the number of
// per-segment ledger/capacity cells actually touched — a localized mutation
// on a long route must report a small number, not the whole route length.
type Result struct {
	OrderID           string
	Version           int64
	Versions          map[string]int64
	SegmentAccesses   int64
	Waiting           bool
	ConfirmedWaitlist []string
	ExpiredWaitlist   []string
	CancelledOrders   []string
	NewOrderIDs       []string
}

// Service is a concurrency-safe in-memory shuttle reservation service.
type Service struct {
	mu     sync.Mutex
	trips  map[string]*Trip
	routes map[string][]string
	orders map[string]*Order
	seq    int64
}

func NewService() *Service {
	return &Service{
		trips:  map[string]*Trip{},
		routes: map[string][]string{},
		orders: map[string]*Order{},
	}
}

// OpenTrip schedules a new trip. Reusing a route id requires the same stops.
func (s *Service) OpenTrip(tripID, routeID, vehicleID string, stops []string, caps []int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.trips[tripID]; ok {
		return fmt.Errorf("%w: trip %s already exists", ErrInvalid, tripID)
	}
	if existing, ok := s.routes[routeID]; ok {
		if len(existing) != len(stops) {
			return fmt.Errorf("%w: route %s stop mismatch", ErrInvalid, routeID)
		}
		for i := range existing {
			if existing[i] != stops[i] {
				return fmt.Errorf("%w: route %s stop mismatch", ErrInvalid, routeID)
			}
		}
	} else {
		s.routes[routeID] = append([]string(nil), stops...)
	}
	t, err := newTrip(tripID, routeID, vehicleID, stops, caps)
	if err != nil {
		return err
	}
	s.trips[tripID] = t
	return nil
}

func (s *Service) tripLocked(id string) (*Trip, error) {
	t, ok := s.trips[id]
	if !ok {
		return nil, fmt.Errorf("%w: trip %s", ErrNotFound, id)
	}
	return t, nil
}

func (s *Service) orderLocked(id string) (*Order, error) {
	o, ok := s.orders[id]
	if !ok {
		return nil, fmt.Errorf("%w: order %s", ErrNotFound, id)
	}
	return o, nil
}

func (s *Service) nextID() string {
	s.seq++
	return "order-" + itoa64(s.seq)
}

func (s *Service) collectAccesses(ts ...*Trip) int64 {
	var n int64
	for _, t := range ts {
		n += t.Accesses()
	}
	return n
}

func versionsOf(ts ...*Trip) map[string]int64 {
	m := map[string]int64{}
	for _, t := range ts {
		m[t.ID] = t.Version()
	}
	return m
}

// Book reserves all parts atomically. Without Waitlist a capacity shortfall
// returns *CapacityError naming the earliest failing segment and the
// remaining balance on that version, and nothing is reserved.
func (s *Service) Book(req BookRequest) (*Order, *Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, err := s.tripLocked(req.TripID)
	if err != nil {
		return nil, nil, err
	}
	t.resetAccesses()

	if req.ExpectedVersion != 0 && req.ExpectedVersion != t.Version() {
		return nil, &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrConflict
	}
	if err := t.validateParts(req.Parts); err != nil {
		return nil, &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, err
	}
	orderID := req.OrderID
	if orderID == "" {
		orderID = s.nextID()
	} else if _, dup := s.orders[orderID]; dup {
		return nil, &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)},
			fmt.Errorf("%w: order %s already exists", ErrInvalid, orderID)
	}

	order := &Order{ID: orderID, TripID: req.TripID}
	if cerr := t.checkCapacity(req.Parts); cerr != nil {
		if !req.Waitlist {
			return nil, &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, cerr
		}
		// Park the order; no seats are held, no version change yet.
		t.waitlist = append(t.waitlist, waitEntry{orderID: orderID, parts: cloneParts(req.Parts)})
		order.Parts = s.partsToOrderParts(t, req.Parts)
		order.State = OrderWaiting
		s.orders[orderID] = order
		return order, &Result{
			OrderID:         orderID,
			Version:         t.Version(),
			Versions:        versionsOf(t),
			SegmentAccesses: s.collectAccesses(t),
			Waiting:         true,
		}, nil
	}

	t.applyParts(orderID, req.Parts, +1)
	order.Parts = s.partsToOrderParts(t, req.Parts)
	order.State = OrderConfirmed
	s.orders[orderID] = order

	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)

	return order, &Result{
		OrderID:           orderID,
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
	}, nil
}

// applyWaitlistOutcome runs the waitlist and keeps order states in sync.
func (s *Service) applyWaitlistOutcome(t *Trip) (confirmed, expired []string) {
	confirmed, expired = t.processWaitlist()
	for _, id := range confirmed {
		if o := s.orders[id]; o != nil {
			o.State = OrderConfirmed
		}
	}
	for _, id := range expired {
		if o := s.orders[id]; o != nil {
			o.State = OrderCancelled
		}
	}
	return confirmed, expired
}

func cloneParts(parts []Part) []Part {
	out := make([]Part, len(parts))
	copy(out, parts)
	return out
}

func (s *Service) partsToOrderParts(t *Trip, parts []Part) []OrderPart {
	out := make([]OrderPart, len(parts))
	for i, p := range parts {
		out[i] = OrderPart{
			From: t.Stops[p.FromIdx], To: t.Stops[p.ToIdx],
			FromIdx: p.FromIdx, ToIdx: p.ToIdx, People: p.People,
		}
	}
	return out
}

// rebuildOrderParts reconstructs an order's active parts from the ledger,
// scanning only the segment span the order ever used.
func (s *Service) rebuildOrderParts(t *Trip, o *Order) {
	lo, hi := t.segCount, 0
	for _, p := range o.Parts {
		if p.FromIdx < lo {
			lo = p.FromIdx
		}
		if p.ToIdx > hi {
			hi = p.ToIdx
		}
	}
	if lo >= hi {
		o.Parts = nil
		return
	}
	// Run-length encode the per-segment seats the order still holds.
	var parts []OrderPart
	runStart, runPeople := -1, 0
	for i := lo; i < hi; i++ {
		n := t.orderOnSegment(o.ID, i)
		if n == 0 {
			if runStart >= 0 {
				parts = append(parts, OrderPart{
					From: t.Stops[runStart], To: t.Stops[i],
					FromIdx: runStart, ToIdx: i, People: runPeople,
				})
				runStart = -1
			}
			continue
		}
		if runStart < 0 {
			runStart, runPeople = i, n
		} else if n != runPeople {
			parts = append(parts, OrderPart{
				From: t.Stops[runStart], To: t.Stops[i],
				FromIdx: runStart, ToIdx: i, People: runPeople,
			})
			runStart, runPeople = i, n
		}
	}
	if runStart >= 0 {
		parts = append(parts, OrderPart{
			From: t.Stops[runStart], To: t.Stops[hi],
			FromIdx: runStart, ToIdx: hi, People: runPeople,
		})
	}
	o.Parts = parts
}

// CancelOrder cancels an entire order. Settled segments cannot be released;
// if the whole ride is already settled it returns ErrSettled.
func (s *Service) CancelOrder(tripID, orderID string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	o, err := s.orderLocked(orderID)
	if err != nil {
		return nil, err
	}
	t.resetAccesses()
	if o.TripID != tripID {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrImmutable
	}
	// A waiting order holds no seats: remove it from the FIFO queue.
	if o.State == OrderWaiting {
		kept := t.waitlist[:0]
		found := false
		for _, e := range t.waitlist {
			if e.orderID == orderID {
				found = true
				continue
			}
			kept = append(kept, e)
		}
		t.waitlist = kept
		if !found {
			return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrImmutable
		}
		o.State = OrderCancelled
		t.version++
		return &Result{
			Version: t.Version(), Versions: versionsOf(t),
			SegmentAccesses: s.collectAccesses(t),
		}, nil
	}
	if o.State != OrderConfirmed {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrImmutable
	}

	active := s.activeParts(t, o.Parts)
	if len(active) == 0 {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrSettled
	}
	t.applyParts(o.ID, active, -1)
	o.Parts = s.retainSettled(t, o.Parts)
	if len(o.Parts) == 0 {
		o.State = OrderCancelled
	}
	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)
	return &Result{
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
	}, nil
}

// activeParts returns the input parts clipped to segments not yet settled.
func (s *Service) activeParts(t *Trip, parts []OrderPart) []Part {
	var out []Part
	for _, p := range parts {
		from := p.FromIdx
		if from < t.advanced {
			from = t.advanced
		}
		if from < p.ToIdx {
			out = append(out, Part{FromIdx: from, ToIdx: p.ToIdx, People: p.People})
		}
	}
	return out
}

func (s *Service) retainSettled(t *Trip, parts []OrderPart) []OrderPart {
	var out []OrderPart
	for _, p := range parts {
		if p.FromIdx < t.advanced {
			to := p.ToIdx
			if to > t.advanced {
				to = t.advanced
			}
			out = append(out, OrderPart{
				From: t.Stops[p.FromIdx], To: t.Stops[to],
				FromIdx: p.FromIdx, ToIdx: to, People: p.People,
			})
		}
	}
	return out
}

// CancelPassengers partially cancels people over the intervals given. Only
// segments they actually occupied are released, and settled segments are
// skipped. It is an error to release more passengers than the order holds.
func (s *Service) CancelPassengers(tripID, orderID string, parts []Part) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	o, err := s.orderLocked(orderID)
	if err != nil {
		return nil, err
	}
	t.resetAccesses()
	if o.TripID != tripID || o.State != OrderConfirmed {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrImmutable
	}
	if err := t.validateParts(parts); err != nil {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, err
	}
	// Every released seat must exist on the ledger.
	for _, p := range parts {
		for i := p.FromIdx; i < p.ToIdx; i++ {
			if t.orderOnSegment(orderID, i) < p.People {
				return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)},
					fmt.Errorf("%w: cannot release %d passengers not held on segment %s",
						ErrInvalid, p.People, t.segmentName(i))
			}
		}
	}
	t.applyParts(orderID, parts, -1)
	s.rebuildOrderParts(t, o)
	if len(o.Parts) == 0 {
		o.State = OrderCancelled
	}
	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)
	return &Result{
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
	}, nil
}

// Remaining queries one segment: remaining seats, current version and the
// single-cell access cost.
func (s *Service) Remaining(tripID string, segment int) (remaining int, version int64, accesses int64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return 0, 0, 0, err
	}
	t.resetAccesses()
	r := t.Remaining(segment)
	if r < 0 {
		return 0, t.Version(), s.collectAccesses(t),
			fmt.Errorf("%w: segment %d", ErrInvalid, segment)
	}
	return r, t.Version(), s.collectAccesses(t), nil
}

// Advance marks n more segments as driven (settled). Waitlisted orders whose
// boarding stop was passed expire deterministically.
func (s *Service) Advance(tripID string, n int) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	t.resetAccesses()
	if n <= 0 || t.advanced+n > t.segCount {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrInvalid
	}
	t.advanced += n
	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)
	return &Result{
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
	}, nil
}

// Truncate shortens a departed trip so it stops serving after newSegCount
// segments. Occupancy on removed segments is released, affected orders are
// trimmed or cancelled, and the waitlist is processed deterministically.
func (s *Service) Truncate(tripID string, newSegCount int) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	t.resetAccesses()
	if newSegCount < t.advanced || newSegCount > t.segCount {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrInvalid
	}
	if newSegCount == t.segCount {
		return &Result{Version: t.Version(), Versions: versionsOf(t), SegmentAccesses: 0}, nil
	}

	affected := t.ordersOnSegments(newSegCount, t.segCount)
	t.releaseSegments(newSegCount, t.segCount)
	t.segCount = newSegCount

	var cancelled []string
	// Clip affected orders structurally: part endpoints are adjusted in O(parts)
	// instead of rescanning the route, so a truncation stays localized.
	for _, id := range affected {
		o := s.orders[id]
		if o == nil {
			continue
		}
		kept := o.Parts[:0]
		for _, p := range o.Parts {
			switch {
			case p.ToIdx <= newSegCount:
				kept = append(kept, p)
			case p.FromIdx >= newSegCount:
				// Whole part lies on removed segments: drop it.
			default:
				p.ToIdx = newSegCount
				p.To = t.Stops[newSegCount]
				kept = append(kept, p)
			}
		}
		o.Parts = kept
		if len(o.Parts) == 0 {
			o.State = OrderCancelled
			cancelled = append(cancelled, id)
		}
	}
	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)
	cancelled = append(cancelled, expired...)
	return &Result{
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
		CancelledOrders:   cancelled,
	}, nil
}

// SetCapacities replaces the per-segment capacity vector and re-evaluates the
// waitlist. A capacity increase may confirm queued groups.
func (s *Service) SetCapacities(tripID string, caps []int) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	t.resetAccesses()
	if len(caps) != len(t.cap) {
		return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrInvalid
	}
	for i, c := range caps {
		t.touch(i)
		if c <= 0 {
			return &Result{Version: t.Version(), SegmentAccesses: s.collectAccesses(t)}, ErrInvalid
		}
		// Never shrink below seats already held on that segment.
		used := 0
		for _, n := range t.ledger[i] {
			used += n
		}
		if c < used {
			return &Result{
				Version:         t.Version(),
				SegmentAccesses: s.collectAccesses(t),
			}, &CapacityError{
				TripID: t.ID, SegmentIndex: i,
				FromStop: t.Stops[i], ToStop: t.Stops[i+1],
				Remaining: c - used, Demand: used - c, Capacity: c, Version: t.Version(),
			}
		}
	}
	copy(t.cap, caps)
	t.version++
	confirmed, expired := s.applyWaitlistOutcome(t)
	return &Result{
		Version:           t.Version(),
		Versions:          versionsOf(t),
		SegmentAccesses:   s.collectAccesses(t),
		ConfirmedWaitlist: confirmed,
		ExpiredWaitlist:   expired,
	}, nil
}

// SwapVehicles exchanges the vehicles (capacity vectors and vehicle ids) of
// two trips on the same route. Occupancy — groups already aboard — stays with
// the original trip.
func (s *Service) SwapVehicles(tripA, tripB string) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.tripLocked(tripA)
	if err != nil {
		return nil, err
	}
	b, err := s.tripLocked(tripB)
	if err != nil {
		return nil, err
	}
	a.resetAccesses()
	b.resetAccesses()
	if a.RouteID != b.RouteID || a.segCount != b.segCount {
		return &Result{Versions: versionsOf(a, b), SegmentAccesses: s.collectAccesses(a, b)}, ErrInvalid
	}
	// Swapping cannot violate occupancy: each vehicle must fit the seats
	// currently held on the trip it moves onto.
	for i := range a.cap {
		a.touch(i)
		b.touch(i)
		usedA, usedB := 0, 0
		for _, n := range a.ledger[i] {
			usedA += n
		}
		for _, n := range b.ledger[i] {
			usedB += n
		}
		if b.cap[i] < usedA || a.cap[i] < usedB {
			return &Result{Versions: versionsOf(a, b), SegmentAccesses: s.collectAccesses(a, b)},
				&CapacityError{
					TripID: tripA, SegmentIndex: i,
					FromStop: a.Stops[i], ToStop: a.Stops[i+1],
					Remaining: b.cap[i] - usedA, Demand: usedA - b.cap[i],
					Capacity: b.cap[i], Version: a.Version(),
				}
		}
	}
	a.cap, b.cap = b.cap, a.cap
	a.VehicleID, b.VehicleID = b.VehicleID, a.VehicleID
	a.version++
	b.version++
	cA, eA := s.applyWaitlistOutcome(a)
	cB, eB := s.applyWaitlistOutcome(b)
	return &Result{
		Versions:          versionsOf(a, b),
		Version:           a.Version(),
		SegmentAccesses:   s.collectAccesses(a, b),
		ConfirmedWaitlist: append(cA, cB...),
		ExpiredWaitlist:   append(eA, eB...),
	}, nil
}

// TransferGroup rebooks a whole group from one trip to another at AtStop.
// Capacity of every new segment on the destination trip is verified before
// any change; failure rolls everything back. Settled segments on the source
// trip are retained as immutable order parts.
func (s *Service) TransferGroup(req TransferRequest) (*Result, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	from, err := s.tripLocked(req.FromTrip)
	if err != nil {
		return nil, err
	}
	to, err := s.tripLocked(req.ToTrip)
	if err != nil {
		return nil, err
	}
	from.resetAccesses()
	to.resetAccesses()
	res := &Result{Versions: versionsOf(from, to)}

	if from.RouteID != to.RouteID || from.segCount != to.segCount {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, ErrInvalid
	}
	stopIdx := from.StopIdx(req.AtStop)
	// The transfer point is the settlement frontier: everything before it is
	// already paid for on the source trip.
	if stopIdx < 0 || stopIdx != from.advanced || stopIdx >= from.segCount {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, fmt.Errorf("%w: transfer stop %q is not the current frontier", ErrInvalid, req.AtStop)
	}
	if len(req.Group) == 0 {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, ErrInvalid
	}
	if len(req.NewOrderIDs) != 0 && len(req.NewOrderIDs) != len(req.Group) {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, ErrInvalid
	}

	type move struct {
		old      *Order
		retained []OrderPart // stays on from trip
		future   []Part      // booked on to trip
		newID    string
	}
	moves := make([]move, 0, len(req.Group))
	combined := make([]Part, 0)

	// Phase 1: validate everything against snapshots before touching state.
	seen := map[string]struct{}{}
	for gi, orderID := range req.Group {
		if _, dup := seen[orderID]; dup {
			res.SegmentAccesses = s.collectAccesses(from, to)
			return res, fmt.Errorf("%w: duplicate group order %s", ErrInvalid, orderID)
		}
		seen[orderID] = struct{}{}
		o, err := s.orderLocked(orderID)
		if err != nil {
			res.SegmentAccesses = s.collectAccesses(from, to)
			return res, err
		}
		if o.TripID != req.FromTrip || o.State != OrderConfirmed {
			res.SegmentAccesses = s.collectAccesses(from, to)
			return res, fmt.Errorf("%w: order %s not transferable", ErrImmutable, orderID)
		}
		var retained []OrderPart
		var future []Part
		for _, p := range o.Parts {
			if p.ToIdx <= stopIdx {
				// Entirely settled: group must still be aboard to transfer.
				res.SegmentAccesses = s.collectAccesses(from, to)
				return res, fmt.Errorf("%w: order %s ends before transfer stop", ErrInvalid, orderID)
			}
			if p.FromIdx < stopIdx {
				retained = append(retained, OrderPart{
					From: from.Stops[p.FromIdx], To: from.Stops[stopIdx],
					FromIdx: p.FromIdx, ToIdx: stopIdx, People: p.People,
				})
				future = append(future, Part{FromIdx: stopIdx, ToIdx: p.ToIdx, People: p.People})
			} else {
				future = append(future, Part{FromIdx: p.FromIdx, ToIdx: p.ToIdx, People: p.People})
			}
		}
		newID := ""
		if len(req.NewOrderIDs) != 0 {
			newID = req.NewOrderIDs[gi]
			if _, dup := s.orders[newID]; dup {
				res.SegmentAccesses = s.collectAccesses(from, to)
				return res, fmt.Errorf("%w: order %s already exists", ErrInvalid, newID)
			}
		} else {
			newID = s.nextID()
		}
		moves = append(moves, move{old: o, retained: retained, future: future, newID: newID})
		combined = append(combined, future...)
	}
	// Destination trip may itself have progressed; its settled segments are
	// off-limits. validateParts + checkCapacity cover every new segment.
	if err := to.validateParts(combined); err != nil {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, err
	}
	if cerr := to.checkCapacity(combined); cerr != nil {
		res.SegmentAccesses = s.collectAccesses(from, to)
		return res, cerr
	}

	// Phase 2: commit. Source occupancy before the frontier was never part of
	// the combined check and remains held; release only the future parts.
	newIDs := make([]string, 0, len(moves))
	for _, m := range moves {
		from.applyParts(m.old.ID, m.future, -1)
		m.old.State = OrderRebooked
		m.old.Parts = m.retained
		m.old.RebookedTo = m.newID

		to.applyParts(m.newID, m.future, +1)
		newOrder := &Order{
			ID: m.newID, TripID: req.ToTrip,
			Parts:        s.partsToOrderParts(to, m.future),
			State:        OrderConfirmed,
			RebookedFrom: m.old.ID,
		}
		s.orders[m.newID] = newOrder
		newIDs = append(newIDs, m.newID)
	}
	from.version++
	to.version++
	cFrom, eFrom := s.applyWaitlistOutcome(from)
	cTo, eTo := s.applyWaitlistOutcome(to)

	res.Version = to.Version()
	res.Versions = versionsOf(from, to)
	res.NewOrderIDs = newIDs
	res.SegmentAccesses = s.collectAccesses(from, to)
	res.ConfirmedWaitlist = append(cFrom, cTo...)
	res.ExpiredWaitlist = append(eFrom, eTo...)
	return res, nil
}

// SnapshotTrip returns a point-in-time copy of trip state.
func (s *Service) SnapshotTrip(tripID string) (Snapshot, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return Snapshot{}, err
	}
	return t.Snapshot(), nil
}

// GetOrder returns a deep copy of an order.
func (s *Service) GetOrder(orderID string) (*Order, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, err := s.orderLocked(orderID)
	if err != nil {
		return nil, err
	}
	cp := *o
	cp.Parts = append([]OrderPart(nil), o.Parts...)
	return &cp, nil
}

// TripIDs lists trips in sorted order (deterministic for tests).
func (s *Service) TripIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.trips))
	for id := range s.trips {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// OrderIDs lists all order ids in sorted order.
func (s *Service) OrderIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.orders))
	for id := range s.orders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// TripStops returns the stop names of a trip.
func (s *Service) TripStops(tripID string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	return append([]string(nil), t.Stops...), nil
}

// ResolveParts converts stop-name requests into index Parts for a trip.
type NamePart struct {
	From   string
	To     string
	People int
}

// ResolveParts maps stop names to segment indices, returning ErrInvalid for
// unknown stops or reversed intervals.
func (s *Service) ResolveParts(tripID string, np []NamePart) ([]Part, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, err := s.tripLocked(tripID)
	if err != nil {
		return nil, err
	}
	parts := make([]Part, len(np))
	for i, p := range np {
		from := t.StopIdx(p.From)
		to := t.StopIdx(p.To)
		if from < 0 || to < 0 || to <= from {
			return nil, fmt.Errorf("%w: bad interval %s->%s", ErrInvalid, p.From, p.To)
		}
		parts[i] = Part{FromIdx: from, ToIdx: to, People: p.People}
	}
	return parts, nil
}
