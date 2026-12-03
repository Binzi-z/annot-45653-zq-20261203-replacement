// Package httpapi exposes the shuttle reservation service as a JSON HTTP API.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"example.com/feedback/task-45653"
)

// Server wires a *shuttle.Service to HTTP handlers.
type Server struct {
	Svc *shuttle.Service
}

// NewRouter returns the configured mux.
func (s *Server) NewRouter() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/health", s.health)
	mux.HandleFunc("/trips", s.trips)
	mux.HandleFunc("/trips/", s.tripRoutes)
	mux.HandleFunc("/transfers", s.Transfer)
	mux.HandleFunc("/swaps", s.Swap)
	return mux
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---- DTOs mirror the task/sample.json naming ----

type openTripReq struct {
	TripID    string   `json:"tripId"`
	RouteID   string   `json:"routeId"`
	VehicleID string   `json:"vehicleId"`
	Stops     []string `json:"stops"`
	Capacity  []int    `json:"capacity"`
}

type partDTO struct {
	From   string `json:"from"`
	To     string `json:"to"`
	People int    `json:"people"`
}

type bookReq struct {
	ID              string    `json:"id"`
	Requests        []partDTO `json:"requests"`
	Waitlist        bool      `json:"waitlist"`
	ExpectedVersion int64     `json:"expectedVersion,omitempty"`
}

type transferReq struct {
	FromTrip string   `json:"fromTrip"`
	ToTrip   string   `json:"toTrip"`
	Group    []string `json:"group"`
	AtStop   string   `json:"atStop"`
}

type vehicleChangeReq struct {
	TripID   string `json:"trip"`
	Capacity []int  `json:"capacity"`
}

type cancelPassengersReq struct {
	Parts []partDTO `json:"parts"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	kind := "internal"
	switch {
	case errors.Is(err, shuttle.ErrInvalid):
		status, kind = http.StatusBadRequest, "invalid"
	case errors.Is(err, shuttle.ErrNotFound):
		status, kind = http.StatusNotFound, "not-found"
	case errors.Is(err, shuttle.ErrSettled):
		status, kind = http.StatusConflict, "settled"
	case errors.Is(err, shuttle.ErrImmutable):
		status, kind = http.StatusConflict, "immutable"
	case errors.Is(err, shuttle.ErrConflict):
		status, kind = http.StatusPreconditionFailed, "version-conflict"
	}
	var ce *shuttle.CapacityError
	if errors.As(err, &ce) {
		status = http.StatusConflict
		writeJSON(w, status, map[string]any{
			"error":        "capacity",
			"tripId":       ce.TripID,
			"segmentIndex": ce.SegmentIndex,
			"from":         ce.FromStop,
			"to":           ce.ToStop,
			"remaining":    ce.Remaining,
			"demand":       ce.Demand,
			"capacity":     ce.Capacity,
			"version":      ce.Version,
			"message":      ce.Error(),
		})
		return
	}
	writeJSON(w, status, map[string]string{"error": kind, "message": err.Error()})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

func (s *Server) trips(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ids := s.Svc.TripIDs()
		out := make([]map[string]any, 0, len(ids))
		for _, id := range ids {
			snap, err := s.Svc.SnapshotTrip(id)
			if err != nil {
				writeError(w, err)
				return
			}
			out = append(out, snapToJSON(snap))
		}
		writeJSON(w, http.StatusOK, map[string]any{"trips": out})
	case http.MethodPost:
		var req openTripReq
		if err := decode(r, &req); err != nil {
			writeJSON(w, http.StatusBadRequest, err)
			return
		}
		if err := s.Svc.OpenTrip(req.TripID, req.RouteID, req.VehicleID, req.Stops, req.Capacity); err != nil {
			writeError(w, err)
			return
		}
		snap, _ := s.Svc.SnapshotTrip(req.TripID)
		writeJSON(w, http.StatusCreated, snapToJSON(snap))
	default:
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func snapToJSON(snap shuttle.Snapshot) map[string]any {
	segments := make([]map[string]any, snap.SegCount)
	used := make([]int, snap.SegCount)
	copy(used, snap.Used)
	for i := 0; i < snap.SegCount; i++ {
		segments[i] = map[string]any{
			"index":     i,
			"from":      snap.Stops[i],
			"to":        snap.Stops[i+1],
			"capacity":  snap.Capacity[i],
			"used":      snap.Used[i],
			"remaining": snap.Capacity[i] - snap.Used[i],
		}
	}
	return map[string]any{
		"tripId":    snap.ID,
		"routeId":   snap.RouteID,
		"vehicleId": snap.VehicleID,
		"stops":     snap.Stops,
		"segments":  segments,
		"advanced":  snap.Advanced,
		"segCount":  snap.SegCount,
		"version":   snap.Version,
		"waitlist":  snap.Waitlist,
	}
}

// tripRoutes handles /trips/{tripId}/...
func (s *Server) tripRoutes(w http.ResponseWriter, r *http.Request) {
	// Path shape: /trips/{tripId}[/{action}[/{arg}]]
	path := r.URL.Path[len("/trips/"):]
	var tripID, action, arg string
	if i := indexByte(path, '/'); i >= 0 {
		tripID, path = path[:i], path[i+1:]
		if i := indexByte(path, '/'); i >= 0 {
			action, arg = path[:i], path[i+1:]
		} else {
			action = path
		}
	} else {
		tripID = path
	}

	switch action {
	case "":
		s.getTrip(w, r, tripID)
	case "book":
		s.book(w, r, tripID)
	case "cancel":
		s.cancel(w, r, tripID, arg)
	case "passengers":
		// /trips/{id}/passengers/{orderId}
		s.cancelPassengers(w, r, tripID, arg)
	case "advance":
		s.advance(w, r, tripID)
	case "truncate":
		s.truncate(w, r, tripID)
	case "capacity":
		s.setCapacity(w, r, tripID)
	case "remaining":
		s.remaining(w, r, tripID, arg)
	default:
		http.NotFound(w, r)
	}
}

func indexByte(s string, b byte) int {
	for i := 0; i < len(s); i++ {
		if s[i] == b {
			return i
		}
	}
	return -1
}

func (s *Server) getTrip(w http.ResponseWriter, r *http.Request, tripID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	snap, err := s.Svc.SnapshotTrip(tripID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, snapToJSON(snap))
}

func (s *Server) book(w http.ResponseWriter, r *http.Request, tripID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req bookReq
	if err := decode(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	nameParts := make([]shuttle.NamePart, len(req.Requests))
	for i, p := range req.Requests {
		nameParts[i] = shuttle.NamePart{From: p.From, To: p.To, People: p.People}
	}
	parts, err := s.Svc.ResolveParts(tripID, nameParts)
	if err != nil {
		writeError(w, err)
		return
	}
	order, res, err := s.Svc.Book(shuttle.BookRequest{
		TripID:          tripID,
		OrderID:         req.ID,
		Parts:           parts,
		Waitlist:        req.Waitlist,
		ExpectedVersion: req.ExpectedVersion,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	status := http.StatusCreated
	resp := map[string]any{
		"orderId":         order.ID,
		"tripId":          tripID,
		"state":           order.State.String(),
		"waiting":         res.Waiting,
		"version":         res.Version,
		"segmentAccesses": res.SegmentAccesses,
	}
	if res.Waiting {
		status = http.StatusAccepted
	}
	if len(res.ConfirmedWaitlist) > 0 || len(res.ExpiredWaitlist) > 0 {
		resp["confirmedWaitlist"] = res.ConfirmedWaitlist
		resp["expiredWaitlist"] = res.ExpiredWaitlist
	}
	writeJSON(w, status, resp)
}

func (s *Server) cancel(w http.ResponseWriter, r *http.Request, tripID, orderID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	res, err := s.Svc.CancelOrder(tripID, orderID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cancelled":         orderID,
		"version":           res.Version,
		"segmentAccesses":   res.SegmentAccesses,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}

func (s *Server) cancelPassengers(w http.ResponseWriter, r *http.Request, tripID, orderID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req cancelPassengersReq
	if err := decode(r, &req); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	nameParts := make([]shuttle.NamePart, len(req.Parts))
	for i, p := range req.Parts {
		nameParts[i] = shuttle.NamePart{From: p.From, To: p.To, People: p.People}
	}
	parts, err := s.Svc.ResolveParts(tripID, nameParts)
	if err != nil {
		writeError(w, err)
		return
	}
	res, err := s.Svc.CancelPassengers(tripID, orderID, parts)
	if err != nil {
		writeError(w, err)
		return
	}
	order, _ := s.Svc.GetOrder(orderID)
	resp := map[string]any{
		"orderId":         orderID,
		"state":           order.State.String(),
		"version":         res.Version,
		"segmentAccesses": res.SegmentAccesses,
	}
	if len(order.Parts) > 0 {
		resp["remainingParts"] = order.Parts
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) advance(w http.ResponseWriter, r *http.Request, tripID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Segments int `json:"segments"`
	}
	if err := decode(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.Svc.Advance(tripID, body.Segments)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tripId":            tripID,
		"version":           res.Version,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}

func (s *Server) truncate(w http.ResponseWriter, r *http.Request, tripID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		SegCount int `json:"segCount"`
	}
	if err := decode(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.Svc.Truncate(tripID, body.SegCount)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tripId":            tripID,
		"segCount":          body.SegCount,
		"version":           res.Version,
		"segmentAccesses":   res.SegmentAccesses,
		"cancelledOrders":   res.CancelledOrders,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}

func (s *Server) setCapacity(w http.ResponseWriter, r *http.Request, tripID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Capacity []int `json:"capacity"`
	}
	if err := decode(r, &body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.Svc.SetCapacities(tripID, body.Capacity)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"tripId":            tripID,
		"version":           res.Version,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}

func (s *Server) remaining(w http.ResponseWriter, r *http.Request, tripID, segArg string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var seg int
	if _, err := fmtSscan(segArg, &seg); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	remaining, version, accesses, err := s.Svc.Remaining(tripID, seg)
	if err != nil {
		writeError(w, err)
		return
	}
	stops, _ := s.Svc.TripStops(tripID)
	writeJSON(w, http.StatusOK, map[string]any{
		"tripId":          tripID,
		"segmentIndex":    seg,
		"from":            stops[seg],
		"to":              stops[seg+1],
		"remaining":       remaining,
		"version":         version,
		"segmentAccesses": accesses,
	})
}
