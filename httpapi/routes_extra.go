package httpapi

import (
	"encoding/json"
	"net/http"
	"strconv"

	"example.com/feedback/task-45653"
)

func fmtSscan(s string, out *int) (int, error) {
	v, err := strconv.Atoi(s)
	if err != nil {
		return 0, err
	}
	*out = v
	return v, nil
}

// transferBody is the revision.transfer shape from task/sample.json.
type transferBody struct {
	FromTrip string   `json:"fromTrip"`
	ToTrip   string   `json:"toTrip"`
	Group    []string `json:"group"`
	AtStop   string   `json:"atStop"`
}

type swapBody struct {
	TripA string `json:"tripA"`
	TripB string `json:"tripB"`
}

// Transfer handles POST /transfers: a whole-group rebook between two trips.
func (s *Server) Transfer(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body transferBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.Svc.TransferGroup(shuttle.TransferRequest{
		FromTrip: body.FromTrip,
		ToTrip:   body.ToTrip,
		Group:    body.Group,
		AtStop:   body.AtStop,
	})
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"newOrderIds":       res.NewOrderIDs,
		"versions":          res.Versions,
		"segmentAccesses":   res.SegmentAccesses,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}

// Swap handles POST /swaps: exchange vehicles between two same-route trips.
func (s *Server) Swap(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body swapBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, err)
		return
	}
	res, err := s.Svc.SwapVehicles(body.TripA, body.TripB)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"versions":          res.Versions,
		"segmentAccesses":   res.SegmentAccesses,
		"confirmedWaitlist": res.ConfirmedWaitlist,
		"expiredWaitlist":   res.ExpiredWaitlist,
	})
}
