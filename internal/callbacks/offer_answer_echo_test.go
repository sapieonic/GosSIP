package callbacks

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"
)

// An offer answer that fails the schema is refused with the field and the rule that
// failed, never with the value: the consumer's stream or callback URL, query token
// included, must not reach the edge's logs or the error the session logs (ADR 0022,
// ADR 0040).
func TestOfferAnswerErrorNeverCarriesSubmittedValues(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"action":"stream","stream_url":"WSS://voice.internal.example/media/c1?token=STREAMTOKEN1"}`, "/stream_url: pattern"},
		{`{"action":"stream","stream_url":"wss://voice.internal.example/media/c1?token=STREAMTOKEN2","callback_urls":{"default":"https://voice.internal.example/cb?token=CBTOKEN3","hangup":"ftp://voice.internal.example/cb?token=CBTOKEN4"}}`, "/callback_urls/hangup: pattern"},
	} {
		srv := offerServer(t, respondWith(http.StatusOK, []byte(tc.body)))
		var logs bytes.Buffer
		c := NewOfferClient(OfferClientOptions{Logger: slog.New(slog.NewTextHandler(&logs, nil))})
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		_, _, err := c.Offer(ctx, voiceCore, srv.URL+"/inbound/offer", testOffer())
		cancel()
		var oe *OfferError
		if !errors.As(err, &oe) || oe.Kind != OfferInvalidAnswer {
			t.Fatalf("err = %v, want invalid_answer", err)
		}
		for _, secret := range []string{"STREAMTOKEN", "CBTOKEN", "voice.internal.example/media", "WSS://"} {
			if strings.Contains(logs.String(), secret) || strings.Contains(err.Error(), secret) {
				t.Errorf("%q in the log or the error:\nlog: %s\nerr: %v", secret, logs.String(), err)
			}
		}
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("err %q does not name %q", err, tc.want)
		}
	}
}
