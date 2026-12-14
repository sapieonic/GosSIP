package control

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// The admin token kept in the unexported field of the authenticator never prints, with
// any fmt verb or through slog's text handler (ADR 0040).
func TestAuthenticatorNeverPrintsToken(t *testing.T) {
	a := &authenticator{consumers: testConsumers(), admin: tokAdmin}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("x", "auth", a)
	for _, s := range []string{fmt.Sprintf("%v", a), fmt.Sprintf("%+v", a), fmt.Sprintf("%#v", a), fmt.Sprint(a), buf.String()} {
		if strings.Contains(s, tokAdmin) || strings.Contains(s, tokAgency) {
			t.Errorf("token printed: %s", s)
		}
	}
}
