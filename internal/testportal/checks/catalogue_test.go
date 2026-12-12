package checks

import (
	"os"
	"strings"
	"testing"
)

// checklistSection5 reads docs/spike-checklist.md and returns the §5 header line and table
// lines (header row first).
func checklistSection5(t *testing.T) (string, []string) {
	t.Helper()
	b, err := os.ReadFile("../../../docs/spike-checklist.md")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(b), "\n")
	start := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "## 5.") {
			start = i
			break
		}
	}
	if start < 0 {
		t.Fatal("no §5 in docs/spike-checklist.md")
	}
	var header string
	var table []string
	for _, l := range lines[start+1:] {
		if strings.HasPrefix(l, "## ") {
			break
		}
		if strings.HasPrefix(l, "Trunk: ") && header == "" {
			header = l
		}
		if strings.HasPrefix(l, "|") {
			table = append(table, l)
		} else if len(table) > 0 {
			break
		}
	}
	return header, table
}

func cells(line string) []string {
	parts := strings.Split(strings.Trim(line, "|"), "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

// TestRowsMatchChecklist is the drift guard of §4.11: the catalogue's §5 rows and header
// must equal docs/spike-checklist.md.
func TestRowsMatchChecklist(t *testing.T) {
	header, table := checklistSection5(t)
	if len(table) < 2 {
		t.Fatalf("§5 table not found: %q", table)
	}
	if table[0] != TableHeader {
		t.Fatalf("header row:\n got %s\nwant %s", TableHeader, table[0])
	}
	if table[1] != tableSeparator {
		t.Fatalf("separator = %q", table[1])
	}
	docRows := table[2:]
	if len(docRows) != 26 || len(rows) != 26 {
		t.Fatalf("doc has %d rows, catalogue %d; want 26", len(docRows), len(rows))
	}
	for i, l := range docRows {
		c := cells(l)
		want := Row{c[0], c[1], c[2]}
		if rows[i] != want {
			t.Errorf("row %d:\n got %+v\nwant %+v", i, rows[i], want)
		}
	}
	wantHeader := "Trunk: ______  Provider: ______  Date: ______  Tested by: ______  GosSIP version / boot id: ______"
	if header != wantHeader {
		t.Fatalf("§5 header line changed: %q", header)
	}
	// An export with no runs reproduces the §5 table itself.
	exp := strings.Split(string(ExportMarkdown(Meta{}, nil)), "\n")
	if !strings.HasPrefix(exp[0], "Trunk: ______  Provider: ______  Date: ______  Tested by: ______  GosSIP version / boot id: ______") {
		t.Fatalf("export header = %q", exp[0])
	}
	if got := strings.Join(exp[2:2+len(table)], "\n"); got != strings.Join(table, "\n") {
		t.Fatalf("empty export table differs from §5:\n%s\n---\n%s", got, strings.Join(table, "\n"))
	}
}

func TestCatalogue(t *testing.T) {
	cat := Catalogue()
	if len(cat) != 13 {
		t.Fatalf("%d checks, want 13", len(cat))
	}
	if err := Validate(); err != nil {
		t.Fatal(err)
	}
	ids, err := MappingRowIDs()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range cat {
		if seen[c.ID] {
			t.Errorf("duplicate id %s", c.ID)
		}
		seen[c.ID] = true
		if len(c.MappingRows) == 0 || len(c.Expect.Outcomes) == 0 || c.Expect.Text == "" || c.Title == "" {
			t.Errorf("%s is incomplete: %+v", c.ID, c)
		}
		for _, id := range c.MappingRows {
			if !ids[id] {
				t.Errorf("%s: no failure-mapping row %s", c.ID, id)
			}
		}
		_, p, ok := Lookup(c.ID)
		if !ok || p.How == "" || p.Dial == (p.Policy != "") {
			t.Errorf("%s: plan %+v", c.ID, p)
		}
		if (c.Direction == "inbound") != (p.Policy != "") {
			t.Errorf("%s: direction %s with plan %+v", c.ID, c.Direction, p)
		}
	}
	if _, _, ok := Lookup("nope"); ok {
		t.Fatal("unknown check found")
	}
	// Copies do not share memory with the catalogue.
	cat[1].Expect.Outcomes[0].SIPStatuses[0] = 1
	if c, _, _ := Lookup(IDBusy); c.Expect.Outcomes[0].SIPStatuses[0] != 486 {
		t.Fatal("Catalogue returned shared slices")
	}
	c, _, _ := Lookup(IDInboundRejected)
	if got := WithRejectStatus(c, 603).Expect.Outcomes[0].SIPStatuses; len(got) != 1 || got[0] != 603 {
		t.Fatalf("WithRejectStatus = %v", got)
	}
}
