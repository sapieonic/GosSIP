// Package load holds GosSIP's load smoke tests: an in-process edge driven by SIPp (a real,
// independent SIP implementation) playing the trunk, with test/fakeconsumer playing the
// consumer that dials, receives the callbacks and echoes media over the WebSocket.
//
// The tests carry the build tag "load", so `go test ./...` and CI skip them. They also skip
// when sipp is not on PATH. Run them with `make load`, which is
//
//	go test -tags load -race=false -count=1 -v ./test/load/
//
// Knobs (environment): GOSSIP_LOAD_CALLS (default 200), GOSSIP_LOAD_CPS (default 20),
// GOSSIP_LOAD_HOLD (default 2s), GOSSIP_LOAD_INBOUND_CALLS (default 100).
package load
