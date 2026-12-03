package shuttle_test

import (
	"sort"

	"example.com/feedback/task-45653"
)

// Reference model: deliberately naive. Every recomputation rescans the whole
// route and every order, and every mutating call rebuilds per-segment
// occupancy from scratch. The optimized service must end in the same state
// while touching far fewer segment cells on localized changes.
type refTrip struct {
	id        string
	routeID   string
	vehicleID string
	stops     []string
	cap       []int
	advanced  int
	segCount  int
	version   int64
	waitlist  []string
}

type refOrder struct {
	id     string
	tripID string
	parts  []shuttle.Part
	state  shuttle.OrderState
	to     string
	from   string
}

type refModel struct {
	trips  map[string]*refTrip
	orders map[string]*refOrder
	routes map[string][]string
	seq    int64
}

func newRefModel() *refModel {
	return &refModel{
		trips:  map[string]*refTrip{},
		orders: map[string]*refOrder{},
		routes: map[string][]string{},
	}
}

func (m *refModel) nextID() string {
	m.seq++
	return "order-" + itoaRef(m.seq)
}

func itoaRef(n int64) string {
	if n == 0 {
		return "0"
	}
	var buf [24]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

func (m *refModel) openTrip(id, routeID, vehicleID string, stops []string, caps []int) error {
	if _, ok := m.trips[id]; ok {
		return shuttle.ErrInvalid
	}
	if len(stops) < 2 || len(caps) != len(stops)-1 {
		return shuttle.ErrInvalid
	}
	for _, c := range caps {
		if c <= 0 {
			return shuttle.ErrInvalid
		}
	}
	if existing, ok := m.routes[routeID]; ok {
		if len(existing) != len(stops) {
			return shuttle.ErrInvalid
		}
		for i := range existing {
			if existing[i] != stops[i] {
				return shuttle.ErrInvalid
			}
		}
	} else {
		m.routes[routeID] = append([]string(nil), stops...)
	}
	m.trips[id] = &refTrip{
		id: id, routeID: routeID, vehicleID: vehicleID,
		stops:    append([]string(nil), stops...),
		cap:      append([]int(nil), caps...),
		segCount: len(caps), version: 1,
	}
	return nil
}

func (m *refModel) t(id string) *refTrip { return m.trips[id] }

// used rescans every order and every segment — the O(route * orders) baseline.
func (m *refModel) used(rt *refTrip) []int {
	used := make([]int, len(rt.cap))
	for _, o := range m.orders {
		if o.tripID != rt.id || o.state != shuttle.OrderConfirmed {
			continue
		}
		for _, p := range o.parts {
			for i := p.FromIdx; i < p.ToIdx; i++ {
				used[i] += p.People
			}
		}
	}
	return used
}

// firstShortfall returns the earliest segment that cannot absorb parts.
func (m *refModel) firstShortfall(rt *refTrip, parts []shuttle.Part) *shuttle.CapacityError {
	used := m.used(rt)
	demand := make([]int, rt.segCount)
	lo := rt.segCount
	for _, p := range parts {
		if p.FromIdx < lo {
			lo = p.FromIdx
		}
		for i := p.FromIdx; i < p.ToIdx; i++ {
			demand[i] += p.People
		}
	}
	for i := lo; i < rt.segCount; i++ {
		if demand[i] > 0 && used[i]+demand[i] > rt.cap[i] {
			return &shuttle.CapacityError{
				TripID: rt.id, SegmentIndex: i,
				FromStop: rt.stops[i], ToStop: rt.stops[i+1],
				Remaining: rt.cap[i] - used[i], Demand: demand[i],
				Capacity: rt.cap[i], Version: rt.version,
			}
		}
	}
	return nil
}

func validParts(rt *refTrip, parts []shuttle.Part) error {
	if len(parts) == 0 {
		return shuttle.ErrInvalid
	}
	for _, p := range parts {
		if p.People <= 0 || p.FromIdx < 0 || p.ToIdx <= p.FromIdx {
			return shuttle.ErrInvalid
		}
		if p.ToIdx > rt.segCount {
			return shuttle.ErrInvalid
		}
		if p.FromIdx < rt.advanced {
			return shuttle.ErrSettled
		}
	}
	return nil
}

type refBookReq struct {
	tripID   string
	orderID  string
	parts    []shuttle.Part
	waitlist bool
	version  int64
}

func (m *refModel) book(req refBookReq) (string, bool, error) {
	rt, ok := m.trips[req.tripID]
	if !ok {
		return "", false, shuttle.ErrNotFound
	}
	if req.version != 0 && req.version != rt.version {
		return "", false, shuttle.ErrConflict
	}
	if err := validParts(rt, req.parts); err != nil {
		return "", false, err
	}
	id := req.orderID
	if id == "" {
		id = m.nextID()
	} else if _, dup := m.orders[id]; dup {
		return "", false, shuttle.ErrInvalid
	}
	if cerr := m.firstShortfall(rt, req.parts); cerr != nil {
		if !req.waitlist {
			return "", false, cerr
		}
		rt.waitlist = append(rt.waitlist, id)
		m.orders[id] = &refOrder{
			id: id, tripID: req.tripID,
			parts: append([]shuttle.Part(nil), req.parts...),
			state: shuttle.OrderWaiting,
		}
		return id, true, nil
	}
	m.orders[id] = &refOrder{
		id: id, tripID: req.tripID,
		parts: append([]shuttle.Part(nil), req.parts...),
		state: shuttle.OrderConfirmed,
	}
	rt.version++
	m.processWaitlist(rt)
	return id, false, nil
}

// processWaitlist mirrors the deterministic FIFO, all-or-nothing, expiry
// rules of trip.processWaitlist.
func (m *refModel) processWaitlist(rt *refTrip) (confirmed, expired []string) {
	kept := rt.waitlist[:0]
	for _, id := range rt.waitlist {
		o := m.orders[id]
		minFrom, maxTo := rt.segCount, 0
		for _, p := range o.parts {
			if p.FromIdx < minFrom {
				minFrom = p.FromIdx
			}
			if p.ToIdx > maxTo {
				maxTo = p.ToIdx
			}
		}
		if minFrom < rt.advanced || maxTo > rt.segCount {
			o.state = shuttle.OrderCancelled
			expired = append(expired, id)
			continue
		}
		if cerr := m.firstShortfall(rt, o.parts); cerr != nil {
			kept = append(kept, id)
			continue
		}
		o.state = shuttle.OrderConfirmed
		confirmed = append(confirmed, id)
	}
	rt.waitlist = kept
	return confirmed, expired
}

func (m *refModel) cancelOrder(tripID, orderID string) error {
	rt, ok := m.trips[tripID]
	if !ok {
		return shuttle.ErrNotFound
	}
	o, ok := m.orders[orderID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if o.tripID != tripID {
		return shuttle.ErrImmutable
	}
	if o.state == shuttle.OrderWaiting {
		kept := rt.waitlist[:0]
		found := false
		for _, id := range rt.waitlist {
			if id == orderID {
				found = true
				continue
			}
			kept = append(kept, id)
		}
		rt.waitlist = kept
		if !found {
			return shuttle.ErrImmutable
		}
		o.state = shuttle.OrderCancelled
		rt.version++
		return nil
	}
	if o.state != shuttle.OrderConfirmed {
		return shuttle.ErrImmutable
	}
	hasActive := false
	for _, p := range o.parts {
		if p.ToIdx > rt.advanced {
			hasActive = true
		}
	}
	if !hasActive {
		return shuttle.ErrSettled
	}
	var kept []shuttle.Part
	for _, p := range o.parts {
		if p.ToIdx <= rt.advanced {
			kept = append(kept, p)
		} else if p.FromIdx < rt.advanced {
			kept = append(kept, shuttle.Part{FromIdx: p.FromIdx, ToIdx: rt.advanced, People: p.People})
		}
	}
	o.parts = kept
	if len(o.parts) == 0 {
		o.state = shuttle.OrderCancelled
	}
	rt.version++
	m.processWaitlist(rt)
	return nil
}

func (m *refModel) cancelPassengers(tripID, orderID string, parts []shuttle.Part) error {
	rt, ok := m.trips[tripID]
	if !ok {
		return shuttle.ErrNotFound
	}
	o, ok := m.orders[orderID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if o.tripID != tripID || o.state != shuttle.OrderConfirmed {
		return shuttle.ErrImmutable
	}
	if err := validParts(rt, parts); err != nil {
		return err
	}
	used := m.used(rt)
	_ = used
	held := make([]int, rt.segCount)
	for _, p := range o.parts {
		for i := p.FromIdx; i < p.ToIdx; i++ {
			held[i] += p.People
		}
	}
	for _, p := range parts {
		for i := p.FromIdx; i < p.ToIdx; i++ {
			if held[i] < p.People {
				return shuttle.ErrInvalid
			}
		}
	}
	// Rebuild parts as per-segment remaining seats, run-length encoded.
	for _, p := range parts {
		for i := p.FromIdx; i < p.ToIdx; i++ {
			held[i] -= p.People
		}
	}
	o.parts = rle(held)
	if len(o.parts) == 0 {
		o.state = shuttle.OrderCancelled
	}
	rt.version++
	m.processWaitlist(rt)
	return nil
}

func rle(held []int) []shuttle.Part {
	var out []shuttle.Part
	start, people := -1, 0
	for i, n := range held {
		if n == 0 {
			if start >= 0 {
				out = append(out, shuttle.Part{FromIdx: start, ToIdx: i, People: people})
				start = -1
			}
			continue
		}
		if start < 0 {
			start, people = i, n
		} else if n != people {
			out = append(out, shuttle.Part{FromIdx: start, ToIdx: i, People: people})
			start, people = i, n
		}
	}
	if start >= 0 {
		out = append(out, shuttle.Part{FromIdx: start, ToIdx: len(held), People: people})
	}
	return out
}

func (m *refModel) advance(tripID string, n int) error {
	rt, ok := m.trips[tripID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if n <= 0 || rt.advanced+n > rt.segCount {
		return shuttle.ErrInvalid
	}
	rt.advanced += n
	rt.version++
	m.processWaitlist(rt)
	return nil
}

func (m *refModel) truncate(tripID string, newSegCount int) error {
	rt, ok := m.trips[tripID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if newSegCount < rt.advanced || newSegCount > rt.segCount {
		return shuttle.ErrInvalid
	}
	if newSegCount == rt.segCount {
		return nil
	}
	// Trim confirmed order parts to the new span.
	ids := make([]string, 0, len(m.orders))
	for id := range m.orders {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		o := m.orders[id]
		if o.tripID != tripID {
			continue
		}
		if o.state == shuttle.OrderConfirmed {
			held := make([]int, rt.segCount)
			for _, p := range o.parts {
				for i := p.FromIdx; i < p.ToIdx; i++ {
					held[i] += p.People
				}
			}
			o.parts = rle(held[:newSegCount])
			if len(o.parts) == 0 {
				o.state = shuttle.OrderCancelled
			}
		}
	}
	rt.segCount = newSegCount
	// Waitlist entries reaching past the new span expire inside processing.
	rt.version++
	m.processWaitlist(rt)
	return nil
}

func (m *refModel) setCapacities(tripID string, caps []int) error {
	rt, ok := m.trips[tripID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if len(caps) != len(rt.cap) {
		return shuttle.ErrInvalid
	}
	for _, c := range caps {
		if c <= 0 {
			return shuttle.ErrInvalid
		}
	}
	used := m.used(rt)
	for i, c := range caps {
		if c < used[i] {
			return &shuttle.CapacityError{
				TripID: tripID, SegmentIndex: i,
				FromStop: rt.stops[i], ToStop: rt.stops[i+1],
				Remaining: c - used[i], Demand: used[i] - c,
				Capacity: c, Version: rt.version,
			}
		}
	}
	rt.cap = append([]int(nil), caps...)
	rt.version++
	m.processWaitlist(rt)
	return nil
}

func (m *refModel) swapVehicles(aID, bID string) error {
	a, ok := m.trips[aID]
	if !ok {
		return shuttle.ErrNotFound
	}
	b, ok := m.trips[bID]
	if !ok {
		return shuttle.ErrNotFound
	}
	if a.routeID != b.routeID || a.segCount != b.segCount {
		return shuttle.ErrInvalid
	}
	ua, ub := m.used(a), m.used(b)
	for i := 0; i < a.segCount; i++ {
		if b.cap[i] < ua[i] || a.cap[i] < ub[i] {
			return &shuttle.CapacityError{
				TripID: aID, SegmentIndex: i,
				FromStop: a.stops[i], ToStop: a.stops[i+1],
				Remaining: b.cap[i] - ua[i], Demand: ua[i] - b.cap[i],
				Capacity: b.cap[i], Version: a.version,
			}
		}
	}
	a.cap, b.cap = b.cap, a.cap
	a.vehicleID, b.vehicleID = b.vehicleID, a.vehicleID
	a.version++
	b.version++
	m.processWaitlist(a)
	m.processWaitlist(b)
	return nil
}

type refTransfer struct {
	fromTrip string
	toTrip   string
	group    []string
	atStop   string
	newIDs   []string
}

func (m *refModel) transferGroup(req refTransfer) ([]string, error) {
	from, ok := m.trips[req.fromTrip]
	if !ok {
		return nil, shuttle.ErrNotFound
	}
	to, ok := m.trips[req.toTrip]
	if !ok {
		return nil, shuttle.ErrNotFound
	}
	if from.routeID != to.routeID || from.segCount != to.segCount {
		return nil, shuttle.ErrInvalid
	}
	stopIdx := -1
	for i, name := range from.stops {
		if name == req.atStop {
			stopIdx = i
			break
		}
	}
	if stopIdx < 0 || stopIdx != from.advanced || stopIdx >= from.segCount {
		return nil, shuttle.ErrInvalid
	}
	if len(req.group) == 0 || (len(req.newIDs) != 0 && len(req.newIDs) != len(req.group)) {
		return nil, shuttle.ErrInvalid
	}

	type move struct {
		old      *refOrder
		retained []shuttle.Part
		future   []shuttle.Part
		newID    string
	}
	moves := make([]move, 0, len(req.group))
	combined := []shuttle.Part{}
	seen := map[string]struct{}{}
	for gi, id := range req.group {
		if _, dup := seen[id]; dup {
			return nil, shuttle.ErrInvalid
		}
		seen[id] = struct{}{}
		o, ok := m.orders[id]
		if !ok {
			return nil, shuttle.ErrNotFound
		}
		if o.tripID != req.fromTrip || o.state != shuttle.OrderConfirmed {
			return nil, shuttle.ErrImmutable
		}
		var retained, future []shuttle.Part
		for _, p := range o.parts {
			if p.ToIdx <= stopIdx {
				return nil, shuttle.ErrInvalid
			}
			if p.FromIdx < stopIdx {
				retained = append(retained, shuttle.Part{FromIdx: p.FromIdx, ToIdx: stopIdx, People: p.People})
				future = append(future, shuttle.Part{FromIdx: stopIdx, ToIdx: p.ToIdx, People: p.People})
			} else {
				future = append(future, p)
			}
		}
		newID := ""
		if len(req.newIDs) != 0 {
			newID = req.newIDs[gi]
			if _, dup := m.orders[newID]; dup {
				return nil, shuttle.ErrInvalid
			}
		} else {
			newID = m.nextID()
		}
		moves = append(moves, move{old: o, retained: retained, future: future, newID: newID})
		combined = append(combined, future...)
	}
	if err := validParts(to, combined); err != nil {
		return nil, err
	}
	if cerr := m.firstShortfall(to, combined); cerr != nil {
		return nil, cerr
	}

	newIDs := make([]string, 0, len(moves))
	for _, mv := range moves {
		mv.old.parts = mv.retained
		mv.old.state = shuttle.OrderRebooked
		mv.old.to = mv.newID
		m.orders[mv.newID] = &refOrder{
			id: mv.newID, tripID: req.toTrip,
			parts: append([]shuttle.Part(nil), mv.future...),
			state: shuttle.OrderConfirmed, from: mv.old.id,
		}
		newIDs = append(newIDs, mv.newID)
	}
	from.version++
	to.version++
	m.processWaitlist(from)
	m.processWaitlist(to)
	return newIDs, nil
}

// refSnapshot is the full comparable state of one reference trip.
type refSnapshot struct {
	VehicleID string
	Capacity  []int
	Used      []int
	Advanced  int
	SegCount  int
	Version   int64
	Waitlist  []string
}

func (m *refModel) snapshot(rt *refTrip) refSnapshot {
	used := m.used(rt)
	wl := make([]string, len(rt.waitlist))
	copy(wl, rt.waitlist)
	return refSnapshot{
		VehicleID: rt.vehicleID,
		Capacity:  append([]int(nil), rt.cap[:rt.segCount]...),
		Used:      used[:rt.segCount],
		Advanced:  rt.advanced,
		SegCount:  rt.segCount,
		Version:   rt.version,
		Waitlist:  wl,
	}
}

// orderSnapshot returns comparable per-order state.
type refOrderSnapshot struct {
	tripID string
	parts  []shuttle.Part
	state  shuttle.OrderState
	to     string
	from   string
}

func (m *refModel) orderSnapshot(id string) (refOrderSnapshot, bool) {
	o, ok := m.orders[id]
	if !ok {
		return refOrderSnapshot{}, false
	}
	return refOrderSnapshot{
		tripID: o.tripID,
		parts:  append([]shuttle.Part(nil), o.parts...),
		state:  o.state,
		to:     o.to,
		from:   o.from,
	}, true
}
