package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/test/simtrunk"
	"github.com/sapieonic/gossip/test/simtrunk/plan"
)

type started struct {
	UDP  string `json:"udp"`
	TCP  string `json:"tcp"`
	Hook string `json:"hook"`
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// start runs the command in-process against target and returns its start-up line, a
// function that stops it and returns the exit code.
func start(t *testing.T, target string) (started, func() int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	stderr := &syncBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, []string{"-ip", "127.0.0.2", "-port", "0", "-hook", "127.0.0.1:0", "-target", target, "-log-level", "debug"}, pw, stderr)
		_ = pw.Close()
	}()
	lines := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(pr)
		if sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
		_, _ = io.Copy(io.Discard, pr)
	}()
	var s started
	select {
	case line, ok := <-lines:
		if !ok {
			cancel()
			t.Fatalf("no start-up line; exit %d; stderr:\n%s", <-done, stderr.String())
		}
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatalf("start-up line %q: %v", line, err)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("timed out waiting for the start-up line")
	}
	var once sync.Once
	code := -1
	stop := func() int {
		once.Do(func() {
			cancel()
			select {
			case code = <-done:
			case <-time.After(10 * time.Second):
				t.Error("run did not return after cancel")
			}
		})
		return code
	}
	t.Cleanup(func() {
		stop()
		if t.Failed() {
			t.Logf("stderr:\n%s", stderr.String())
		}
	})
	return s, stop
}

func do(t *testing.T, method, rawURL, body string, hdr map[string]string) (int, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, rd)
	if err != nil {
		t.Fatal(err)
	}
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range hdr {
		if v == "" {
			req.Header.Del(k)
			continue
		}
		if k == "Host" {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return res.StatusCode, b
}

func getCall(t *testing.T, hook, id string) CallView {
	t.Helper()
	code, b := do(t, http.MethodGet, hook+"/calls/"+url.PathEscape(id), "", nil)
	if code != http.StatusOK {
		t.Fatalf("GET call: %d %s", code, b)
	}
	var v CallView
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	return v
}

func waitCall(t *testing.T, hook, id string, cond func(CallView) bool) CallView {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		v := getCall(t, hook, id)
		if cond(v) {
			return v
		}
		if time.Now().After(deadline) {
			t.Fatalf("call never reached the condition: %+v", v)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// echoDID is a number the edge stand-in answers and echoes on.
const echoDID = "+918000000077"

func TestProcessAndHook(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	// The edge stand-in: a trunk on 127.0.0.1 that answers the routed DID and rings
	// forever on the timeout DID.
	edge, err := simtrunk.New(simtrunk.Options{IP: "127.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = edge.Close() })
	edge.SetScript(plan.DIDRouted, simtrunk.Answer(50*time.Millisecond))
	edge.SetScript(plan.DIDTimeout, simtrunk.RingForever())
	echo := simtrunk.Answer(50 * time.Millisecond)
	echo.Media = simtrunk.Media{Mode: simtrunk.MediaEcho}
	edge.SetScript(echoDID, echo)

	s, stop := start(t, edge.Addr("UDP"))
	if !strings.HasPrefix(s.UDP, "127.0.0.2:") || !strings.HasPrefix(s.TCP, "127.0.0.2:") ||
		!strings.HasPrefix(s.Hook, "http://127.0.0.1:") {
		t.Fatalf("start-up line %+v", s)
	}

	t.Run("plan installed", func(t *testing.T) {
		c, err := edge.Dial(ctx, simtrunk.DialOptions{Target: s.UDP, To: plan.Busy})
		if err != nil {
			t.Fatal(err)
		}
		st, err := c.WaitState(ctx, func(st simtrunk.CallState) bool { return st.FinalCode != 0 })
		if err != nil || st.FinalCode != 486 {
			t.Fatalf("busy number: %+v %v", st, err)
		}
		// The call shows in GET /calls as one the trunk received. The caller can see the
		// 486 a moment before the trunk's own record of the call is updated, so poll.
		deadline := time.Now().Add(5 * time.Second)
		for {
			code, b := do(t, http.MethodGet, s.Hook+"/calls", "", nil)
			var list []CallView
			if code != http.StatusOK || json.Unmarshal(b, &list) != nil {
				t.Fatalf("GET /calls: %d %s", code, b)
			}
			i := slices.IndexFunc(list, func(v CallView) bool { return v.ID == c.ID })
			if i >= 0 && list[i].Direction == "incoming" && list[i].FinalCode == 486 && list[i].State == "ended" && list[i].Script == "busy" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET /calls: %s", b)
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("dial dtmf and bye", func(t *testing.T) {
		code, b := do(t, http.MethodPost, s.Hook+"/dial", `{"to":"+918000000001","dtmf":"12#"}`, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /dial: %d %s", code, b)
		}
		var dr DialResponse
		if err := json.Unmarshal(b, &dr); err != nil || dr.Call == "" {
			t.Fatalf("POST /dial body %s: %v", b, err)
		}
		v := waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.Answered })
		if v.Direction != "outgoing" || v.From != plan.InboundCaller || v.To != plan.DIDRouted || v.State != "answered" {
			t.Fatalf("call %+v", v)
		}
		in, err := edge.WaitCall(ctx, func(c *simtrunk.Call) bool { return c.ID == dr.Call })
		if err != nil {
			t.Fatal(err)
		}
		// Three digits from 1 s after the answer.
		if _, err := in.WaitRTP(ctx, func(r simtrunk.RTPStats) bool { return r.RecvPTs[101] >= 9 }); err != nil {
			t.Fatal(err)
		}
		waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.RTP.DTMFSent == 3 })
		code, b = do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/bye", `{"q850":16}`, nil)
		if code != http.StatusOK {
			t.Fatalf("bye: %d %s", code, b)
		}
		st, err := in.WaitEnded(ctx)
		if err != nil || st.EndedBy != "peer" || !strings.Contains(st.EndReason, "cause=16") {
			t.Fatalf("edge side %+v %v", st, err)
		}
		v = getCall(t, s.Hook, dr.Call)
		if !v.Ended || v.EndedBy != "trunk" || v.ByeStatus != 200 || v.RTP.DTMFSent != 3 || v.EndedAt == nil {
			t.Fatalf("after bye %+v", v)
		}
		// A second BYE is refused.
		if code, b := do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/bye", "", nil); code != http.StatusConflict {
			t.Errorf("second bye: %d %s", code, b)
		}
	})

	t.Run("pattern and last audio", func(t *testing.T) {
		code, b := do(t, http.MethodPost, s.Hook+"/dial", `{"to":"`+echoDID+`","media":"pattern","pattern":"a1b2c3d4"}`, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /dial: %d %s", code, b)
		}
		var dr DialResponse
		_ = json.Unmarshal(b, &dr)
		// The edge stand-in echoes, so what the trunk receives back is its own pattern.
		first := strings.Repeat("a1b2c3d4", 40)
		waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.RTP.LastAudio == first })
		code, b = do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/pattern", `{"pattern":"0f1e"}`, nil)
		if code != http.StatusOK {
			t.Fatalf("POST pattern: %d %s", code, b)
		}
		waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.RTP.LastAudio == strings.Repeat("0f1e", 80) })
		if code, b := do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/pattern", `{"pattern":"zz"}`, nil); code != http.StatusBadRequest {
			t.Errorf("bad pattern: %d %s", code, b)
		}
		if code, b := do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/bye", "", nil); code != http.StatusOK {
			t.Fatalf("bye: %d %s", code, b)
		}
		if code, b := do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/pattern", `{"pattern":"0f"}`, nil); code != http.StatusConflict {
			t.Errorf("pattern after the end: %d %s", code, b)
		}
	})

	t.Run("dial and cancel", func(t *testing.T) {
		code, b := do(t, http.MethodPost, s.Hook+"/dial", `{"to":"+918000000003","from":"+919800000001"}`, nil)
		if code != http.StatusOK {
			t.Fatalf("POST /dial: %d %s", code, b)
		}
		var dr DialResponse
		_ = json.Unmarshal(b, &dr)
		waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.State == "ringing" })
		code, b = do(t, http.MethodPost, s.Hook+"/calls/"+url.PathEscape(dr.Call)+"/cancel", "", nil)
		if code != http.StatusOK {
			t.Fatalf("cancel: %d %s", code, b)
		}
		v := waitCall(t, s.Hook, dr.Call, func(v CallView) bool { return v.FinalCode != 0 })
		if v.FinalCode != 487 || !v.Canceled || v.State != "ended" {
			t.Fatalf("after cancel %+v", v)
		}
	})

	t.Run("refusals", func(t *testing.T) {
		host := strings.TrimPrefix(s.Hook, "http://")
		cases := []struct {
			name, method, path, body string
			hdr                      map[string]string
			want                     int
		}{
			{"unknown call", http.MethodGet, "/calls/nope", "", nil, http.StatusNotFound},
			{"bye unknown", http.MethodPost, "/calls/nope/bye", "", nil, http.StatusNotFound},
			{"browser origin", http.MethodGet, "/calls", "", map[string]string{"Origin": "http://evil.example"}, http.StatusForbidden},
			{"fetch metadata", http.MethodGet, "/calls", "", map[string]string{"Sec-Fetch-Site": "cross-site"}, http.StatusForbidden},
			{"rebound host", http.MethodGet, "/calls", "", map[string]string{"Host": "evil.example:" + host[strings.LastIndex(host, ":")+1:]}, http.StatusForbidden},
			{"form post", http.MethodPost, "/dial", "to=1", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, http.StatusUnsupportedMediaType},
			{"no to", http.MethodPost, "/dial", `{}`, nil, http.StatusBadRequest},
			{"bad dtmf", http.MethodPost, "/dial", `{"to":"+918000000001","dtmf":"x"}`, nil, http.StatusBadRequest},
			{"unknown field", http.MethodPost, "/dial", `{"to":"+918000000001","extra":1}`, nil, http.StatusBadRequest},
			{"bad media", http.MethodPost, "/dial", `{"to":"+918000000001","media":"music"}`, nil, http.StatusBadRequest},
			{"pattern without hex", http.MethodPost, "/dial", `{"to":"+918000000001","media":"pattern"}`, nil, http.StatusBadRequest},
			{"pattern not hex", http.MethodPost, "/dial", `{"to":"+918000000001","media":"pattern","pattern":"xy"}`, nil, http.StatusBadRequest},
			{"pattern too long", http.MethodPost, "/dial", `{"to":"+918000000001","media":"pattern","pattern":"` + strings.Repeat("00", 161) + `"}`, nil, http.StatusBadRequest},
			{"pattern with tone", http.MethodPost, "/dial", `{"to":"+918000000001","media":"tone","pattern":"00"}`, nil, http.StatusBadRequest},
			{"pattern unknown call", http.MethodPost, "/calls/nope/pattern", `{"pattern":"00"}`, nil, http.StatusNotFound},
			{"bye after too long", http.MethodPost, "/dial", `{"to":"+918000000001","bye_after_s":99999}`, nil, http.StatusBadRequest},
			{"too large", http.MethodPost, "/dial", `{"to":"` + strings.Repeat("1", 8<<10) + `"}`, nil, http.StatusBadRequest},
			{"wrong method", http.MethodGet, "/dial", "", nil, http.StatusMethodNotAllowed},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if code, b := do(t, tc.method, s.Hook+tc.path, tc.body, tc.hdr); code != tc.want {
					t.Errorf("%s %s: %d %s, want %d", tc.method, tc.path, code, b, tc.want)
				}
			})
		}
	})

	if code := stop(); code != 0 {
		t.Fatalf("exit code %d after cancel", code)
	}
	// The hook is closed.
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	req, _ := http.NewRequestWithContext(ctx2, http.MethodGet, s.Hook+"/calls", nil)
	if res, err := http.DefaultClient.Do(req); err == nil {
		_ = res.Body.Close()
		t.Error("hook still answers after stop")
	}
}

func TestUsageErrors(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"-hook", "0.0.0.0:8099"}, "non-loopback"},
		{[]string{"-hook", "192.168.1.10:8099"}, "non-loopback"},
		{[]string{"-hook", "localhost:8099"}, "-hook"},
		{[]string{"-ip", "not-an-ip"}, "-ip"},
		{[]string{"-port", "70000"}, "-port"},
		{[]string{"-target", "edge"}, "-target"},
		{[]string{"-log-level", "loud"}, "-log-level"},
		{[]string{"extra"}, "unexpected argument"},
	}
	for _, tc := range cases {
		var out, errb bytes.Buffer
		code := run(context.Background(), tc.args, &out, &errb)
		if code != 2 || !strings.Contains(errb.String(), tc.want) || out.Len() != 0 {
			t.Errorf("%v: exit %d, stderr %q, stdout %q", tc.args, code, errb.String(), out.String())
		}
	}
}

func TestCheckNumbers(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"-check-numbers"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	var m map[string]string
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["answer"] != plan.Answer || m["inbound_routed"] != plan.DIDRouted || len(m) != len(plan.CheckNumbers()) {
		t.Errorf("check numbers %v", m)
	}
}
