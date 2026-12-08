package egress

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestCheck(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("10.0.0.10"), netip.MustParseAddr("203.0.113.10")}
	tests := []struct {
		addr          string
		allowed       bool
		allowedOnTest bool // with AllowLoopback
	}{
		{"10.1.2.3", true, true},
		{"172.16.5.4", true, true},
		{"192.168.1.20", true, true},
		{"100.64.0.7", true, true},
		{"fd12::1", true, true},
		{"8.8.8.8", true, true},
		{"127.0.0.1", false, true},
		{"127.10.0.1", false, true},
		{"::1", false, true},
		{"::ffff:127.0.0.1", false, true},
		{"169.254.169.254", false, false},
		{"169.254.10.1", false, false},
		{"fe80::1", false, false},
		{"0.0.0.0", false, false},
		{"::", false, false},
		{"224.0.0.1", false, false},
		{"ff02::1", false, false},
		{"255.255.255.255", false, false},
		{"fd00:ec2::254", false, false},
		{"100.100.100.200", false, false},
		{"10.0.0.10", false, false},
		{"::ffff:10.0.0.10", false, false},
		{"203.0.113.10", false, false},
	}
	for _, tc := range tests {
		t.Run(tc.addr, func(t *testing.T) {
			a := netip.MustParseAddr(tc.addr)
			if err := (Policy{Own: own}).Check(a); (err == nil) != tc.allowed {
				t.Errorf("production policy: err = %v, want allowed %v", err, tc.allowed)
			}
			if err := (Policy{Own: own, AllowLoopback: true}).Check(a); (err == nil) != tc.allowedOnTest {
				t.Errorf("test policy: err = %v, want allowed %v", err, tc.allowedOnTest)
			}
		})
	}
}

// TestClientRefusesLoopbackAfterResolution: a name that resolves to loopback (as a rebound
// consumer host would) is refused at connect time.
func TestClientRefusesLoopbackAfterResolution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {}))
	t.Cleanup(srv.Close)
	_, port, err := net.SplitHostPort(srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	url := "http://localhost:" + port + "/"

	res, err := Policy{}.Client().Get(url) //nolint:noctx // test
	if err == nil {
		_ = res.Body.Close()
		t.Fatal("production client reached a loopback server")
	}
	var re *RefusedError
	if !errors.As(err, &re) || re.Class != "loopback" {
		t.Errorf("err = %v, want a loopback *RefusedError", err)
	}

	res, err = Policy{AllowLoopback: true}.Client().Get(url) //nolint:noctx // test
	if err != nil {
		t.Fatalf("test client: %v", err)
	}
	_ = res.Body.Close()
}
