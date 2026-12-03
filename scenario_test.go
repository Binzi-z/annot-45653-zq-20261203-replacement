package shuttle_test

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"example.com/feedback/task-45653"
)

func mustOpen(t *testing.T, s *shuttle.Service, id, route, vehicle string, stops []string, caps []int) {
	t.Helper()
	if err := s.OpenTrip(id, route, vehicle, stops, caps); err != nil {
		t.Fatalf("OpenTrip(%s): %v", id, err)
	}
}

func capErr(t *testing.T, err error) *shuttle.CapacityError {
	t.Helper()
	var ce *shuttle.CapacityError
	if !errors.As(err, &ce) {
		t.Fatalf("want *CapacityError, got %T %v", err, err)
	}
	return ce
}

func eq(t *testing.T, name string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("%s mismatch:\n got: %#v\nwant: %#v", name, got, want)
	}
}

func remaining(t *testing.T, s *shuttle.Service, trip string, seg, want int) {
	t.Helper()
	got, _, _, err := s.Remaining(trip, seg)
	if err != nil {
		t.Fatalf("Remaining: %v", err)
	}
	if got != want {
		t.Fatalf("Remaining seg %d = %d, want %d", seg, got, want)
	}
}

// The sample.json scenario: two segments, per-segment capacities, a transfer
// of the whole group at B and a vehicle capacity change on the late trip.
func TestSampleScenario(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	// Early bus has room for both members; late B->C starts tight at 2.
	mustOpen(t, svc, "early", "r1", "bus-1", stops, []int{3, 3})
	mustOpen(t, svc, "late", "r1", "bus-2", stops, []int{3, 2})

	// Two group members on the early trip, mirroring requests p1/p2.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "early", OrderID: "p1",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "early", OrderID: "p2",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	remaining(t, svc, "early", 0, 1) // 3 - 2
	remaining(t, svc, "early", 1, 0) // 3 - (2 + 1)

	// With the late bus at capacity 2 on B->C, transferring 3 people there
	// fails atomically and names segment B->C.
	if _, err := svc.Advance("early", 1); err != nil {
		t.Fatal(err)
	}
	_, err := svc.TransferGroup(shuttle.TransferRequest{
		FromTrip: "early", ToTrip: "late",
		Group: []string{"p1", "p2"}, AtStop: "B",
	})
	ce := capErr(t, err)
	eq(t, "failing segment", ce.SegmentIndex, 1)

	// Apply the sample's vehicleChange: late bus gets a bigger B->C capacity.
	if _, err := svc.SetCapacities("late", []int{3, 4}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.TransferGroup(shuttle.TransferRequest{
		FromTrip: "early", ToTrip: "late",
		Group: []string{"p1", "p2"}, AtStop: "B",
	})
	if err != nil {
		t.Fatalf("TransferGroup: %v", err)
	}
	if len(res.NewOrderIDs) != 2 {
		t.Fatalf("want 2 new orders, got %d", len(res.NewOrderIDs))
	}
	// Early keeps A->B occupancy (p1's 2 seats, settled) and frees B->C.
	remaining(t, svc, "early", 0, 1)
	remaining(t, svc, "early", 1, 3) // all 3 transferred away
	remaining(t, svc, "late", 1, 1)  // 4 - 3 transferred

	// Settled part of p1 is retained on the early trip, marked rebooked.
	got1, err := svc.GetOrder("p1")
	if err != nil {
		t.Fatal(err)
	}
	if got1.State != shuttle.OrderRebooked {
		t.Fatalf("p1 state = %v, want rebooked", got1.State)
	}
	if len(got1.Parts) != 1 || got1.Parts[0].From != "A" || got1.Parts[0].To != "B" {
		t.Fatalf("p1 retained parts = %+v, want A->B only", got1.Parts)
	}
	// p2 boarded at B, so it has no retained settled part and is fully moved.
	got2, _ := svc.GetOrder("p2")
	if got2.State != shuttle.OrderRebooked || len(got2.Parts) != 0 {
		t.Fatalf("p2 should be rebooked with no retained parts: %+v", got2)
	}
}

// Same-stop alighting and boarding share a stop but never a segment.
func TestSameStopAlightAndBoard(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C", "D"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{2, 2, 2})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "long",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 3, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	// At B the long group still occupies B->C and C->D. A group boarding at B
	// for B->C must fail (2/2 used)...
	_, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "short",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	})
	ce := capErr(t, err)
	eq(t, "failing segment", ce.SegmentIndex, 1)
	eq(t, "remaining on same version", ce.Remaining, 0)
	eq(t, "reported version", ce.Version, int64(2)) // fill already bumped to v2

	// ...but a group A->B alighting at B fits on segment 0 (2/2 used too, so no).
	// After one passenger of the long group cancels B->D, B->C frees up while
	// A->B keeps both seats: the boundary stop behaves half-open.
	if _, err := svc.CancelPassengers("t", "long",
		[]shuttle.Part{{FromIdx: 1, ToIdx: 3, People: 1}}); err != nil {
		t.Fatal(err)
	}
	remaining(t, svc, "t", 0, 0) // both seats A->B still held
	remaining(t, svc, "t", 1, 1) // one seat B->C freed
	remaining(t, svc, "t", 2, 1)

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "short",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	}); err != nil {
		t.Fatalf("boarding at B after alight freed B->C: %v", err)
	}
	remaining(t, svc, "t", 1, 0)
}

// A multi-part group is all-or-nothing: one failing segment rejects the lot
// and the error names the earliest failing segment.
func TestAtomicGroupBooking(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C", "D"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{5, 2, 5})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "fill",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	// Group of 4 split across boarding positions: A->C (4) needs B->C which
	// only has 0 left; C->D part is fine. Nothing may be held.
	_, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "grp",
		Parts: []shuttle.Part{
			{FromIdx: 0, ToIdx: 2, People: 4},
			{FromIdx: 2, ToIdx: 3, People: 4},
		},
	})
	ce := capErr(t, err)
	eq(t, "earliest failing segment", ce.SegmentIndex, 1)
	eq(t, "shortfall demand", ce.Demand, 4)
	eq(t, "remaining balance", ce.Remaining, 0)

	if _, err := svc.GetOrder("grp"); !errors.Is(err, shuttle.ErrNotFound) {
		t.Fatalf("rejected order must not exist, got %v", err)
	}
	remaining(t, svc, "t", 0, 5) // untouched
	remaining(t, svc, "t", 2, 5)
}

// Partial cancellation refunds exactly the segments the named passengers rode.
func TestPartialCancel(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C", "D"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{4, 4, 4})

	o, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "g",
		Parts: []shuttle.Part{
			{FromIdx: 0, ToIdx: 3, People: 3}, // 3 people A->D
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CancelPassengers("t", "g",
		[]shuttle.Part{{FromIdx: 1, ToIdx: 3, People: 2}}); err != nil {
		t.Fatal(err)
	}
	got, _ := svc.GetOrder(o.ID)
	// Remaining holding: 3 on A->B, 1 on B->C and C->D.
	want := []shuttle.OrderPart{
		{From: "A", To: "B", FromIdx: 0, ToIdx: 1, People: 3},
		{From: "B", To: "D", FromIdx: 1, ToIdx: 3, People: 1},
	}
	eq(t, "remaining parts", got.Parts, want)
	remaining(t, svc, "t", 0, 1)
	remaining(t, svc, "t", 1, 3)
	remaining(t, svc, "t", 2, 3)
}

// After departure, settled segments cannot be modified; cancelling at the
// stop just passed only releases the future segments.
func TestCancelJustAfterStop(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{3, 3})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "g",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Advance("t", 1); err != nil { // A->B driven
		t.Fatal(err)
	}
	// Attempting to release seats on the settled segment is refused.
	_, err := svc.CancelPassengers("t", "g",
		[]shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}})
	if !errors.Is(err, shuttle.ErrSettled) {
		t.Fatalf("want ErrSettled, got %v", err)
	}
	// Full cancel clips to the frontier: B->C released, A->B retained.
	if _, err := svc.CancelOrder("t", "g"); err != nil {
		t.Fatal(err)
	}
	remaining(t, svc, "t", 0, 1)
	remaining(t, svc, "t", 1, 3)
	got, _ := svc.GetOrder("g")
	if len(got.Parts) != 1 || got.Parts[0].From != "A" || got.Parts[0].To != "B" {
		t.Fatalf("retained settled part wrong: %+v", got.Parts)
	}
	if got.State == shuttle.OrderCancelled {
		t.Fatalf("order with settled occupancy must not be marked fully cancelled")
	}
}

// Concurrent bookings are serialized and the capacity ledger never exceeds
// the vehicle capacity.
func TestConcurrentBookings(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{10})

	const n = 40
	var wg sync.WaitGroup
	errs := make(chan error, n)
	oks := make(chan string, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := fmt.Sprintf("c-%02d", i)
			_, _, err := svc.Book(shuttle.BookRequest{
				TripID: "t", OrderID: id,
				Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
			})
			if err == nil {
				oks <- id
			} else {
				if !errors.Is(err, shuttle.ErrInvalid) {
					var ce *shuttle.CapacityError
					if !errors.As(err, &ce) {
						errs <- err
					}
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	close(oks)
	for err := range errs {
		t.Fatalf("unexpected concurrent error: %v", err)
	}
	accepted := 0
	for range oks {
		accepted++
	}
	eq(t, "accepted bookings", accepted, 10)
	remaining(t, svc, "t", 0, 0)
}

// Changing capacity up unlocks the waitlist deterministically; shrinking
// below held occupancy is refused.
func TestCapacityChangeAndWaitlist(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{2, 2})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "base",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	w1, r1, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w1", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	})
	if err != nil || !r1.Waiting {
		t.Fatalf("w1 should wait: %v", err)
	}
	w2, r2, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w2", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	})
	if err != nil || !r2.Waiting {
		t.Fatalf("w2 should wait: %v", err)
	}
	// Shrink below the 2 seats held on segment 0 -> refused, version unchanged.
	_, err = svc.SetCapacities("t", []int{1, 2})
	capErr(t, err)

	res, err := svc.SetCapacities("t", []int{3, 3})
	if err != nil {
		t.Fatal(err)
	}
	// FIFO: w1 fits first (needs seg0), then w2 (needs seg1).
	eq(t, "confirmed order", res.ConfirmedWaitlist, []string{"w1", "w2"})
	if w1.State != shuttle.OrderConfirmed || w2.State != shuttle.OrderConfirmed {
		t.Fatal("waitlisted orders not confirmed")
	}
	remaining(t, svc, "t", 0, 0) // 3 - base 2 - w1 1
	remaining(t, svc, "t", 1, 0) // 3 - base 2 - w2 1
}

// A waitlisted group spanning two segments is only confirmed once BOTH have
// room simultaneously — partial availability never partially books it.
func TestWaitlistSpanningTwoSegments(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C", "D"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{2, 2, 2})

	// Fill segment 1 fully; segments 0 and 2 stay free.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "block",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	_, r, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 3, People: 1}},
	})
	if err != nil || !r.Waiting {
		t.Fatalf("want waiting, got %v", err)
	}
	// Free segment 0 only: the spanning order still cannot confirm.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "tmp",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CancelOrder("t", "tmp"); err != nil {
		t.Fatal(err)
	}
	o, _ := svc.GetOrder("w")
	if o.State != shuttle.OrderWaiting {
		t.Fatalf("spanning order must stay waiting, state=%v", o.State)
	}
	// Free segment 1: now both segments of the span are available at once.
	if _, err := svc.CancelOrder("t", "block"); err != nil {
		t.Fatal(err)
	}
	o, _ = svc.GetOrder("w")
	if o.State != shuttle.OrderConfirmed {
		t.Fatalf("spanning order should confirm, state=%v", o.State)
	}
	remaining(t, svc, "t", 0, 1)
	remaining(t, svc, "t", 1, 1)
	remaining(t, svc, "t", 2, 1)
}

// Partial boarding: after advancing past a waitlisted order's boarding stop
// it expires, while the next queued order that still fits gets confirmed.
func TestPartialBoardingAfterAdvance(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{1, 1})

	// Segment 0 full; w-late boards at B (seg 1, also full), w-early at A.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "b0",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "b1",
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, r, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w-early", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 1}},
	}); err != nil || !r.Waiting {
		t.Fatal(err)
	}
	if _, r, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w-late", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 1, ToIdx: 2, People: 1}},
	}); err != nil || !r.Waiting {
		t.Fatal(err)
	}

	// b0 alights at B and releases seg0; advancing settles A->B. w-early's
	// boarding stop A was passed -> it expires. w-late then takes freed seg1.
	res, err := svc.CancelOrder("t", "b0")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.ExpiredWaitlist) != 0 {
		t.Fatalf("nothing should expire before advance: %v", res.ExpiredWaitlist)
	}
	res, err = svc.Advance("t", 1)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "expired", res.ExpiredWaitlist, []string{"w-early"})
	// w-late: seg1 freed by b1? No — b1 still rides. Free it, then the
	// remaining waitlist entry confirms deterministically.
	if _, err := svc.CancelOrder("t", "b1"); err != nil {
		t.Fatal(err)
	}
	o, _ := svc.GetOrder("w-late")
	if o.State != shuttle.OrderConfirmed {
		t.Fatalf("w-late should confirm after seg1 frees, state=%v", o.State)
	}
	o, _ = svc.GetOrder("w-early")
	if o.State != shuttle.OrderCancelled {
		t.Fatalf("w-early should be cancelled, state=%v", o.State)
	}
}

// Truncation after departure releases removed segments and processes the
// waitlist deterministically.
func TestTruncate(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C", "D"}
	mustOpen(t, svc, "t", "r", "bus", stops, []int{4, 4, 4})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "g",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 3, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, r, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 2, ToIdx: 3, People: 3}},
	}); err != nil || !r.Waiting {
		t.Fatal(err)
	}
	if _, err := svc.Advance("t", 1); err != nil {
		t.Fatal(err)
	}
	// Route now ends at C: segment C->D disappears. g keeps A->C; w reaches
	// past the new span and expires.
	res, err := svc.Truncate("t", 2)
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "expired after truncate", res.ExpiredWaitlist, []string{"w"})
	snap, _ := svc.SnapshotTrip("t")
	eq(t, "segCount", snap.SegCount, 2)
	eq(t, "used", snap.Used, []int{2, 2})
	o, _ := svc.GetOrder("g")
	if len(o.Parts) != 1 || o.Parts[0].To != "C" {
		t.Fatalf("g should be trimmed to A->C: %+v", o.Parts)
	}
	// Cannot truncate into settled segments.
	if _, err := svc.Truncate("t", 0); !errors.Is(err, shuttle.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}

// Concurrent transfers between the same two trips: at most one whole group
// moves; a losing group sees a capacity error and its source occupancy is
// untouched (rollback).
func TestConcurrentTransfer(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "early", "r", "b1", stops, []int{10, 4})
	mustOpen(t, svc, "late", "r", "b2", stops, []int{10, 2})

	for _, id := range []string{"g1", "g2"} {
		if _, _, err := svc.Book(shuttle.BookRequest{
			TripID: "early", OrderID: id,
			Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 2}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.Advance("early", 1); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	outcomes := make(chan error, 2)
	for _, id := range []string{"g1", "g2"} {
		wg.Add(1)
		go func(id string) {
			defer wg.Done()
			_, err := svc.TransferGroup(shuttle.TransferRequest{
				FromTrip: "early", ToTrip: "late",
				Group: []string{id}, AtStop: "B",
			})
			outcomes <- err
		}(id)
	}
	wg.Wait()
	close(outcomes)

	failures, successes := 0, 0
	var ce *shuttle.CapacityError
	for err := range outcomes {
		if err == nil {
			successes++
		} else {
			failures++
			if !errors.As(err, &ce) {
				t.Fatalf("transfer failure must be a capacity error: %v", err)
			}
		}
	}
	eq(t, "successes", successes, 1)
	eq(t, "failures", failures, 1)
	eq(t, "rollback failing segment", ce.SegmentIndex, 1)

	// Source trip: one group fully left B->C, the losing group kept its 2 seats.
	remaining(t, svc, "early", 1, 2) // cap 4 - 2 retained
	// Destination: 2/2 used by the winner.
	remaining(t, svc, "late", 1, 0)
	losing := "g2"
	if o, _ := svc.GetOrder("g1"); o.State == shuttle.OrderConfirmed {
		losing = "g1"
	}
	o, _ := svc.GetOrder(losing)
	if o.State != shuttle.OrderConfirmed {
		t.Fatalf("losing group %s must remain confirmed and in place", losing)
	}
}

// Failed transfer rolls back completely: no source seats released, no new
// orders, versions unchanged.
func TestTransferFailureRollback(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "early", "r", "b1", stops, []int{5, 5})
	mustOpen(t, svc, "late", "r", "b2", stops, []int{5, 1})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "early", OrderID: "g",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	snapBefore, _ := svc.SnapshotTrip("early")
	if _, err := svc.Advance("early", 1); err != nil {
		t.Fatal(err)
	}
	_, err := svc.TransferGroup(shuttle.TransferRequest{
		FromTrip: "early", ToTrip: "late",
		Group: []string{"g"}, AtStop: "B",
	})
	capErr(t, err)

	// Source occupancy before the frontier unchanged and g intact.
	early, _ := svc.SnapshotTrip("early")
	if early.Used[0] != snapBefore.Used[0] || early.Used[1] != 3 {
		t.Fatalf("source occupancy changed on rollback: %+v vs %+v", early.Used, snapBefore.Used)
	}
	o, _ := svc.GetOrder("g")
	if o.State != shuttle.OrderConfirmed {
		t.Fatalf("g must stay confirmed on rollback, state=%v", o.State)
	}
	late, _ := svc.SnapshotTrip("late")
	if late.Version != 1 {
		t.Fatalf("destination version must not advance on rollback, got %d", late.Version)
	}
}

// Vehicle swap exchanges capacity vectors but never moves seated groups.
func TestSwapVehicles(t *testing.T) {
	svc := shuttle.NewService()
	stops := []string{"A", "B", "C"}
	mustOpen(t, svc, "early", "r", "small", stops, []int{2, 2})
	mustOpen(t, svc, "late", "r", "big", stops, []int{8, 8})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "early", OrderID: "g",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 2, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	res, err := svc.SwapVehicles("early", "late")
	if err != nil {
		t.Fatal(err)
	}
	early, _ := svc.SnapshotTrip("early")
	late, _ := svc.SnapshotTrip("late")
	eq(t, "early capacity", early.Capacity, []int{8, 8})
	eq(t, "late capacity", late.Capacity, []int{2, 2})
	eq(t, "early vehicle", early.VehicleID, "big")
	eq(t, "early occupancy stays", early.Used, []int{2, 2})
	eq(t, "versions", res.Versions, map[string]int64{"early": 3, "late": 2})

	// Swapping back fails: the small bus (2) cannot take the late trip which
	// now holds 2 seats only — actually it fits. Force overflow instead:
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "late", OrderID: "h",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 2}},
	}); err != nil {
		t.Fatal(err)
	}
	// early now runs the big(8) bus holding 2; late runs small(2) holding 2.
	// A second swap puts small bus under early's 2 seats — exactly fits — so
	// add more occupancy to early first.
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "early", OrderID: "k",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 3}},
	}); err != nil {
		t.Fatal(err)
	}
	_, err = svc.SwapVehicles("early", "late")
	capErr(t, err)
}

// A waitlisted order can itself be cancelled: it leaves the FIFO queue and
// never gets confirmed later.
func TestCancelWaitingOrder(t *testing.T) {
	svc := shuttle.NewService()
	mustOpen(t, svc, "t", "r", "b", []string{"A", "B"}, []int{1})

	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "base",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	_, r, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w1", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	})
	if err != nil || !r.Waiting {
		t.Fatal(err)
	}
	if _, _, err = svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "w2", Waitlist: true,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.CancelOrder("t", "w1"); err != nil {
		t.Fatalf("cancel waiting: %v", err)
	}
	o, _ := svc.GetOrder("w1")
	if o.State != shuttle.OrderCancelled {
		t.Fatalf("w1 state = %v, want cancelled", o.State)
	}
	// Freeing the one seat confirms w2, skipping the removed w1.
	res, err := svc.CancelOrder("t", "base")
	if err != nil {
		t.Fatal(err)
	}
	eq(t, "waitlist confirmations", res.ConfirmedWaitlist, []string{"w2"})
}

// Optimistic version conflict is reported with the current version.
func TestVersionConflict(t *testing.T) {
	svc := shuttle.NewService()
	mustOpen(t, svc, "t", "r", "b", []string{"A", "B"}, []int{2})
	if _, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "a",
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err := svc.Book(shuttle.BookRequest{
		TripID: "t", OrderID: "b", ExpectedVersion: 1,
		Parts: []shuttle.Part{{FromIdx: 0, ToIdx: 1, People: 1}},
	})
	if !errors.Is(err, shuttle.ErrConflict) {
		t.Fatalf("want ErrConflict, got %v", err)
	}
}
