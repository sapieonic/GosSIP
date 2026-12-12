package telemetry

import (
	"flag"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite docs/metrics.md from the metric table")

var manifestPath = filepath.Join("..", "..", "docs", "metrics.md")

// TestManifest fails if docs/metrics.md differs from the table. Regenerate with
// go test ./internal/telemetry -run TestManifest -update.
func TestManifest(t *testing.T) {
	got := RenderManifest()
	if *update {
		if err := os.WriteFile(manifestPath, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	if string(want) != got {
		t.Fatalf("%s is stale: run go test ./internal/telemetry -run TestManifest -update", manifestPath)
	}
}

var (
	nameRE  = regexp.MustCompile(`^(sip|gossip)_[a-z][a-z0-9_]*[a-z0-9]$`)
	labelRE = regexp.MustCompile(`^[a-z][a-z_]*[a-z]$`)
	// braceUnitRE is a UCUM annotation: Mimir adds no suffix for it.
	braceUnitRE = regexp.MustCompile(`^\{[a-z]+\}$`)
)

// High-cardinality or personal data must never be a label.
var forbiddenLabels = []string{"call_id", "callid", "from", "to", "number", "uri", "ip", "user", "event_id", "nonce"}

// trunkLabelled are the metrics that may carry a trunk label. Trunk ids are
// chosen by consumers but capped (MAX_TRUNKS per consumer, default 50), so a
// trunk label multiplies a family by at most that; keep it off per-call and
// per-frame families with other unbounded-ish labels.
var trunkLabelled = map[string]bool{
	"sip_trunk_up":                     true,
	"sip_register_failures_total":      true,
	"sip_registration_state":           true,
	"sip_invites_total":                true,
	"sip_final_responses_total":        true,
	"sip_rtp_packets_received_total":   true,
	"sip_rtp_packets_sent_total":       true,
	"sip_rtp_packets_lost_total":       true,
	"sip_rtp_jitter_seconds":           true,
	"sip_trunk_probes_total":           true,
	"sip_trunk_probe_seconds":          true,
	"sip_post_dial_delay_seconds":      true,
	"sip_answer_delay_seconds":         true,
	"sip_setup_to_first_audio_seconds": true,
	"sip_call_rtp_loss_ratio":          true,
	"sip_call_rtp_max_jitter_seconds":  true,
}

// processPrefixes are the name prefixes of process-level families that are
// gossip_ rather than sip_: build info, OTLP export health, process and runtime
// gauges.
var processPrefixes = []string{"gossip_build_info", "gossip_otel_", "gossip_process_", "gossip_go_"}

func isProcessFamily(name string) bool {
	return slices.ContainsFunc(processPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

func TestTableInvariants(t *testing.T) {
	seen := map[string]bool{}
	for _, d := range Definitions() {
		if seen[d.Name] {
			t.Errorf("%s: duplicate name", d.Name)
		}
		seen[d.Name] = true
		if !nameRE.MatchString(d.Name) {
			t.Errorf("%s: bad name", d.Name)
		}
		if d.Help == "" || d.Unit == "" {
			t.Errorf("%s: help and unit are required", d.Name)
		}
		if strings.HasPrefix(d.Name, "gossip_") != isProcessFamily(d.Name) {
			t.Errorf("%s: only process-level families (%v) are not sip_", d.Name, processPrefixes)
		}
		if d.Name != "gossip_build_info" && (len(d.Labels) == 0 || d.Labels[0] != LabelConsumer) {
			t.Errorf("%s: consumer must be the first label", d.Name)
		}
		if slices.Contains(d.Labels, LabelTrunk) && !trunkLabelled[d.Name] {
			t.Errorf("%s: trunk label only on the metrics listed in trunkLabelled", d.Name)
		}
		labels := map[string]bool{}
		for _, l := range d.Labels {
			if !labelRE.MatchString(l) || labels[l] || slices.Contains(forbiddenLabels, l) {
				t.Errorf("%s: bad, duplicate or forbidden label %q", d.Name, l)
			}
			labels[l] = true
		}
		isTotal := strings.HasSuffix(d.Name, "_total")
		if (d.Kind == Counter || d.Kind == ObservedCounter) != isTotal {
			t.Errorf("%s: counters and only counters end in _total", d.Name)
		}
		if d.Kind == Histogram {
			if len(d.Buckets) == 0 || !slices.IsSorted(d.Buckets) {
				t.Errorf("%s: histogram needs sorted buckets", d.Name)
			}
		} else if d.Buckets != nil {
			t.Errorf("%s: buckets on a non-histogram", d.Name)
		}
		// Units Mimir turns into suffixes must already be in the name (design §5), and
		// unit 1 (which makes a gauge _ratio) is for ratio histograms only.
		base := strings.TrimSuffix(d.Name, "_total")
		if (d.Unit == "s") != strings.HasSuffix(base, "_seconds") {
			t.Errorf("%s: unit s and only unit s ends in _seconds", d.Name)
		}
		if (d.Unit == "By") != strings.HasSuffix(base, "_bytes") {
			t.Errorf("%s: unit By and only unit By ends in _bytes", d.Name)
		}
		if d.Unit == "1" && (d.Kind != Histogram || !strings.HasSuffix(d.Name, "_ratio")) {
			t.Errorf("%s: unit 1 only on _ratio histograms", d.Name)
		}
		if d.Unit != "s" && d.Unit != "By" && d.Unit != "1" && !braceUnitRE.MatchString(d.Unit) {
			t.Errorf("%s: unit %q is not s, By, 1 or a {annotation}", d.Name, d.Unit)
		}
	}
	// The names the brief asks for, with their brief labels.
	brief := map[string][]string{
		"sip_calls_active":                    {LabelConsumer},
		"sip_invites_total":                   {LabelConsumer, LabelDirection, LabelResult},
		"sip_final_responses_total":           {LabelConsumer, LabelCode},
		"sip_trunk_up":                        {LabelConsumer},
		"sip_register_failures_total":         {LabelConsumer},
		"sip_rtp_packets_lost_total":          {LabelConsumer},
		"sip_rtp_jitter_seconds":              {LabelConsumer},
		"sip_media_ws_dropped_frames_total":   {LabelConsumer},
		"sip_recording_upload_failures_total": {LabelConsumer},
		"sip_unknown_source_drops_total":      {LabelConsumer},
	}
	defs := Definitions()
	for name, want := range brief {
		i := slices.IndexFunc(defs, func(d Def) bool { return d.Name == name })
		if i < 0 {
			t.Errorf("brief metric %s missing", name)
			continue
		}
		for _, l := range want {
			if !slices.Contains(defs[i].Labels, l) {
				t.Errorf("%s: missing label %s", name, l)
			}
		}
	}
}

func TestDefinitionsIsACopy(t *testing.T) {
	d := Definitions()
	d[0].Labels[0] = "x"
	d[0].Name = "x"
	if Definitions()[0].Labels[0] != LabelConsumer || Definitions()[0].Name == "x" {
		t.Fatal("Definitions exposes the table")
	}
}
