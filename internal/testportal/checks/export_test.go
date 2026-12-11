package checks

import (
	"bytes"
	"flag"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite testdata/*.golden")

var exportT = time.Date(2026, 12, 10, 10, 15, 0, 0, time.UTC)

func exportFixture() (Meta, []Run) {
	m := Meta{Trunk: "vobiz-mumbai-1", Provider: "VoBiz", Date: "2026-12-10", Tester: "Asha R",
		Version: "v0.4.0", BootID: "boot_01KBZ3", SettingsJSON: `{"host":"x.sip.vobiz.ai","auth":{"mode":"digest","password":"[redacted]"}}`}
	runs := []Run{
		{ID: "r1", CheckID: IDBusy, Number: "+919990000002", CallID: "call_01BUSY", StartedAt: exportT,
			Observed: "busy / null / 486 / 17 / remote / false; ring 6210 ms, talk 0 ms", Verdict: VerdictPass,
			VerdictAt: exportT.Add(time.Minute), Notes: "Reason: Q.850;cause=17 | as expected\nsecond line", Auto: AutoResult{State: AutoMatch}},
		{ID: "r2", CheckID: IDAnswer, CallID: "call_01OLD", StartedAt: exportT, Verdict: VerdictFail, VerdictAt: exportT.Add(time.Minute), Notes: "one-way"},
		{ID: "r3", CheckID: IDAnswer, CallID: "call_01NEW", StartedAt: exportT.Add(time.Hour), Verdict: VerdictPass, VerdictAt: exportT.Add(2 * time.Hour),
			Observed: "completed / null / - / - / local / true"},
		{ID: "r4", CheckID: IDAnswer, CallID: "call_01NOVERDICT", StartedAt: exportT.Add(3 * time.Hour)},
		{ID: "r5", CheckID: IDInboundRouted, CallID: "call_01IN", StartedAt: exportT, Verdict: VerdictSetting, VerdictAt: exportT, Notes: "DID came as 91… <b>not bold</b> [not a link](https://evil.example)"},
		{ID: "r6", CheckID: IDInboundTimeout, CallID: "call_01TO", StartedAt: exportT, Verdict: VerdictAction, VerdictAt: exportT, Observed: "no_answer / offer_timeout / 480 / - / system / false"},
		{ID: "r7", CheckID: IDNoAnswer, Number: "+919990000003", StartedAt: exportT}, // not dialled yet: no call
	}
	return m, runs
}

func TestExportMarkdownGolden(t *testing.T) {
	m, runs := exportFixture()
	got := ExportMarkdown(m, runs)
	const golden = "testdata/export.golden.md"
	if *update {
		if err := os.WriteFile(golden, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("export differs from %s (go test -update to rewrite):\n%s", golden, got)
	}
}

func TestExportMarkdownRows(t *testing.T) {
	m, runs := exportFixture()
	lines := strings.Split(string(ExportMarkdown(m, runs)), "\n")
	if lines[0] != "Trunk: vobiz-mumbai-1  Provider: VoBiz  Date: 2026-12-10  Tested by: Asha R  GosSIP version / boot id: v0.4.0 / boot_01KBZ3" {
		t.Fatalf("header = %q", lines[0])
	}
	if lines[2] != TableHeader {
		t.Fatalf("table header = %q", lines[2])
	}
	table := lines[4 : 4+26]
	for i, l := range table {
		// Every row has 6 cells (escaped pipes do not count) and the §5 row's first three.
		n := strings.Count(strings.ReplaceAll(l, `\|`, ""), "|")
		if n != 7 {
			t.Errorf("row %d has %d pipes: %s", i, n, l)
		}
		r := rows[i]
		if !strings.HasPrefix(l, "| "+r.Num+" | "+r.Check+" | ") {
			t.Errorf("row %d = %s, want §5 row %+v", i, l, r)
		}
	}
	busy := table[16]
	for _, want := range []string{`Q.850;cause=17 \| as expected<br>second line`, "call_01BUSY 2026-12-10T10:15:00Z", "| pass: Reason"} {
		if !strings.Contains(busy, want) {
			t.Errorf("busy row lacks %q: %s", want, busy)
		}
	}
	answer := table[13]
	if !strings.Contains(answer, "call_01NEW") || strings.Contains(answer, "call_01OLD") || strings.Contains(answer, "call_01NOVERDICT") {
		t.Errorf("answer row does not use the latest run with a verdict: %s", answer)
	}
	inbound := table[23]
	if !strings.Contains(inbound, "Inbound routed: setting: DID came as 91…") {
		t.Errorf("inbound row: %s", inbound)
	}
	// Notes are in the Result column only, not repeated under Observed.
	for _, row := range []string{busy, inbound} {
		cells := strings.Split(strings.ReplaceAll(row, `\|`, "¦"), " | ")
		if len(cells) != 6 || strings.Contains(cells[3], "notes") || strings.Contains(cells[3], "as expected") || strings.Contains(cells[3], "DID came") {
			t.Errorf("notes outside the Result column: %q", cells)
		}
	}
	if !strings.Contains(inbound, "<br>Inbound offer timeout: ") || strings.Contains(inbound, "Inbound rejected:") {
		t.Errorf("inbound row does not join the runs of its checks: %s", inbound)
	}
	if table[0] != "| 2.1 | Auth: IP or digest, 401/407, realm, algorithm, `uri=` form | one challenge, realm checked | | | |" {
		t.Errorf("unfilled row = %s", table[0])
	}
	if !strings.Contains(string(ExportMarkdown(m, runs)), "Settings to push for this trunk:\n\n```json\n{\"host\"") {
		t.Error("settings block missing")
	}
}

func TestEscapeCell(t *testing.T) {
	for in, want := range map[string]string{
		"a|b":        `a\|b`,
		"a\nb":       "a<br>b",
		"a\r\nb\rc":  "a<br>b<br>c",
		"plain text": "plain text",
		// No HTML, links, images, code spans or emphasis from tester or edge text.
		`<img src=x onerror=alert(1)>`:  `&lt;img src=x onerror=alert\(1\)&gt;`,
		"<https://evil.example>":        "&lt;https://evil.example&gt;",
		"[click](https://evil.example)": `\[click\]\(https://evil.example\)`,
		"![x](y)":                       `!\[x\]\(y\)`,
		"*bold* `code` _em_ a\\b &amp;": "\\*bold\\* \\`code\\` \\_em\\_ a\\\\b &amp;amp;",
		"call_01KBZ no_answer":          "call_01KBZ no_answer",
		"line one\n<b>two</b>":          "line one<br>&lt;b&gt;two&lt;/b&gt;",
	} {
		if got := EscapeCell(in); got != want {
			t.Errorf("EscapeCell(%q) = %q, want %q", in, got, want)
		}
	}
	m := Meta{Trunk: "t1\n| x", Provider: "<script>x</script>", Tester: "[me](https://evil.example)", SettingsJSON: "```\nevil"}
	out := string(ExportMarkdown(m, nil))
	if !strings.HasPrefix(out, `Trunk: t1 \| x  Provider: &lt;script&gt;x&lt;/script&gt;  Date: ______  Tested by: \[me\]\(https://evil.example\)  `) {
		t.Fatalf("header not kept on one line: %q", strings.SplitN(out, "\n", 2)[0])
	}
	if strings.Count(out, "```") != 2 {
		t.Fatalf("settings broke out of the fence:\n%s", out)
	}
}

func TestExportJSONRoundTrip(t *testing.T) {
	m, runs := exportFixture()
	b, err := ExportJSON(m, runs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"check_id": "busy"`)) || !bytes.Contains(b, []byte(`"row": "2.14"`)) {
		t.Fatalf("export lacks fields:\n%s", b)
	}
	gm, gr, err := ParseJSON(b)
	if err != nil {
		t.Fatal(err)
	}
	if gm != m {
		t.Fatalf("meta = %+v", gm)
	}
	if !reflect.DeepEqual(gr, runs) {
		t.Fatalf("runs differ:\n got %+v\nwant %+v", gr, runs)
	}
	if _, _, err := ParseJSON([]byte("{")); err == nil {
		t.Fatal("broken JSON accepted")
	}
}
