package app

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// rawGet sends one request line and headers on c and reads the response.
func rawGet(t *testing.T, c net.Conn, path string, header string) *http.Response {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "GET "+path+" HTTP/1.1\r\nHost: edge\r\n"+header+"\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res
}

// closedSoon reports whether the server closes c within d.
func closedSoon(c net.Conn, d time.Duration) bool {
	_ = c.SetReadDeadline(time.Now().Add(d))
	var b [1]byte
	_, err := c.Read(b[:])
	var ne net.Error
	return err != nil && (!errors.As(err, &ne) || !ne.Timeout())
}

// An unauthenticated answer (401, or 429 for a source over its failed-authentication
// budget) closes the connection: a client without a token cannot keep it for the idle
// timeout (audit DOS-3).
func TestUnauthenticatedResponseClosesConnection(t *testing.T) {
	a := startApp(t, nil)
	addr := strings.TrimPrefix(a.ControlURL(), "http://")
	for _, hdr := range []string{"", "Authorization: Bearer not-a-valid-token-at-all\r\n"} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		res := rawGet(t, c, "/v1/calls", hdr)
		_ = res.Body.Close() // already drained and closed by rawGet; for bodyclose
		if res.StatusCode != http.StatusUnauthorized || !res.Close {
			t.Errorf("%q: status %d, Connection: close %v", hdr, res.StatusCode, res.Close)
		}
		if !closedSoon(c, time.Second) {
			t.Errorf("%q: connection still open after a 401", hdr)
		}
		_ = c.Close()
	}
}

// The control and ops servers refuse request headers far above any legitimate use
// (audit DOS-3).
func TestHTTPRequestHeaderLimit(t *testing.T) {
	a := startApp(t, nil)
	for _, base := range []string{a.ControlURL(), a.OpsURL()} {
		c, err := net.Dial("tcp", strings.TrimPrefix(base, "http://"))
		if err != nil {
			t.Fatal(err)
		}
		res := rawGet(t, c, "/healthz", "X-Pad: "+strings.Repeat("a", 200<<10)+"\r\n")
		_ = res.Body.Close() // already drained and closed by rawGet; for bodyclose
		_ = c.Close()
		if res.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
			t.Errorf("%s: 200 KiB of headers: status %d, want 431", base, res.StatusCode)
		}
	}
}

// One source IP cannot hold more than the per-IP number of connections on the control or
// ops server: extra ones are closed at accept, so an idle client on the VPC cannot use up
// the file descriptors that RTP, SIP TCP and the spool share (audit DOS-3).
func TestHTTPConnectionsCappedPerIP(t *testing.T) {
	a := startApp(t, nil)
	for _, base := range []string{a.ControlURL(), a.OpsURL()} {
		addr := strings.TrimPrefix(base, "http://")
		const n = defaultHTTPMaxConnsPerIP + 40
		conns := make([]net.Conn, 0, n)
		for range n {
			c, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			conns = append(conns, c)
		}
		closed := 0
		for _, c := range conns {
			if closedSoon(c, 5*time.Millisecond) {
				closed++
			}
		}
		for _, c := range conns {
			_ = c.Close()
		}
		if closed < n-defaultHTTPMaxConnsPerIP {
			t.Errorf("%s: %d of %d idle connections from one IP closed, want at least %d", base, closed, n, n-defaultHTTPMaxConnsPerIP)
		}
	}
	// Every connection closed at accept is counted, by server and cap (review nit 11), so
	// an operator sees a consumer behind a shared NAT hitting the per-IP cap.
	// (The closed connections give their slots back as the server notices; retry the scrape
	// until it is accepted.)
	var body string
	for deadline := time.Now().Add(5 * time.Second); ; {
		res, err := http.Get(a.OpsURL() + "/metrics") //nolint:noctx // test
		if err == nil {
			b, _ := io.ReadAll(res.Body)
			_ = res.Body.Close()
			body = string(b)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scrape: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, server := range []string{"control", "ops"} {
		want := `sip_http_connections_refused_total{component="` + server + `",consumer="none",reason="per_ip"} 40`
		if !strings.Contains(body, want) {
			t.Errorf("metrics lack %s", want)
		}
	}
}

// The control API's write timeout saturates instead of wrapping negative (no timeout at
// all) for the largest dial response timeout (audit DOS-5).
func TestControlWriteTimeoutSaturates(t *testing.T) {
	for _, d := range []time.Duration{0, time.Second, 1<<63 - 1, 9223372036 * time.Second} {
		if w := controlWriteTimeout(d); w <= 0 || w < d {
			t.Errorf("controlWriteTimeout(%v) = %v", d, w)
		}
	}
}
