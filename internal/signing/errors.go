package signing

import "errors"

// Kind classifies why a request failed verification. The values are the expect_reason
// strings of api/fixtures/signing-vectors.json.
type Kind string

// Verification failure kinds (api/signing.md §9).
const (
	KindMissingHeader        Kind = "missing_header"
	KindBadTimestamp         Kind = "bad_timestamp"
	KindTimestampOutOfWindow Kind = "timestamp_out_of_window"
	KindConsumerMismatch     Kind = "consumer_mismatch"
	KindNoV1Signature        Kind = "no_v1_signature"
	KindTooManySignatures    Kind = "too_many_signatures"
	KindSignatureMismatch    Kind = "signature_mismatch"
	KindNonceReplayed        Kind = "nonce_replayed"

	// KindOK is what KindOf returns for a nil error. It is never the Kind of a VerifyError.
	KindOK Kind = "ok"
)

// VerifyError is returned by Verifier.Verify when a request must be rejected (HTTP 401).
type VerifyError struct {
	Kind Kind
	// Detail adds context, such as the name of the missing header. It never contains secrets
	// or signature values.
	Detail string
}

func (e *VerifyError) Error() string {
	if e.Detail == "" {
		return "signing: " + string(e.Kind)
	}
	return "signing: " + string(e.Kind) + ": " + e.Detail
}

// KindOf returns the Kind of a *VerifyError in err's chain, "ok" for a nil error, and ""
// for any other error.
func KindOf(err error) Kind {
	if err == nil {
		return KindOK
	}
	var ve *VerifyError
	if errors.As(err, &ve) {
		return ve.Kind
	}
	return ""
}

func fail(k Kind, detail string) error { return &VerifyError{Kind: k, Detail: detail} }
