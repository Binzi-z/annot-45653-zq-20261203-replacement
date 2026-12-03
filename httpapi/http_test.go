package httpapi_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"example.com/feedback/task-45653"
	"example.com/feedback/task-45653/httpapi"
)

// testServer drives the router through a ResponseRecorder so the tests need
// no real socket (the sandbox forbids listening on a port).
type testServer struct {
	handler http.Handler
	base    string
	URL     string
}

func newTestServer(t *testing.T) (*testServer, *httpapi.Server) {
	t.Helper()
	srv := &httpapi.Server{Svc: shuttle.NewService()}
	return &testServer{handler: srv.NewRouter(), base: "", URL: ""}, srv
}

func (ts *testServer) url(path string) string { return ts.base + path }

func doJSON(t *testing.T, ts *testServer, method, url string, body any) (int, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	ts.handler.ServeHTTP(rec, req)
	raw := rec.Body.Bytes()
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("bad json %q: %v", raw, err)
		}
	}
	return rec.Code, out
}

// End-to-end drive of the exact scenario encoded in task/sample.json.
func TestHTTPSampleScenario(t *testing.T) {
	ts, _ := newTestServer(t)

	raw, err := os.ReadFile(filepath.Join("..", "task", "sample.json"))
	if err != nil {
		t.Fatal(err)
	}
	var sample struct {
		Stops    []string `json:"stops"`
		Capacity []int    `json:"capacity"`
		Requests []struct {
			ID     string `json:"id"`
			From   string `json:"from"`
			To     string `json:"to"`
			People int    `json:"people"`
		} `json:"requests"`
		Revision struct {
			Transfer struct {
				FromTrip string   `json:"fromTrip"`
				ToTrip   string   `json:"toTrip"`
				Group    []string `json:"group"`
				AtStop   string   `json:"atStop"`
			} `json:"transfer"`
			VehicleChange struct {
				Trip     string `json:"trip"`
				Capacity []int  `json:"capacity"`
			} `json:"vehicleChange"`
		} `json:"revision"`
	}
	if err := json.Unmarshal(raw, &sample); err != nil {
		t.Fatal(err)
	}

	// Open both trips on the same route. The early trip must seat both initial
	// requests (B->C needs 3); the late trip opens at the sample's tight
	// capacity so the transfer initially cannot fit.
	openCaps := map[string][]int{
		"early": {sample.Capacity[0], sample.Capacity[1] + 1}, // [3,3]
		"late":  {sample.Capacity[0], sample.Capacity[1]},     // [3,2]
	}
	for _, trip := range []string{"early", "late"} {
		status, body := doJSON(t, ts, http.MethodPost, ts.URL+"/trips", map[string]any{
			"tripId":    trip,
			"routeId":   "route-1",
			"vehicleId": "bus-" + trip,
			"stops":     sample.Stops,
			"capacity":  openCaps[trip],
		})
		if status != http.StatusCreated {
			t.Fatalf("open %s: status %d body %v", trip, status, body)
		}
	}

	// Book every sample request on the early trip.
	for _, rq := range sample.Requests {
		status, body := doJSON(t, ts, http.MethodPost, ts.URL+"/trips/early/book", map[string]any{
			"id": rq.ID,
			"requests": []map[string]any{
				{"from": rq.From, "to": rq.To, "people": rq.People},
			},
		})
		if status != http.StatusCreated {
			t.Fatalf("book %s: status %d body %v", rq.ID, status, body)
		}
	}

	// Remaining on segment 1 (B->C) is 0: both groups fill the 2 seats.
	status, body := doJSON(t, ts, http.MethodGet, ts.URL+"/trips/early/remaining/1", nil)
	if status != http.StatusOK || body["remaining"].(float64) != 0 {
		t.Fatalf("remaining seg1: %d %v", status, body)
	}
	if body["segmentAccesses"].(float64) != 1 {
		t.Fatalf("remaining query must touch 1 cell, got %v", body["segmentAccesses"])
	}

	// A further booking fails with the earliest shortfall and same-version balance.
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/trips/early/book", map[string]any{
		"id": "extra",
		"requests": []map[string]any{
			{"from": "A", "to": "C", "people": 1},
		},
	})
	if status != http.StatusConflict {
		t.Fatalf("want 409, got %d %v", status, body)
	}
	if body["error"] != "capacity" || body["segmentIndex"].(float64) != 1 ||
		body["remaining"].(float64) != 0 {
		t.Fatalf("capacity error detail wrong: %v", body)
	}

	// Advance to B, then the first transfer attempt fails atomically.
	if status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/trips/early/advance",
		map[string]any{"segments": 1}); status != http.StatusOK {
		t.Fatalf("advance: %d %v", status, body)
	}
	tr := sample.Revision.Transfer
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/transfers", map[string]any{
		"fromTrip": tr.FromTrip, "toTrip": tr.ToTrip,
		"group": tr.Group, "atStop": tr.AtStop,
	})
	if status != http.StatusConflict || body["error"] != "capacity" {
		t.Fatalf("transfer should fail on capacity: %d %v", status, body)
	}

	// Apply the sample's vehicleChange verbatim; its B->C capacity of 2 still
	// cannot take all 3 transferred passengers, so the retry must fail again
	// atomically, proving the earlier failure left no partial state.
	vc := sample.Revision.VehicleChange
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/trips/"+vc.Trip+"/capacity",
		map[string]any{"capacity": vc.Capacity})
	if status != http.StatusOK {
		t.Fatalf("vehicle change: %d %v", status, body)
	}
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/transfers", map[string]any{
		"fromTrip": tr.FromTrip, "toTrip": tr.ToTrip,
		"group": tr.Group, "atStop": tr.AtStop,
	})
	if status != http.StatusConflict || body["error"] != "capacity" {
		t.Fatalf("second transfer should still fail on sample capacity: %d %v", status, body)
	}
	// Enlarge B->C once more; now the whole-group transfer commits.
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/trips/late/capacity",
		map[string]any{"capacity": []int{3, 4}})
	if status != http.StatusOK {
		t.Fatalf("second capacity change: %d %v", status, body)
	}
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/transfers", map[string]any{
		"fromTrip": tr.FromTrip, "toTrip": tr.ToTrip,
		"group": tr.Group, "atStop": tr.AtStop,
	})
	if status != http.StatusOK {
		t.Fatalf("transfer: %d %v", status, body)
	}
	newIDs, _ := body["newOrderIds"].([]any)
	if len(newIDs) != 2 {
		t.Fatalf("want 2 new orders, got %v", body)
	}

	// Early trip retains the settled A->B segment; late carries both groups on B->C.
	_, early := doJSON(t, ts, http.MethodGet, ts.URL+"/trips/early", nil)
	segs := early["segments"].([]any)
	seg0 := segs[0].(map[string]any)
	seg1 := segs[1].(map[string]any)
	if seg0["used"].(float64) != 2 || seg1["used"].(float64) != 0 {
		t.Fatalf("early occupancy after transfer wrong: %v", segs)
	}
	_, late := doJSON(t, ts, http.MethodGet, ts.URL+"/trips/late", nil)
	lsegs := late["segments"].([]any)
	if lsegs[1].(map[string]any)["used"].(float64) != 3 {
		t.Fatalf("late B->C must hold 3: %v", lsegs)
	}
}

// Settled-segment mutations are refused over HTTP with a 409.
func TestHTTPSettledRefusal(t *testing.T) {
	ts, _ := newTestServer(t)

	stops := []string{"A", "B", "C"}
	if status, body := doJSON(t, ts, http.MethodPost, ts.URL+"/trips", map[string]any{
		"tripId": "t", "routeId": "r", "vehicleId": "b",
		"stops": stops, "capacity": []int{3, 3},
	}); status != http.StatusCreated {
		t.Fatalf("open: %d %v", status, body)
	}
	if status, body := doJSON(t, ts, http.MethodPost, ts.URL+"/trips/t/book", map[string]any{
		"id": "g",
		"requests": []map[string]any{
			{"from": "A", "to": "C", "people": 2},
		},
	}); status != http.StatusCreated {
		t.Fatalf("book: %d %v", status, body)
	}
	if status, _ := doJSON(t, ts, http.MethodPost, ts.URL+"/trips/t/advance",
		map[string]any{"segments": 1}); status != http.StatusOK {
		t.Fatalf("advance failed")
	}
	// Releasing a settled segment is a conflict.
	status, body := doJSON(t, ts, http.MethodPost, ts.URL+"/trips/t/passengers/g", map[string]any{
		"parts": []map[string]any{{"from": "A", "to": "B", "people": 1}},
	})
	if status != http.StatusConflict || body["error"] != "settled" {
		t.Fatalf("want settled conflict, got %d %v", status, body)
	}
	// A future-segment partial cancel works.
	status, body = doJSON(t, ts, http.MethodPost, ts.URL+"/trips/t/passengers/g", map[string]any{
		"parts": []map[string]any{{"from": "B", "to": "C", "people": 1}},
	})
	if status != http.StatusOK {
		t.Fatalf("future cancel: %d %v", status, body)
	}
}

// Unknown routes and methods get proper status codes instead of panics.
func TestHTTPErrors(t *testing.T) {
	ts, _ := newTestServer(t)

	status, body := doJSON(t, ts, http.MethodGet, ts.URL+"/trips/missing/remaining/0", nil)
	if status != http.StatusNotFound || body["error"] != "not-found" {
		t.Fatalf("want 404 not-found, got %d %v", status, body)
	}
	status, _ = doJSON(t, ts, http.MethodPost, ts.URL+"/trips", map[string]any{
		"tripId": "bad", "routeId": "r", "vehicleId": "b",
		"stops": []string{"A"}, "capacity": []int{},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("want 400 for malformed trip, got %d", status)
	}
}
