package checks

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"
	"unicode"
)

// SettingsHeading introduces the settings JSON block of §5.
const SettingsHeading = "Settings to push for this trunk:"

// pick returns the run the export uses for a check: the latest run with a verdict, else the
// latest run.
func pick(runs []Run, checkID string) (Run, bool) {
	var latest, verdict *Run
	for i := range runs {
		r := &runs[i]
		if r.CheckID != checkID {
			continue
		}
		if latest == nil || !r.StartedAt.Before(latest.StartedAt) {
			latest = r
		}
		if r.Verdict != "" && (verdict == nil || !r.VerdictAt.Before(verdict.VerdictAt)) {
			verdict = r
		}
	}
	switch {
	case verdict != nil:
		return *verdict, true
	case latest != nil:
		return *latest, true
	}
	return Run{}, false
}

// EscapeCell makes text safe for one Markdown table cell: pipes become \|, line breaks
// <br> (the only HTML in a cell is that <br>), and the text cannot add HTML, links or
// emphasis (see escapeInline).
func EscapeCell(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = escapeInline(l)
	}
	return strings.Join(lines, "<br>")
}

// escapeInline neutralises Markdown and HTML in text from testers and the edge (notes,
// observed values, header fields): & < > become entities, so no tag or autolink survives;
// \ | [ ] ( ) * ` are backslash-escaped, so no link, code span or emphasis starts; an
// underscore is escaped unless it is inside a word (call_01…, no_answer stay readable),
// where Markdown never takes it for emphasis.
func escapeInline(s string) string {
	var b strings.Builder
	r := []rune(s)
	word := func(i int) bool {
		return i >= 0 && i < len(r) && (unicode.IsLetter(r[i]) || unicode.IsDigit(r[i]))
	}
	for i, c := range r {
		switch c {
		case '&':
			b.WriteString("&amp;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '\\', '|', '[', ']', '(', ')', '*', '`':
			b.WriteByte('\\')
			b.WriteRune(c)
		case '_':
			if !word(i-1) || !word(i+1) {
				b.WriteByte('\\')
			}
			b.WriteRune(c)
		default:
			b.WriteRune(c)
		}
	}
	return b.String()
}

// headerField keeps a header value on one line, escaped like a cell.
func headerField(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "______"
	}
	return escapeInline(s)
}

func evidenceCell(r Run) string {
	var p []string
	if r.CallID != "" {
		p = append(p, r.CallID)
	}
	if !r.StartedAt.IsZero() {
		p = append(p, r.StartedAt.UTC().Format(time.RFC3339))
	}
	return strings.Join(p, " ")
}

func resultCell(r Run) string {
	s := r.Verdict
	if r.Notes != "" {
		if s != "" {
			s += ": "
		}
		s += r.Notes
	}
	return s
}

// ExportMarkdown writes the results in the exact format of docs/spike-checklist.md §5: the
// header line, the table with all 26 rows in order (rows no check fills stay empty), then the
// settings JSON block (m.SettingsJSON, password already redacted by the caller).
func ExportMarkdown(m Meta, runs []Run) []byte {
	var b bytes.Buffer
	b.WriteString("Trunk: " + headerField(m.Trunk) + "  Provider: " + headerField(m.Provider) +
		"  Date: " + headerField(m.Date) + "  Tested by: " + headerField(m.Tester) +
		"  GosSIP version / boot id: " + headerField(m.Version) + " / " + headerField(m.BootID) + "\n\n")
	b.WriteString(TableHeader + "\n" + tableSeparator + "\n")
	for _, r := range rows {
		var filling []Check
		for _, e := range catalogue {
			if e.check.Row == r.Num && e.check.RowCheck == r.Check {
				filling = append(filling, e.check)
			}
		}
		var obs, ev, res []string
		for _, c := range filling {
			run, ok := pick(runs, c.ID)
			if !ok {
				continue
			}
			prefix := ""
			if len(filling) > 1 {
				prefix = c.Title + ": "
			}
			// The tester's notes go in the Result column only (with the verdict).
			for _, cell := range []struct {
				list *[]string
				text string
			}{{&obs, run.Observed}, {&ev, evidenceCell(run)}, {&res, resultCell(run)}} {
				if cell.text != "" {
					*cell.list = append(*cell.list, prefix+EscapeCell(cell.text))
				}
			}
		}
		cells := []string{r.Num, r.Check, r.Assumption, strings.Join(obs, "<br>"), strings.Join(ev, "<br>"), strings.Join(res, "<br>")}
		b.WriteString("|")
		for _, c := range cells {
			if c == "" {
				b.WriteString(" |")
				continue
			}
			b.WriteString(" " + c + " |")
		}
		b.WriteString("\n")
	}
	settings := strings.TrimSpace(m.SettingsJSON)
	if settings == "" {
		settings = "{}"
	}
	settings = strings.ReplaceAll(settings, "```", "` ` `") // cannot end the fence
	b.WriteString("\n" + SettingsHeading + "\n\n```json\n" + settings + "\n```\n")
	return b.Bytes()
}

// ExportMeta and ExportRun are the JSON export's shapes (snake_case keys).
type ExportMeta struct {
	Trunk        string `json:"trunk"`
	Provider     string `json:"provider"`
	Date         string `json:"date"`
	Tester       string `json:"tester"`
	Version      string `json:"version"`
	BootID       string `json:"boot_id"`
	SettingsJSON string `json:"settings_json"`
}

type ExportRun struct {
	ID        string     `json:"id"`
	CheckID   string     `json:"check_id"`
	Row       string     `json:"row"`
	RowCheck  string     `json:"row_check"`
	Number    string     `json:"number"`
	CallID    string     `json:"call_id"`
	Verdict   string     `json:"verdict"`
	Notes     string     `json:"notes"`
	Tester    string     `json:"tester"`
	StartedAt time.Time  `json:"started_at"`
	VerdictAt *time.Time `json:"verdict_at"`
	Auto      ExportAuto `json:"auto"`
	Observed  string     `json:"observed"`
	// RejectStatus (inbound_rejected) and DTMFDigits (dtmf) are what the run expected.
	RejectStatus int    `json:"reject_status,omitempty"`
	DTMFDigits   string `json:"dtmf_digits,omitempty"`
}

type ExportAuto struct {
	State string `json:"state"`
	Field string `json:"field,omitempty"`
	Want  string `json:"want,omitempty"`
	Got   string `json:"got,omitempty"`
}

// ExportDoc is the whole JSON export.
type ExportDoc struct {
	Meta ExportMeta  `json:"meta"`
	Runs []ExportRun `json:"runs"`
}

// ExportJSON writes every run with every field, plus the meta.
func ExportJSON(m Meta, runs []Run) ([]byte, error) {
	doc := ExportDoc{Meta: ExportMeta(m), Runs: make([]ExportRun, 0, len(runs))}
	for _, r := range runs {
		er := ExportRun{ID: r.ID, CheckID: r.CheckID, Number: r.Number, CallID: r.CallID, Verdict: r.Verdict,
			Notes: r.Notes, Tester: r.Tester, StartedAt: r.StartedAt, Observed: r.Observed,
			Auto:         ExportAuto{State: string(r.Auto.State), Field: r.Auto.Field, Want: r.Auto.Want, Got: r.Auto.Got},
			RejectStatus: r.RejectStatus, DTMFDigits: r.DTMFDigits}
		if c, _, ok := Lookup(r.CheckID); ok {
			er.Row, er.RowCheck = c.Row, c.RowCheck
		}
		if !r.VerdictAt.IsZero() {
			t := r.VerdictAt
			er.VerdictAt = &t
		}
		doc.Runs = append(doc.Runs, er)
	}
	return json.MarshalIndent(doc, "", "  ")
}

// ParseJSON reads an export written by ExportJSON back into a meta and runs.
func ParseJSON(b []byte) (Meta, []Run, error) {
	var doc ExportDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		return Meta{}, nil, err
	}
	runs := make([]Run, 0, len(doc.Runs))
	for _, er := range doc.Runs {
		r := Run{ID: er.ID, CheckID: er.CheckID, Number: er.Number, CallID: er.CallID, Verdict: er.Verdict,
			Notes: er.Notes, Tester: er.Tester, StartedAt: er.StartedAt, Observed: er.Observed,
			Auto:         AutoResult{State: AutoState(er.Auto.State), Field: er.Auto.Field, Want: er.Auto.Want, Got: er.Auto.Got},
			RejectStatus: er.RejectStatus, DTMFDigits: er.DTMFDigits}
		if er.VerdictAt != nil {
			r.VerdictAt = *er.VerdictAt
		}
		runs = append(runs, r)
	}
	return Meta(doc.Meta), runs, nil
}
