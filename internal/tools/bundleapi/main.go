// Command bundleapi bundles api/openapi.yaml and its external JSON Schemas into one OpenAPI
// document with only local references. It is run by go generate in internal/control/api.
//
//	go run ./internal/tools/bundleapi -in api/openapi.yaml -out internal/control/api/openapi.bundled.yaml
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"

	"github.com/sapieonic/gossip/internal/apibundle"
)

func main() {
	in := flag.String("in", "api/openapi.yaml", "root OpenAPI document")
	out := flag.String("out", "", "output file (default: standard output)")
	flag.Parse()
	if err := run(*in, *out); err != nil {
		fmt.Fprintln(os.Stderr, "bundleapi:", err)
		os.Exit(1)
	}
}

func run(in, out string) error {
	b, err := apibundle.Bundle(in)
	if err != nil {
		return err
	}
	if out == "" {
		_, err = os.Stdout.Write(b)
		return err
	}
	// Leave the file untouched when nothing changed, so its modification time stays put.
	if old, err := os.ReadFile(out); err == nil && bytes.Equal(old, b) { //nolint:gosec // developer-supplied path
		return nil
	}
	return os.WriteFile(out, b, 0o644) //nolint:gosec // a source file checked into the repository
}
