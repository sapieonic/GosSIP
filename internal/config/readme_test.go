package config

import (
	"bufio"
	"bytes"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// updateDocs rewrites the configuration table in README.md from Describe:
//
//	go test ./internal/config -run TestReadmeConfigTable -update
var updateDocs = flag.Bool("update", false, "rewrite the README configuration table from Describe()")

const (
	readmePath     = "../../README.md"
	envExamplePath = "../../deploy/gossip.env.example"
	tableStart     = "<!-- config-table:start -->"
	tableEnd       = "<!-- config-table:end -->"
)

// renderConfigTable renders Describe() as the Markdown table kept in README.md.
func renderConfigTable() string {
	var b strings.Builder
	b.WriteString("| Variable | Default | Required | Description |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, v := range Describe() {
		def := "—"
		if v.Default != "" {
			def = "`" + v.Default + "`"
		}
		req := "no"
		if v.Required {
			req = "**yes**"
		}
		desc := strings.ReplaceAll(v.Description, "|", `\|`)
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", v.Name, def, req, desc)
	}
	return b.String()
}

// TestReadmeConfigTable fails when the table between the config-table markers in
// README.md differs from Describe(). Run with -update to rewrite it.
func TestReadmeConfigTable(t *testing.T) {
	readme, err := os.ReadFile(readmePath)
	if err != nil {
		t.Fatal(err)
	}
	start := bytes.Index(readme, []byte(tableStart))
	end := bytes.Index(readme, []byte(tableEnd))
	if start < 0 || end < start {
		t.Fatalf("README.md must contain %s followed by %s", tableStart, tableEnd)
	}
	bodyStart := start + len(tableStart)
	want := "\n" + renderConfigTable()
	got := string(readme[bodyStart:end])
	if got == want {
		return
	}
	if *updateDocs {
		out := append([]byte{}, readme[:bodyStart]...)
		out = append(out, want...)
		out = append(out, readme[end:]...)
		if err := os.WriteFile(readmePath, out, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Logf("rewrote the configuration table in %s", filepath.Clean(readmePath))
		return
	}
	t.Errorf("README.md configuration table is out of date; run\n"+
		"  go test ./internal/config -run TestReadmeConfigTable -update\n"+
		"--- got\n%s--- want\n%s", got, want)
}

// TestEnvExampleLoads keeps deploy/gossip.env.example a valid configuration.
func TestEnvExampleLoads(t *testing.T) {
	f, err := os.Open(envExamplePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	env := map[string]string{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			t.Fatalf("%s:%d: not KEY=VALUE", envExamplePath, n)
		}
		if _, dup := env[k]; dup {
			t.Errorf("%s:%d: %s set twice", envExamplePath, n, k)
		}
		env[k] = v
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(lookup(env)); err != nil {
		t.Fatalf("%s does not load:\n%v", envExamplePath, err)
	}
	for k := range env {
		if !strings.HasPrefix(k, Prefix) {
			t.Errorf("%s: %s is not a GosSIP variable", envExamplePath, k)
		}
	}
}
