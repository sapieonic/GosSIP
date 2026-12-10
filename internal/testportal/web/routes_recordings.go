package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/sapieonic/gossip/internal/testportal/edge"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

// routesRecordings registers the Recordings pages (§4.9). WP2.
func (s *Server) routesRecordings() {
	s.page("GET /recordings", s.recordingsList)
	s.page("GET /recordings/{call_id}", s.recordingOpen)
}

// recordingRow is one recording callback received.
type recordingRow struct {
	CallID, Status, FailureReason string
	DurationMS, SizeBytes         *int64
	Truncated                     bool
	At                            time.Time
	Seq                           uint64
}

// recordingCallback is the part of a recording callback the list shows. The bucket and key
// are not shown: the tester opens the file through the edge's presigned redirect.
type recordingCallback struct {
	Recording struct {
		Status        string `json:"status"`
		FailureReason string `json:"failure_reason"`
		DurationMS    *int64 `json:"duration_ms"`
		SizeBytes     *int64 `json:"size_bytes"`
		Truncated     bool   `json:"truncated"`
	} `json:"recording"`
}

func (s *Server) recordingsList(w http.ResponseWriter, r *http.Request) {
	var rows []recordingRow
	for _, c := range s.d.Store.Calls(false, 0) {
		_, evs, ok := s.d.Store.Call(c.ID)
		if !ok {
			continue
		}
		for _, e := range evs {
			if e.Kind != model.EventCallback || e.Name != "recording" || !e.Trusted {
				continue
			}
			row := recordingRow{CallID: c.ID, At: e.At, Seq: e.Seq, Status: "?"}
			var cb recordingCallback
			if json.Unmarshal(e.Raw, &cb) == nil {
				row.Status, row.FailureReason = cb.Recording.Status, cb.Recording.FailureReason
				row.DurationMS, row.SizeBytes, row.Truncated = cb.Recording.DurationMS, cb.Recording.SizeBytes, cb.Recording.Truncated
			}
			rows = append(rows, row)
		}
	}
	slices.SortFunc(rows, func(a, b recordingRow) int { return b.At.Compare(a.At) })
	s.render(w, r, "recordings", "index", rows)
}

type recordingErrorPage struct {
	CallID  string
	Message string
	Answer  *edgeAnswer
}

// recordingOpen asks the edge for the recording without following its redirect and sends
// the browser to the presigned https URL. The URL is never logged, stored or rendered.
func (s *Server) recordingOpen(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("call_id")
	if !edge.CallIDPattern.MatchString(id) {
		s.renderError(w, r, http.StatusNotFound, "not a call id")
		return
	}
	loc, x, err := s.d.Edge.RecordingLocation(r.Context(), id)
	if err != nil {
		s.auditEdge(r, "recording.open", x, err, slog.String("call_id", id))
		status := http.StatusBadGateway
		if x.Status == http.StatusNotFound || x.Status == http.StatusConflict {
			status = x.Status
		}
		s.renderStatus(w, r, status, "recordings", "error", recordingErrorPage{CallID: id, Answer: answerOf(x),
			Message: "The edge has no recording to hand out for this call (yet)."})
		return
	}
	if !httpsLocation(loc) {
		s.auditEdge(r, "recording.open", x, err, slog.String("call_id", id), slog.String("problem", "location_not_https"))
		x.RespBody = nil
		s.renderStatus(w, r, http.StatusBadGateway, "recordings", "error", recordingErrorPage{CallID: id, Answer: answerOf(x),
			Message: "The edge answered 302 with a Location that is not an https URL; the portal does not follow it."})
		return
	}
	s.auditEdge(r, "recording.open", x, err, slog.String("call_id", id))
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Location", loc)
	w.WriteHeader(http.StatusFound)
}

// httpsLocation reports whether loc is an absolute https URL without userinfo: the only
// kind of Location the portal hands to the browser.
func httpsLocation(loc string) bool {
	u, err := url.Parse(loc)
	if err != nil {
		return false
	}
	if u.Scheme != "https" || u.Host == "" || u.User != nil { // guard:M21 only an https Location goes to the browser
		return false
	}
	return true
}
