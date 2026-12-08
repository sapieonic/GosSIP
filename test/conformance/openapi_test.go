package conformance

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pb33f/libopenapi"
	"github.com/pb33f/libopenapi/datamodel"

	"github.com/sapieonic/gossip/internal/apibundle"
	"github.com/sapieonic/gossip/internal/contract"
	controlapi "github.com/sapieonic/gossip/internal/control/api"
)

func TestOpenAPIDocument(t *testing.T) {
	t.Run("bundled_model", func(t *testing.T) {
		o, err := contract.ControlAPI()
		if err != nil {
			t.Fatal(err)
		}
		if v := o.Model().Version; !strings.HasPrefix(v, "3.1.") {
			t.Fatalf("openapi version %q, want 3.1.x", v)
		}
		if err := o.ValidateDocument(); err != nil {
			t.Fatal(err)
		}
		if o.Model().Paths == nil || o.Model().Paths.PathItems.Len() == 0 {
			t.Fatal("no paths in the bundled document")
		}
		if o.Model().Webhooks == nil || o.Model().Webhooks.Len() == 0 {
			t.Fatal("no webhooks in the bundled document")
		}
	})

	t.Run("bundle_has_only_local_refs", func(t *testing.T) {
		for i, line := range strings.Split(string(controlapi.Spec()), "\n") {
			_, ref, ok := strings.Cut(line, "$ref")
			if !ok {
				continue
			}
			ref = strings.Trim(strings.TrimSpace(strings.TrimLeft(ref, `":`)), `'"{} `)
			if ref != "" && !strings.HasPrefix(ref, "#/") {
				t.Errorf("line %d: non-local $ref %q", i+1, ref)
			}
		}
	})

	t.Run("source_model", func(t *testing.T) {
		abs, err := filepath.Abs(filepath.Join(apiDir, "openapi.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		src, err := os.ReadFile(abs)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := libopenapi.NewDocumentWithConfiguration(src, &datamodel.DocumentConfiguration{
			BasePath:            filepath.Dir(abs),
			SpecFilePath:        filepath.Base(abs),
			AllowFileReferences: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := doc.BuildV3Model(); err != nil {
			t.Fatalf("building the source model: %v", err)
		}
	})

	t.Run("bundle_up_to_date", func(t *testing.T) {
		fresh, err := apibundle.Bundle(filepath.Join(apiDir, "openapi.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(fresh, controlapi.Spec()) {
			t.Fatal("internal/control/api/openapi.bundled.yaml is stale: run `make generate`")
		}
	})
}
