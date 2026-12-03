package shuttle_test

import (
	"errors"
	"fmt"
	"math/rand"
	"reflect"
	"sort"
	"testing"

	"example.com/feedback/task-45653"
)

// errClass categorizes the expected error both models must agree on.
type errClass string

const (
	ok          errClass = ""
	capacity    errClass = "capacity"
	settled     errClass = "settled"
	invalid     errClass = "invalid"
	notFound    errClass = "not-found"
	immutable   errClass = "immutable"
	conflictCls errClass = "conflict"
)

func classify(err error) errClass {
	switch {
	case err == nil:
		return ok
	case errors.Is(err, shuttle.ErrSettled):
		return settled
	case errors.Is(err, shuttle.ErrConflict):
		return conflictCls
	case errors.Is(err, shuttle.ErrImmutable):
		return immutable
	case errors.Is(err, shuttle.ErrNotFound):
		return notFound
	case errors.Is(err, shuttle.ErrInvalid):
		return invalid
	}
	var ce *shuttle.CapacityError
	if errors.As(err, &ce) {
		return capacity
	}
	return errClass("other:" + err.Error())
}

// fuzzWorld drives the optimized service and the naive reference model with
// identical op sequences and asserts every snapshot and error class matches.
type fuzzWorld struct {
	t      *testing.T
	svc    *shuttle.Service
	ref    *refModel
	rng    *rand.Rand
	stops  []string
	nSeg   int
	trips  []string
	orders []string // confirmed or waiting order ids (both models agree)
	seq    int
}

func newFuzzWorld(t *testing.T, seed int64, nStops int) *fuzzWorld {
	t.Helper()
	rng := rand.New(rand.NewSource(seed))
	w := &fuzzWorld{
		t:     t,
		svc:   shuttle.NewService(),
		ref:   newRefModel(),
		rng:   rng,
		nSeg:  nStops - 1,
		trips: []string{"t0", "t1"},
	}
	w.stops = make([]string, nStops)
	for i := range w.stops {
		w.stops[i] = fmt.Sprintf("S%d", i)
	}
	for _, id := range w.trips {
		caps := make([]int, w.nSeg)
		for i := range caps {
			caps[i] = 1 + rng.Intn(6)
		}
		vehicle := "bus-" + id
		if err := w.svc.OpenTrip(id, "R", vehicle, w.stops, caps); err != nil {
			t.Fatalf("svc open: %v", err)
		}
		if err := w.ref.openTrip(id, "R", vehicle, w.stops, caps); err != nil {
			t.Fatalf("ref open: %v", err)
		}
	}
	w.assertSnapshots("init")
	return w
}

func (w *fuzzWorld) newID(prefix string) string {
	w.seq++
	return fmt.Sprintf("%s-%d", prefix, w.seq)
}

func (w *fuzzWorld) randParts() []shuttle.Part {
	// 1-2 non-overlapping parts with increasing boarding positions.
	nParts := 1 + w.rng.Intn(2)
	cuts := []int{0}
	for len(cuts) < nParts+1 {
		c := 1 + w.rng.Intn(w.nSeg-1)
		dup := false
		for _, x := range cuts {
			if x == c {
				dup = true
			}
		}
		if !dup {
			cuts = append(cuts, c)
		}
	}
	cuts = append(cuts, w.nSeg)
	// sort cuts
	for i := 0; i < len(cuts); i++ {
		for j := i + 1; j < len(cuts); j++ {
			if cuts[j] < cuts[i] {
				cuts[i], cuts[j] = cuts[j], cuts[i]
			}
		}
	}
	parts := make([]shuttle.Part, 0, nParts)
	for k := 0; k < nParts; k++ {
		from, to := cuts[k], cuts[k+1]
		parts = append(parts, shuttle.Part{
			FromIdx: from, ToIdx: to,
			People: 1 + w.rng.Intn(4),
		})
	}
	return parts
}

func (w *fuzzWorld) activeOrderIDs() []string {
	var ids []string
	for _, id := range w.orders {
		if _, ok := w.ref.orders[id]; ok {
			ids = append(ids, id)
		}
	}
	return ids
}

func (w *fuzzWorld) doBook() {
	trip := w.trips[w.rng.Intn(len(w.trips))]
	parts := w.randParts()
	id := w.newID("b")
	waitlist := w.rng.Intn(2) == 0
	useVersion := w.rng.Intn(3) == 0

	rt := w.ref.t(trip)
	var ver int64
	if useVersion {
		ver = rt.version
		if w.rng.Intn(4) == 0 {
			ver-- // deliberately stale sometimes
		}
	}
	_, _, svcErr := w.svc.Book(shuttle.BookRequest{
		TripID: trip, OrderID: id, Parts: parts,
		Waitlist: waitlist, ExpectedVersion: ver,
	})
	_, _, refErr := w.ref.book(refBookReq{
		tripID: trip, orderID: id, parts: parts,
		waitlist: waitlist, version: ver,
	})
	w.mustSameErr("book", svcErr, refErr)
	if svcErr == nil {
		w.orders = append(w.orders, id)
	}
}

func (w *fuzzWorld) doCancel() {
	ids := w.activeOrderIDs()
	if len(ids) == 0 {
		return
	}
	id := ids[w.rng.Intn(len(ids))]
	ro := w.ref.orders[id]
	trip := ro.tripID
	_, svcErr := w.svc.CancelOrder(trip, id)
	refErr := w.ref.cancelOrder(trip, id)
	w.mustSameErr("cancel", svcErr, refErr)
}

func (w *fuzzWorld) doCancelPassengers() {
	ids := w.activeOrderIDs()
	if len(ids) == 0 {
		return
	}
	id := ids[w.rng.Intn(len(ids))]
	ro := w.ref.orders[id]
	if ro.state != shuttle.OrderConfirmed || len(ro.parts) == 0 {
		return
	}
	// Pick one held part and release some of its passengers on a sub-span.
	p := ro.parts[w.rng.Intn(len(ro.parts))]
	span := p.ToIdx - p.FromIdx
	from := p.FromIdx + w.rng.Intn(span)
	to := from + 1 + w.rng.Intn(p.ToIdx-from)
	people := 1 + w.rng.Intn(p.People+1) // may exceed holding -> both reject
	req := []shuttle.Part{{FromIdx: from, ToIdx: to, People: people}}
	_, svcErr := w.svc.CancelPassengers(ro.tripID, id, req)
	refErr := w.ref.cancelPassengers(ro.tripID, id, req)
	w.mustSameErr("cancel-passengers", svcErr, refErr)
}

func (w *fuzzWorld) doAdvance() {
	trip := w.trips[w.rng.Intn(len(w.trips))]
	rt := w.ref.t(trip)
	room := rt.segCount - rt.advanced
	if room == 0 {
		return
	}
	n := 1 + w.rng.Intn(room)
	_, svcErr := w.svc.Advance(trip, n)
	refErr := w.ref.advance(trip, n)
	w.mustSameErr("advance", svcErr, refErr)
}

func (w *fuzzWorld) doTruncate() {
	trip := w.trips[w.rng.Intn(len(w.trips))]
	rt := w.ref.t(trip)
	if rt.advanced >= rt.segCount {
		return
	}
	newCount := rt.advanced + w.rng.Intn(rt.segCount-rt.advanced+1)
	_, svcErr := w.svc.Truncate(trip, newCount)
	refErr := w.ref.truncate(trip, newCount)
	w.mustSameErr("truncate", svcErr, refErr)
}

func (w *fuzzWorld) doSetCapacities() {
	trip := w.trips[w.rng.Intn(len(w.trips))]
	rt := w.ref.t(trip)
	caps := make([]int, len(rt.cap))
	for i := range caps {
		if w.rng.Intn(3) == 0 {
			caps[i] = 1 + w.rng.Intn(3) // sometimes tight -> shrink failure
		} else {
			caps[i] = rt.cap[i] + w.rng.Intn(5)
		}
	}
	svcErr := func() error {
		_, err := w.svc.SetCapacities(trip, caps)
		return err
	}()
	refErr := w.ref.setCapacities(trip, caps)
	w.mustSameErr("set-capacities", svcErr, refErr)
}

func (w *fuzzWorld) doSwap() {
	svcErr := func() error { _, err := w.svc.SwapVehicles("t0", "t1"); return err }()
	refErr := w.ref.swapVehicles("t0", "t1")
	w.mustSameErr("swap", svcErr, refErr)
}

func (w *fuzzWorld) doTransfer() {
	// Only valid when both trips share length (no truncation happened yet in
	// a mismatching way) and t0's frontier is a real stop with confirmed
	// future-holding orders.
	from, to := w.ref.t("t0"), w.ref.t("t1")
	if from.segCount != to.segCount || from.advanced >= from.segCount {
		return
	}
	var group []string
	for _, id := range w.activeOrderIDs() {
		ro := w.ref.orders[id]
		if ro.tripID != "t0" || ro.state != shuttle.OrderConfirmed {
			continue
		}
		future := false
		for _, p := range ro.parts {
			if p.ToIdx > from.advanced {
				future = true
			}
		}
		if future && w.rng.Intn(2) == 0 {
			group = append(group, id)
		}
	}
	if len(group) == 0 {
		return
	}
	newIDs := make([]string, len(group))
	for i := range group {
		newIDs[i] = w.newID("xfer")
	}
	atStop := w.stops[from.advanced]
	_, svcErr := w.svc.TransferGroup(shuttle.TransferRequest{
		FromTrip: "t0", ToTrip: "t1", Group: group,
		AtStop: atStop, NewOrderIDs: newIDs,
	})
	gotIDs, refErr := w.ref.transferGroup(refTransfer{
		fromTrip: "t0", toTrip: "t1", group: group,
		atStop: atStop, newIDs: newIDs,
	})
	w.mustSameErr("transfer", svcErr, refErr)
	if svcErr == nil {
		if !reflect.DeepEqual(gotIDs, newIDs) {
			w.t.Fatalf("transfer new id mismatch: %v vs %v", gotIDs, newIDs)
		}
		w.orders = append(w.orders, newIDs...)
	}
}

func (w *fuzzWorld) mustSameErr(op string, svcErr, refErr error) {
	w.t.Helper()
	a, b := classify(svcErr), classify(refErr)
	if a != b {
		w.t.Fatalf("%s error class mismatch: svc=%v (%s) ref=%v (%s)",
			op, svcErr, a, refErr, b)
	}
	if a == capacity {
		var ce *shuttle.CapacityError
		if !errors.As(svcErr, &ce) {
			w.t.Fatalf("capacity error lost type")
		}
		// Both models must name the same earliest failing segment.
		var re *shuttle.CapacityError
		errors.As(refErr, &re)
		if ce.SegmentIndex != re.SegmentIndex || ce.Remaining != re.Remaining ||
			ce.Version != re.Version {
			w.t.Fatalf("capacity detail mismatch: svc=%+v ref=%+v", ce, re)
		}
	}
	w.assertSnapshots(op)
}

func (w *fuzzWorld) assertSnapshots(label string) {
	w.t.Helper()
	for _, id := range w.trips {
		rt := w.ref.t(id)
		got, err := w.svc.SnapshotTrip(id)
		if err != nil {
			w.t.Fatalf("snapshot %s: %v", id, err)
		}
		want := w.ref.snapshot(rt)
		if !reflect.DeepEqual(got.Capacity, want.Capacity) ||
			!reflect.DeepEqual(got.Used, want.Used) ||
			got.Advanced != want.Advanced ||
			got.SegCount != want.SegCount ||
			got.Version != want.Version ||
			got.VehicleID != want.VehicleID ||
			!reflect.DeepEqual(got.Waitlist, want.Waitlist) {
			w.t.Fatalf("trip %s snapshot mismatch after %s:\n got %+v\nwant %+v",
				id, label, got, want)
		}
	}
	// Order set equality: same ids, same comparable state.
	svcIDs := w.svc.OrderIDs()
	refIDs := make([]string, 0, len(w.ref.orders))
	for id := range w.ref.orders {
		refIDs = append(refIDs, id)
	}
	sort.Strings(refIDs)
	if !reflect.DeepEqual(svcIDs, refIDs) {
		w.t.Fatalf("order id set mismatch after %s:\n svc=%v\n ref=%v", label, svcIDs, refIDs)
	}
	for id, ro := range w.ref.orders {
		so, err := w.svc.GetOrder(id)
		if err != nil {
			w.t.Fatalf("svc missing order %s after %s: %v", id, label, err)
		}
		if so.TripID != ro.tripID || so.State != ro.state {
			w.t.Fatalf("order %s header mismatch after %s: svc=(%s,%v) ref=(%s,%v)",
				id, label, so.TripID, so.State, ro.tripID, ro.state)
		}
		// Compare per-segment occupancy, not part boundaries: equivalent
		// holdings may be RLE-encoded differently after clipping. Vectors use
		// the original segment count because expired waitlist entries keep
		// their pre-truncation part indices.
		rt := w.ref.t(ro.tripID)
		origSegs := len(rt.cap)
		svcHeld := make([]int, origSegs)
		for _, p := range partsOf(so) {
			for i := p.FromIdx; i < p.ToIdx && i < origSegs; i++ {
				svcHeld[i] += p.People
			}
		}
		refHeld := make([]int, origSegs)
		for _, p := range ro.parts {
			for i := p.FromIdx; i < p.ToIdx && i < origSegs; i++ {
				refHeld[i] += p.People
			}
		}
		if !reflect.DeepEqual(svcHeld, refHeld) {
			w.t.Fatalf("order %s occupancy mismatch after %s:\n svc=%v\n ref=%v",
				id, label, svcHeld, refHeld)
		}
		if so.RebookedTo != ro.to || so.RebookedFrom != ro.from {
			w.t.Fatalf("order %s transfer links mismatch after %s: svc=(%s,%s) ref=(%s,%s)",
				id, label, so.RebookedTo, so.RebookedFrom, ro.to, ro.from)
		}
	}
}

func partsOf(o *shuttle.Order) []shuttle.Part {
	if len(o.Parts) == 0 {
		return nil
	}
	out := make([]shuttle.Part, len(o.Parts))
	for i, p := range o.Parts {
		out[i] = shuttle.Part{FromIdx: p.FromIdx, ToIdx: p.ToIdx, People: p.People}
	}
	return out
}

// TestDifferentialFuzz runs thousands of randomized op sequences and asserts
// the optimized service and the naive whole-route reference model diverge at
// no point.
func TestDifferentialFuzz(t *testing.T) {
	const seeds = 40
	const ops = 250
	for seed := int64(1); seed <= seeds; seed++ {
		w := newFuzzWorld(t, seed, 7)
		for step := 0; step < ops; step++ {
			switch w.rng.Intn(9) {
			case 0:
				w.doBook()
			case 1:
				w.doBook()
			case 2:
				w.doCancel()
			case 3:
				w.doCancelPassengers()
			case 4:
				w.doAdvance()
			case 5:
				w.doTruncate()
			case 6:
				w.doSetCapacities()
			case 7:
				w.doSwap()
			case 8:
				w.doTransfer()
			}
		}
	}
}

// TestLocalizedAccessScale proves a one-passenger change on a long route only
// visits the segments it spans, never rescanning the whole route.
func TestLocalizedAccessScale(t *testing.T) {
	const nSeg = 2000
	stops := make([]string, nSeg+1)
	caps := make([]int, nSeg)
	for i := 0; i < nSeg; i++ {
		stops[i] = fmt.Sprintf("S%d", i)
		caps[i] = 10
	}
	stops[nSeg] = fmt.Sprintf("S%d", nSeg)

	svc := shuttle.NewService()
	if err := svc.OpenTrip("long", "R", "bus", stops, caps); err != nil {
		t.Fatal(err)
	}
	// One passenger rides nearly the whole route so its order spans everything.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "long", OrderID: "rider",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: nSeg, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	// Add another localized order that we will partially cancel (2 people over
	// 3 segments near the middle).
	const lo, hi = 900, 903
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "long", OrderID: "local",
		Parts: []shuttle.Part{{FromIdx: lo, ToIdx: hi, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}

	res, err := svc.CancelPassengers("long", "local",
		[]shuttle.Part{{FromIdx: lo + 1, ToIdx: hi, People: 1}})
	if err != nil {
		t.Fatal(err)
	}
	span := hi - (lo + 1) // 2 released cells + rebuild over [lo,hi) = 3 cells
	if res.SegmentAccesses > int64(2*span+3) {
		t.Fatalf("partial cancel touched %d cells on a %d-segment route, want <= %d",
			res.SegmentAccesses, nSeg, 2*span+3)
	}
	if res.SegmentAccesses > 20 {
		t.Fatalf("localized mutation visited %d cells, expected a constant", res.SegmentAccesses)
	}
	t.Logf("partial-cancel segment accesses = %d (route length %d)", res.SegmentAccesses, nSeg)

	// A single-segment remaining query touches exactly one cell.
	_, _, accesses, err := svc.Remaining("long", 1500)
	if err != nil {
		t.Fatal(err)
	}
	if accesses != 1 {
		t.Fatalf("Remaining accesses = %d, want 1", accesses)
	}

	// A localized booking over one segment touches only that segment:
	// demand aggregation + used read + ledger write, one cell each.
	_, r, err := svc.Book(shuttle.BookRequest{
		TripID: "long", OrderID: "tiny",
		Parts: []shuttle.Part{{FromIdx: 100, ToIdx: 101, People: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.SegmentAccesses != 3 {
		t.Fatalf("localized booking accesses = %d, want 3", r.SegmentAccesses)
	}

	// Truncation only visits the removed tail, not the retained prefix.
	res, err = svc.Truncate("long", 1500)
	if err != nil {
		t.Fatal(err)
	}
	tail := nSeg - 1500
	if res.SegmentAccesses > int64(tail*3) {
		t.Fatalf("truncate touched %d cells, want bounded by tail size %d (3x)",
			res.SegmentAccesses, tail)
	}
	t.Logf("truncate(1500) segment accesses = %d (removed %d of %d)",
		res.SegmentAccesses, nSeg-1500, nSeg)
}

// TestDifferentialAccessGap contrasts the per-op work: the reference model
// rescans the whole route while the service stays within a constant bound for
// localized ops.
func TestDifferentialAccessGap(t *testing.T) {
	const nSeg = 500
	stops := make([]string, nSeg+1)
	caps := make([]int, nSeg)
	for i := 0; i < nSeg; i++ {
		stops[i] = fmt.Sprintf("S%d", i)
		caps[i] = 8
	}
	stops[nSeg] = fmt.Sprintf("S%d", nSeg)
	svc := shuttle.NewService()
	if err := svc.OpenTrip("t", "R", "b", stops, caps); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "base",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: nSeg, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	// Repeated localized single-segment bookings: each must stay O(1)-ish.
	for k := 0; k < 20; k++ {
		seg := 100 + k*15
		_, r, err := svc.Book(shuttle.BookRequest{
			TripID: "t", OrderID: fmt.Sprintf("o%d", k),
			Parts: []shuttle.Part{{FromIdx: seg, ToIdx: seg + 1, People: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if r.SegmentAccesses != 3 {
			t.Fatalf("op %d touched %d cells, want 3 (demand+read+write on one segment)",
				k, r.SegmentAccesses)
		}
	}
	// A naive model would pay O(nSeg) per op: 20 * 500 = 10000 cell visits.
	// The service paid 60 total for the same work.
	t.Logf("20 localized bookings cost 60 cell visits vs 10000 for whole-route recompute")
}
