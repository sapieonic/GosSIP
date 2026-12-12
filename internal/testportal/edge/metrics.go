package edge

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	pmodel "github.com/prometheus/common/model"
)

// Scraper settings (§4.3).
const (
	MetricsInterval = 10 * time.Second // scraper period; Metrics reuses a snapshot this fresh
	MetricsKeep     = 30               // snapshots kept
	RecentWindow    = time.Minute      // "recent final responses"
)

// ParseMetrics reads a Prometheus text exposition and keeps the series of MetricsSnapshot.
func ParseMetrics(r io.Reader, at time.Time) (*MetricsSnapshot, error) {
	p := expfmt.NewTextParser(pmodel.UTF8Validation)
	fams, err := p.TextToMetricFamilies(r)
	if err != nil {
		return nil, fmt.Errorf("edge: metrics: %w", err)
	}
	s := &MetricsSnapshot{At: at, BuildInfo: map[string]string{}}
	for name, f := range fams {
		var dst *[]Sample
		switch name {
		case "sip_calls_active":
			dst = &s.CallsActive
		case "sip_trunk_up":
			dst = &s.TrunkUp
		case "sip_registration_state":
			dst = &s.RegistrationState
		case "sip_final_responses_total":
			dst = &s.FinalResponses
		case "sip_calls_ended_total":
			dst = &s.CallsEnded
		case "sip_callbacks_dropped_total":
			dst = &s.CallbacksDropped
		case "sip_media_ws_dropped_frames_total":
			dst = &s.MediaWSDroppedFrames
		case "sip_limit_refusals_total":
			dst = &s.LimitRefusals
		case "sip_trunks":
			dst = &s.Trunks
		case "sip_dids":
			dst = &s.DIDs
		case "sip_drain_state":
			if ms := f.GetMetric(); len(ms) > 0 {
				s.DrainState = value(ms[0])
			}
			continue
		case "gossip_build_info":
			if ms := f.GetMetric(); len(ms) > 0 {
				s.BuildInfo = labels(ms[0])
			}
			continue
		default:
			continue
		}
		for _, m := range f.GetMetric() {
			*dst = append(*dst, Sample{Labels: labels(m), Value: value(m)})
		}
		slices.SortFunc(*dst, func(a, b Sample) int { return strings.Compare(labelKey(a.Labels), labelKey(b.Labels)) })
	}
	return s, nil
}

func labels(m *dto.Metric) map[string]string {
	out := make(map[string]string, len(m.GetLabel()))
	for _, l := range m.GetLabel() {
		out[l.GetName()] = l.GetValue()
	}
	return out
}

func value(m *dto.Metric) float64 {
	switch {
	case m.Gauge != nil:
		return m.GetGauge().GetValue()
	case m.Counter != nil:
		return m.GetCounter().GetValue()
	case m.Untyped != nil:
		return m.GetUntyped().GetValue()
	}
	return 0
}

// labelKey is a stable key of a label set: sorted name=value pairs.
func labelKey(l map[string]string) string {
	keys := slices.Sorted(maps.Keys(l))
	var b strings.Builder
	for i, k := range keys {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(l[k])
	}
	return b.String()
}

// MetricsRing keeps the last snapshots, oldest first. Safe for concurrent use.
type MetricsRing struct {
	mu    sync.Mutex
	max   int
	snaps []MetricsSnapshot
}

// NewMetricsRing returns a ring of at most max snapshots.
func NewMetricsRing(maxSnaps int) *MetricsRing {
	if maxSnaps < 1 {
		maxSnaps = 1
	}
	return &MetricsRing{max: maxSnaps}
}

// Add appends s, dropping the oldest snapshot when full.
func (r *MetricsRing) Add(s MetricsSnapshot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.snaps) == r.max {
		r.snaps = slices.Delete(r.snaps, 0, 1)
	}
	r.snaps = append(r.snaps, s)
}

// All returns the snapshots, oldest first.
func (r *MetricsRing) All() []MetricsSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.snaps)
}

// Latest returns the newest snapshot.
func (r *MetricsRing) Latest() (MetricsSnapshot, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.snaps) == 0 {
		return MetricsSnapshot{}, false
	}
	return r.snaps[len(r.snaps)-1], true
}

// MetricsHistory is implemented by clients that keep a ring of snapshots (RealClient). The
// Status page uses it for "recent final responses"; without it the page shows totals only.
type MetricsHistory interface {
	MetricsHistory() []MetricsSnapshot // oldest first
}

// FinalResponseDeltas returns, per series of sip_final_responses_total, the increase between
// the newest snapshot of hist and the newest one at least window older (or the oldest one).
// Series that did not grow are left out. A counter that went down (an edge restart) counts
// from zero. hist is oldest first.
func FinalResponseDeltas(hist []MetricsSnapshot, window time.Duration) []Sample {
	if len(hist) < 2 {
		return nil
	}
	last := hist[len(hist)-1]
	base := hist[0]
	for _, s := range hist[:len(hist)-1] {
		if !s.At.After(last.At.Add(-window)) {
			base = s
		}
	}
	before := map[string]float64{}
	for _, s := range base.FinalResponses {
		before[labelKey(s.Labels)] = s.Value
	}
	var out []Sample
	for _, s := range last.FinalResponses {
		d := s.Value - before[labelKey(s.Labels)]
		if d < 0 {
			d = s.Value
		}
		if d > 0 {
			out = append(out, Sample{Labels: maps.Clone(s.Labels), Value: d})
		}
	}
	return out
}

// Metrics returns the newest snapshot if it is younger than MetricsInterval, else scrapes
// {ops}/metrics (at most 8 MiB) and adds the result to the ring.
func (c *RealClient) Metrics(ctx context.Context) (*MetricsSnapshot, error) {
	if c.ops == "" {
		return nil, ErrNoOps
	}
	if s, ok := c.ring.Latest(); ok && c.clock().Sub(s.At) < MetricsInterval {
		return &s, nil
	}
	return c.ScrapeOnce(ctx)
}

// ScrapeOnce scrapes the metrics now and adds the snapshot to the ring.
func (c *RealClient) ScrapeOnce(ctx context.Context) (*MetricsSnapshot, error) {
	c.scrape.Lock()
	defer c.scrape.Unlock()
	status, body, err := c.opsGet(ctx, "/metrics", MaxMetricsBody)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("edge: metrics: HTTP %d", status)
	}
	s, err := ParseMetrics(bytes.NewReader(body), c.clock())
	if err != nil {
		return nil, err
	}
	c.ring.Add(*s)
	return s, nil
}

// MetricsHistory returns the kept snapshots, oldest first.
func (c *RealClient) MetricsHistory() []MetricsSnapshot { return c.ring.All() }

// RunScraper scrapes every Options.ScrapeInterval (MetricsInterval) until ctx ends. It returns at once without an
// ops URL. Errors are skipped (the Status page shows its own).
func (c *RealClient) RunScraper(ctx context.Context) {
	if c.ops == "" {
		return
	}
	t := time.NewTicker(c.opts.ScrapeInterval)
	defer t.Stop()
	for {
		_, _ = c.ScrapeOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
