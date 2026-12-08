package api

import (
	"bytes"
	_ "embed"
)

//go:embed openapi.bundled.yaml
var bundledSpec []byte

// Spec returns a copy of the bundled OpenAPI 3.1 document (YAML). It has no external
// references, so libopenapi and libopenapi-validator can load it without a file system.
func Spec() []byte { return bytes.Clone(bundledSpec) }
