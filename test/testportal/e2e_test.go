//go:build testportal

package testportal

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sapieonic/gossip/internal/control/api"
	"github.com/sapieonic/gossip/internal/signing"
	"github.com/sapieonic/gossip/internal/testportal/web"
	"github.com/sapieonic/gossip/test/simtrunk/plan"
)

// simTrunk is the trunk the call tests share: the simulated trunk with ip authentication,
// for outbound calls and as the trunk of the inbound DIDs.
const simTrunk = "sim"

var simTrunkOnce sync.Once

// session returns a logged-in client on the shared stack with the sim trunk pushed.
// clientIP is the client address the portal sees (X-Forwarded-For from loopback); each
// test uses its own so that login failures never lock another test out.
func session(t *testing.T, clientIP string) (*stack, *client) {
	t.Helper()
	st := goStack(t)
	c := newClient(t, st, clientIP)
	c.login()
	simTrunkOnce.Do(func() {
		f := st.trunkForm(simTrunk)
		f.Set("max_channels", "10")
		c.pushTrunk(f)
	})
	return st, c
}

func dump(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

func strp(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

func intp(p *int) string {
	if p == nil {
		return "null"
	}
	return fmt.Sprint(*p)
}

// hasEvent reports whether the call has an event of kind and name (and, for callbacks, a
// valid signature).
func hasEvent(j web.CallJSON, kind, name string) bool {
	return slices.ContainsFunc(j.Events, func(e web.EventJSON) bool {
		return e.Kind == kind && e.Name == name && (kind != "callback" || e.Sig == "valid")
	})
}

// wantFinal checks the call's final outcome.
func wantFinal(t *testing.T, j web.CallJSON, status, reason, endedBy string) {
	t.Helper()
	f := j.Final
	if f == nil {
		t.Fatalf("call %s has no final outcome:\n%s", j.ID, dump(j))
	}
	if f.Status != status || strp(f.Reason) != reason || f.EndedBy != endedBy {
		t.Fatalf("call %s: final %s / %s / %s, want %s / %s / %s\n%s", j.ID, f.Status, strp(f.Reason), f.EndedBy,
			status, reason, endedBy, dump(j))
	}
}

func (c *client) hangup(id string) {
	c.t.Helper()
	p := c.post("/calls/"+url.PathEscape(id)+"/hangup", nil)
	if p.Status != http.StatusOK || findTestID(p.Doc(), "action-error") != nil || findTestID(p.Doc(), "edge-error") != nil {
		c.t.Fatalf("hang up %s: %d\n%s", id, p.Status, visibleText(p.Doc(), 2000))
	}
}

// simCall is one call in the simulated trunk's GET /calls.
type simCall struct {
	ID        string `json:"id"`
	Direction string `json:"direction"`
	To        string `json:"to"`
	State     string `json:"state"`
	Answered  bool   `json:"answered"`
	Ended     bool   `json:"ended"`
	FinalCode int    `json:"final_code"`
	RTP       struct {
		PacketsSent int    `json:"packets_sent"`
		PacketsRecv int    `json:"packets_recv"`
		BytesRecv   int    `json:"bytes_recv"`
		LastAudio   string `json:"last_audio"`
	} `json:"rtp"`
}

// echoPattern is the A-law the simulated trunk sends in the echo tests: loud, varied
// bytes, neither silence (0xD5) nor zeros, so that only a true echo of what the trunk sent
// brings it back.
var echoPattern = []byte{0xA1, 0xB2, 0xC3, 0x94, 0xE5, 0xF6, 0x87, 0x18}

// isEcho reports whether lastAudio (hex, as GET /calls gives it) is echoPattern repeated,
// starting anywhere in the cycle (the edge may frame the stream at another offset).
func isEcho(lastAudio string) bool {
	b, err := hex.DecodeString(lastAudio)
	if err != nil || len(b) < 2*len(echoPattern) {
		return false
	}
	off := bytes.IndexByte(echoPattern, b[0])
	if off < 0 {
		return false
	}
	for i, x := range b {
		if x != echoPattern[(off+i)%len(echoPattern)] {
			return false
		}
	}
	return true
}

// waitSimCall polls the simulated trunk's GET /calls/{id} until cond holds.
func (st *stack) waitSimCall(t *testing.T, id string, timeout time.Duration, what string, cond func(simCall) bool) simCall {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var sc simCall
		if err := st.hook(context.Background(), http.MethodGet, "/calls/"+url.PathEscape(id), nil, &sc); err != nil {
			t.Fatal(err)
		}
		if cond(sc) {
			return sc
		}
		if time.Now().After(deadline) {
			t.Fatalf("simulated trunk call %s: no %s within %s: %s", id, what, timeout, dump(sc))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func (st *stack) simCalls(t *testing.T) []simCall {
	t.Helper()
	var out []simCall
	if err := st.hook(context.Background(), http.MethodGet, "/calls", nil, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// ---------------------------------------------------------------------------------------

func TestLogin(t *testing.T) {
	t.Parallel()
	st := goStack(t)

	// Wrong password: the form again, with the message, and no session.
	bad := newClient(t, st, "198.51.100.10")
	p := bad.tryLogin(portalUser, "not-the-password-at-all")
	if p.Status != http.StatusUnauthorized || findTestID(p.Doc(), "login-error") == nil || findTestID(p.Doc(), "login-locked") != nil {
		t.Fatalf("wrong password: %d\n%s", p.Status, visibleText(p.Doc(), 1000))
	}
	if p := bad.get("/"); p.URL.Path != "/login" {
		t.Fatalf("after a failed login GET / ended at %s", p.URL)
	}
	p = bad.tryLogin("someone-else", st.Password)
	if p.Status != http.StatusUnauthorized {
		t.Fatalf("wrong user: %d", p.Status)
	}

	// Lockout after 5 failures from one address: then even the right password is refused.
	for i := 3; i <= 5; i++ {
		bad.tryLogin(portalUser, fmt.Sprintf("wrong-%d", i))
	}
	p = bad.tryLogin(portalUser, st.Password)
	if p.Status != http.StatusTooManyRequests || findTestID(p.Doc(), "login-locked") == nil {
		t.Fatalf("after 5 failures: %d\n%s", p.Status, visibleText(p.Doc(), 1000))
	}
	if p := bad.get("/"); p.URL.Path != "/login" {
		t.Fatalf("locked client reached %s", p.URL)
	}

	// Another address still logs in, sees its user name, and logs out.
	good := newClient(t, st, "198.51.100.11")
	good.login()
	home := good.get("/").mustOK(t, "status page")
	if u := text(findTestID(home.Doc(), "user")); u != portalUser {
		t.Fatalf("signed in as %q, want %q", u, portalUser)
	}
	out := good.post("/logout", nil)
	if out.URL.Path != "/login" {
		t.Fatalf("logout ended at %s", out.URL)
	}
	if p := good.get("/trunks"); p.URL.Path != "/login" {
		t.Fatalf("after logout GET /trunks ended at %s", p.URL)
	}
}

func TestPushTrunk(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.20")
	const password = "Dig3st-Passw0rd-e2e-never-shown"
	f := st.trunkForm("digest")
	f.Set("auth_mode", "digest")
	f.Set("auth_username", "tp-user")
	f.Set("auth_password", password)
	f.Set("auth_realm", "sim.example")
	f.Del("inbound_source_cidrs")
	c.pushTrunk(f)

	var list api.TrunkList
	if code, err := st.edgeGet(context.Background(), "/v1/trunks", &list); err != nil || code != http.StatusOK {
		t.Fatalf("edge GET /v1/trunks: %d %v", code, err)
	}
	i := slices.IndexFunc(list.Items, func(tr api.Trunk) bool { return tr.Id == "digest" })
	if i < 0 {
		t.Fatalf("edge has no trunk digest: %s", dump(list))
	}
	if tr := list.Items[i]; string(tr.Auth.Mode) != "digest" || !tr.Auth.PasswordSet || tr.Host != trunkIP {
		t.Fatalf("edge trunk digest: %s", dump(tr))
	}

	// The trunk list shows it; the edit form keeps the password field empty.
	tl := c.get("/trunks").mustOK(t, "trunks")
	if findTestID(tl.Doc(), "trunk-digest") == nil {
		t.Fatalf("trunk list has no digest row:\n%s", visibleText(tl.Doc(), 2000))
	}
	ed := c.get("/trunks/digest/edit").mustOK(t, "edit")
	for _, in := range findAll(ed.Doc(), func(n *htmlNode) bool { return n.Data == "input" && attr(n, "name") == "auth_password" }) {
		if v := attr(in, "value"); v != "" {
			t.Fatalf("edit form password field has a value")
		}
	}
	if !strings.Contains(text(findTestID(ed.Doc(), "password-hint")), "leave empty") {
		t.Fatalf("edit form: no 'leave empty to keep' hint: %s", text(findTestID(ed.Doc(), "password-hint")))
	}

	// The password is in no page, no export and no JSONL file, nor in the portal's log.
	pages := []string{"/", "/trunks", "/trunks/digest/edit", "/dids", "/dial", "/calls", "/checks",
		"/checks/export.md", "/checks/export.json", "/admin", "/audit", "/recordings", "/partials/status"}
	for _, path := range pages {
		if p := c.get(path); strings.Contains(p.Body, password) {
			t.Errorf("%s shows the trunk password", path)
		}
	}
	err := filepath.WalkDir(st.DataDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if strings.Contains(string(b), password) {
			t.Errorf("%s holds the trunk password", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(st.output(), password) {
		t.Error("a process log holds the trunk password")
	}
}

func TestOutboundEcho(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.30")
	id := c.dial(dialForm(simTrunk, plan.Answer, "echo"))
	j := c.waitCall(id, 15*time.Second, "answer, start and media both ways", func(j web.CallJSON) bool {
		return hasEvent(j, "callback", "answer") && hasEvent(j, "ws", "start") &&
			j.WS.Counts["in:media"] >= 50 && j.WS.Counts["out:media"] >= 50
	})
	if !hasEvent(j, "control", "POST /v1/calls") || !hasEvent(j, "callback", "ringing") {
		t.Fatalf("timeline lacks POST /v1/calls or ringing:\n%s", dump(j.Events))
	}

	// The simulated trunk received RTP from the edge: the portal's echo of its own audio.
	var sc simCall
	for _, x := range st.simCalls(t) {
		if x.Direction == "incoming" && strings.Contains(x.To, strings.TrimPrefix(plan.Answer, "+")) && x.Answered && !x.Ended {
			sc = x
		}
	}
	if sc.ID == "" {
		t.Fatalf("simulated trunk has no live answered call to %s: %s", plan.Answer, dump(st.simCalls(t)))
	}
	if sc.RTP.PacketsSent < 25 || sc.RTP.PacketsRecv < 25 || sc.RTP.BytesRecv < 25*160 {
		t.Fatalf("simulated trunk RTP: %s", dump(sc.RTP))
	}
	// The trunk echoes, so nothing in the loop makes sound of its own: make the trunk send
	// a known pattern and see the portal's echo bring exactly that back through the edge.
	if err := st.hook(context.Background(), http.MethodPost, "/calls/"+url.PathEscape(sc.ID)+"/pattern",
		map[string]string{"pattern": hex.EncodeToString(echoPattern)}, nil); err != nil {
		t.Fatal(err)
	}
	st.waitSimCall(t, sc.ID, 5*time.Second, "echo of the pattern", func(x simCall) bool { return isEcho(x.RTP.LastAudio) })

	c.hangup(id)
	j = c.waitFinal(id, 10*time.Second)
	wantFinal(t, j, "completed", "null", "local")
	if !j.Final.Answered || j.WS.Sockets != 1 || j.WS.MediaBytesIn == 0 || j.WS.MediaBytesOut == 0 {
		t.Fatalf("after hang-up: %s", dump(j))
	}
	if !hasEvent(j, "callback", "hangup") {
		t.Fatalf("no valid hangup callback:\n%s", dump(j.Events))
	}
}

func TestBusy(t *testing.T) {
	t.Parallel()
	_, c := session(t, "198.51.100.40")
	id := c.dial(dialForm(simTrunk, plan.Busy, "echo"))
	j := c.waitFinal(id, 15*time.Second)
	wantFinal(t, j, "busy", "null", "remote")
	if intp(j.Final.SIPStatus) != "486" || intp(j.Final.Q850) != "17" || j.Final.Answered {
		t.Fatalf("busy: sip_status %s, q850 %s, answered %v", intp(j.Final.SIPStatus), intp(j.Final.Q850), j.Final.Answered)
	}
}

func TestNoAnswer(t *testing.T) {
	t.Parallel()
	_, c := session(t, "198.51.100.50")
	id := c.dial(dialForm(simTrunk, plan.NoAnswer, "echo"))
	j := c.waitFinal(id, 25*time.Second)
	if j.Final.Status != "no_answer" || j.Final.Answered {
		t.Fatalf("no answer: %s", dump(j.Final))
	}
	if intp(j.Final.SIPStatus) != "480" || intp(j.Final.Q850) != "19" {
		t.Fatalf("no answer: sip_status %s, q850 %s", intp(j.Final.SIPStatus), intp(j.Final.Q850))
	}
}

func TestCancel(t *testing.T) {
	t.Parallel()
	_, c := session(t, "198.51.100.60")
	id := c.dial(dialForm(simTrunk, plan.RingForever, "echo"))
	c.waitCall(id, 10*time.Second, "ringing", func(j web.CallJSON) bool { return hasEvent(j, "callback", "ringing") })
	c.hangup(id)
	j := c.waitFinal(id, 10*time.Second)
	wantFinal(t, j, "canceled", "null", "local")
	if j.Final.Answered || j.WS.Sockets != 0 || len(j.WS.Counts) != 0 {
		t.Fatalf("cancel: answered %v, sockets %d, counts %v", j.Final.Answered, j.WS.Sockets, j.WS.Counts)
	}
	if slices.ContainsFunc(j.Events, func(e web.EventJSON) bool { return e.Kind == "ws" }) {
		t.Fatalf("cancel: a media socket was opened:\n%s", dump(j.Events))
	}
}

func TestFarEndHangup(t *testing.T) {
	t.Parallel()
	_, c := session(t, "198.51.100.70")
	id := c.dial(dialForm(simTrunk, plan.FarEndBye, "echo"))
	j := c.waitFinal(id, 20*time.Second)
	wantFinal(t, j, "completed", "null", "remote")
	if !j.Final.Answered || intp(j.Final.Q850) != "16" {
		t.Fatalf("far-end hang-up: answered %v, q850 %s", j.Final.Answered, intp(j.Final.Q850))
	}
}

// ---------------------------------------------------------------------------------------
// Inbound

// armDID pushes number to the edge on the sim trunk and sets its offer policy.
func (c *client) armDID(number string, policy url.Values) {
	c.t.Helper()
	p := c.post("/dids", url.Values{"number": {number}, "trunk_id": {simTrunk}})
	if p.Status != http.StatusOK || findTestID(p.Doc(), "field-errors") != nil || findTestID(p.Doc(), "did-"+number) == nil {
		c.t.Fatalf("push DID %s: %d\n%s", number, p.Status, visibleText(p.Doc(), 3000))
	}
	p = c.post("/dids/"+url.PathEscape(number)+"/policy", policy)
	if p.Status != http.StatusOK || findTestID(p.Doc(), "policy-errors") != nil {
		c.t.Fatalf("policy of %s: %d\n%s", number, p.Status, visibleText(p.Doc(), 3000))
	}
	if got := text(findTestID(p.Doc(), "policy-"+number)); !strings.HasPrefix(got, policy.Get("action")) {
		c.t.Fatalf("policy of %s shows %q", number, got)
	}
}

// inboundCall places a call from the simulated trunk to did (hook POST /dial) and returns
// the portal's call id once the portal lists it.
func (c *client) inboundCall(st *stack, did string, byeAfterS int) string {
	c.t.Helper()
	id, _ := c.inboundCallSIP(st, did, byeAfterS)
	return id
}

// inboundCallSIP is inboundCall that also returns the simulated trunk's call id. The trunk
// sends echoPattern once answered.
func (c *client) inboundCallSIP(st *stack, did string, byeAfterS int) (portalID, sipID string) {
	c.t.Helper()
	before := map[string]bool{}
	for _, r := range callRows(c.get("/calls").Doc()) {
		before[r.ID] = true
	}
	var dr struct{ Call string }
	if err := st.hook(context.Background(), http.MethodPost, "/dial",
		map[string]any{"to": did, "from": plan.InboundCaller, "bye_after_s": byeAfterS,
			"media": "pattern", "pattern": hex.EncodeToString(echoPattern)}, &dr); err != nil {
		c.t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, r := range callRows(c.get("/calls").Doc()) {
			if !before[r.ID] && slices.ContainsFunc(r.Cells, func(s string) bool { return strings.Contains(s, did) }) {
				return r.ID, dr.Call
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	c.t.Fatalf("no portal call for the inbound call to %s (sip call %s)", did, dr.Call)
	return "", ""
}

func TestInboundRouted(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.80")
	c.armDID(plan.DIDRouted, url.Values{"action": {"stream"}, "mode": {"echo"}, "reject_status": {"486"}})
	id, sipID := c.inboundCallSIP(st, plan.DIDRouted, 3)
	j := c.waitFinal(id, 20*time.Second)
	if j.Direction != "inbound" || j.DID != plan.DIDRouted {
		t.Fatalf("inbound call: direction %q, did %q", j.Direction, j.DID)
	}
	// The edge's signed offer, then the portal's 200 answer to it.
	if !slices.ContainsFunc(j.Events, func(e web.EventJSON) bool {
		return e.Kind == "offer" && e.Name == "inbound-offer" && e.Sig == "valid"
	}) {
		t.Fatalf("no validly signed offer in the timeline:\n%s", dump(j.Events))
	}
	if !slices.ContainsFunc(j.Events, func(e web.EventJSON) bool {
		return e.Kind == "offer" && e.Name == "offer.answer" && e.HTTPStatus == http.StatusOK
	}) {
		t.Fatalf("no 200 answer to the offer in the timeline:\n%s", dump(j.Events))
	}
	if !hasEvent(j, "ws", "start") || j.WS.Counts["in:media"] == 0 {
		t.Fatalf("no media socket with media:\n%s", dump(j))
	}
	// The start frame names the DID (raw event JSON, served as application/json).
	start := j.Events[slices.IndexFunc(j.Events, func(e web.EventJSON) bool { return e.Kind == "ws" && e.Name == "start" })]
	raw := c.do(http.MethodGet, fmt.Sprintf("/calls/%s/events/%d.json", url.PathEscape(id), start.Seq), nil, nil)
	var frame map[string]any
	if raw.Status != http.StatusOK || json.Unmarshal([]byte(raw.Body), &frame) != nil || !strings.Contains(raw.Body, plan.DIDRouted) {
		t.Fatalf("raw start event: %d %s", raw.Status, raw.Body)
	}
	if !hasEvent(j, "callback", "inbound-status") {
		t.Fatalf("no valid inbound-status callback:\n%s", dump(j.Events))
	}
	wantFinal(t, j, "completed", "null", "remote")
	// The trunk's pattern came back through the edge: the portal echoed it.
	st.waitSimCall(t, sipID, 5*time.Second, "echo of the pattern", func(x simCall) bool { return isEcho(x.RTP.LastAudio) })
}

func TestInboundRejected(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.81")
	c.armDID(plan.DIDRejected, url.Values{"action": {"reject"}, "reject_status": {"486"}, "mode": {"echo"}})
	id := c.inboundCall(st, plan.DIDRejected, 0)
	j := c.waitFinal(id, 15*time.Second)
	wantFinal(t, j, "canceled", "declined", "local")
	if intp(j.Final.SIPStatus) != "486" || j.Final.Answered || j.WS.Sockets != 0 {
		t.Fatalf("rejected: %s", dump(j))
	}
	if !hasEvent(j, "callback", "inbound-status") {
		t.Fatalf("no valid inbound-status callback:\n%s", dump(j.Events))
	}
}

func TestInboundTimeout(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.82")
	c.armDID(plan.DIDTimeout, url.Values{"action": {"no_answer"}, "reject_status": {"486"}, "mode": {"echo"}})
	id := c.inboundCall(st, plan.DIDTimeout, 0)
	j := c.waitFinal(id, 20*time.Second)
	wantFinal(t, j, "no_answer", "offer_timeout", "system")
	if intp(j.Final.SIPStatus) != "480" || j.Final.Answered {
		t.Fatalf("offer timeout: %s", dump(j.Final))
	}
}

// ---------------------------------------------------------------------------------------

// TestRepushOnNewBootID restarts the edge, so it does not run in parallel: Go runs it
// before every parallel test starts.
func TestRepushOnNewBootID(t *testing.T) {
	st, c := session(t, "198.51.100.90")
	const did = "+918000000009"
	c.armDID(did, url.Values{"action": {"stream"}, "mode": {"echo"}, "reject_status": {"486"}})
	bootBefore := text(findTestID(c.get("/").Doc(), "boot-id"))
	if bootBefore == "" || bootBefore == "?" {
		t.Fatalf("status page shows no boot id")
	}

	if err := st.restartEdge(); err != nil {
		t.Fatal(err)
	}
	restarted := time.Now()

	// The edge starts empty and says so with its edge-started callback; the portal, whose own
	// poll is a minute apart here, checks the boot id and pushes trunk and DID again.
	deadline := restarted.Add(15 * time.Second)
	for {
		var trunks api.TrunkList
		var dids api.DidList
		_, err1 := st.edgeGet(context.Background(), "/v1/trunks", &trunks)
		_, err2 := st.edgeGet(context.Background(), "/v1/dids", &dids)
		if err1 == nil && err2 == nil &&
			slices.ContainsFunc(trunks.Items, func(x api.Trunk) bool { return x.Id == simTrunk }) &&
			slices.ContainsFunc(dids.Items, func(x api.Did) bool { return x.Number == did }) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no re-push within %v: trunks %s dids %s", time.Since(restarted), dump(trunks), dump(dids))
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("re-pushed %v after the edge was ready again", time.Since(restarted).Round(time.Millisecond))
	if d := time.Since(restarted); d > 5*time.Second {
		t.Errorf("re-push took %v (SYNC_INTERVAL 1m: the edge-started callback should drive it)", d)
	}
	waitBoot := time.Now().Add(10 * time.Second)
	for text(findTestID(c.get("/").Doc(), "boot-id")) == bootBefore {
		if time.Now().After(waitBoot) {
			t.Fatal("status page still shows the old boot id")
		}
		time.Sleep(200 * time.Millisecond)
	}

	id := c.dial(dialForm(simTrunk, "+919990000101", "echo"))
	c.waitCall(id, 15*time.Second, "answer", func(j web.CallJSON) bool { return hasEvent(j, "callback", "answer") })
	c.hangup(id)
	wantFinal(t, c.waitFinal(id, 10*time.Second), "completed", "null", "local")
}

func TestBadCallbackSignature(t *testing.T) {
	t.Parallel()
	st, c := session(t, "198.51.100.100")
	id := c.dial(dialForm(simTrunk, "+919990000102", "echo"))
	c.waitCall(id, 15*time.Second, "answer", func(j web.CallJSON) bool { return hasEvent(j, "callback", "answer") })

	// A forged hangup for the live call, signed with a secret the edge does not have.
	body := fmt.Appendf(nil, `{"event":"hangup","event_id":"evt_forged_%d","call_id":%q,"consumer_id":%q,"status":"failed","reason":"internal_error","ended_by":"system","answered":true,"occurred_at":%q}`,
		time.Now().UnixNano(), id, consumerID, time.Now().UTC().Format(time.RFC3339Nano))
	cbURL := st.PortalURL + "/gossip/callbacks"
	req, err := http.NewRequest(http.MethodPost, cbURL, strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	signing.SetHeaders(req.Header, []string{randomSecret("gsk_wrong_")}, http.MethodPost, cbURL, consumerID, time.Now(), body)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("forged callback: %d, want 401", resp.StatusCode)
	}

	j := c.callJSON(id)
	if j.Final != nil || !j.Live {
		t.Fatalf("forged hangup was applied: %s", dump(j))
	}
	if !slices.ContainsFunc(j.Unverified, func(e web.EventJSON) bool {
		return e.Name == "hangup" && e.Sig == "invalid" && e.SigLabel == "invalid (signature_mismatch)" && !e.Trusted
	}) {
		t.Fatalf("unverified deliveries: %s", dump(j.Unverified))
	}
	detail := c.get("/calls/"+url.PathEscape(id)).mustOK(t, "call detail")
	if findTestID(detail.Doc(), "not-applied") == nil || !strings.Contains(detail.Body, "invalid (signature_mismatch)") {
		t.Fatalf("call detail does not show the invalid delivery:\n%s", visibleText(findTestID(detail.Doc(), "timeline"), 3000))
	}

	// The real hangup still applies.
	c.hangup(id)
	j = c.waitFinal(id, 10*time.Second)
	wantFinal(t, j, "completed", "null", "local")
	if !hasEvent(j, "callback", "hangup") {
		t.Fatalf("no valid hangup:\n%s", dump(j.Events))
	}
}

func TestGuidedExport(t *testing.T) {
	t.Parallel()
	_, c := session(t, "198.51.100.110")
	p := c.post("/checks/meta", url.Values{"trunk": {simTrunk}, "provider": {"simulated"}, "tester": {"e2e"}, "date": {"2026-12-10"}})
	p.mustOK(t, "checks meta")

	p = c.post("/checks/busy/run", url.Values{"number": {plan.Busy}, "from": {"+918045671234"}, "trunk_id": {simTrunk}})
	id, ok := strings.CutPrefix(p.URL.Path, "/calls/")
	if !ok || p.Status != http.StatusOK {
		t.Fatalf("run busy: ended at %s with %d\n%s", p.URL, p.Status, visibleText(p.Doc(), 2000))
	}
	j := c.waitFinal(id, 15*time.Second)
	if j.Final.Status != "busy" || j.CheckRunID == "" {
		t.Fatalf("busy check call: %s", dump(j))
	}

	// The run on the checks page: the portal's comparison says match.
	var runID, auto string
	deadline := time.Now().Add(5 * time.Second)
	for runID == "" || auto != "match" {
		cp := c.get("/checks").mustOK(t, "checks")
		for _, sec := range allTestID(cp.Doc(), "check") {
			if attr(sec, "data-check-id") != "busy" {
				continue
			}
			for _, r := range allTestID(sec, "run") {
				if attr(r, "data-run-id") == j.CheckRunID {
					runID, auto = j.CheckRunID, attr(r, "data-auto")
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("busy run %q on the checks page: auto %q", j.CheckRunID, auto)
		}
		time.Sleep(200 * time.Millisecond)
	}

	const notes = "486 seen | Q.850 17\nsecond line"
	c.post("/checks/busy/result", url.Values{"run": {runID}, "verdict": {"pass"}, "notes": {notes}}).mustOK(t, "check result")

	md := c.get("/checks/export.md").mustOK(t, "export.md").Body
	var row string
	for _, l := range strings.Split(md, "\n") {
		if strings.HasPrefix(l, "| 2.14 | Busy") {
			row = l
		}
	}
	if row == "" {
		t.Fatalf("export.md has no 2.14 Busy row:\n%s", md)
	}
	for _, want := range []string{id, "pass", `486 seen \| Q.850 17<br>second line`, "busy"} {
		if !strings.Contains(row, want) {
			t.Errorf("2.14 row lacks %q:\n%s", want, row)
		}
	}
	if !strings.Contains(md, "Trunk: "+simTrunk+"  Provider: simulated  Date: 2026-12-10  Tested by: e2e") {
		t.Errorf("export.md header:\n%s", md[:min(len(md), 400)])
	}

	raw := c.get("/checks/export.json").mustOK(t, "export.json").Body
	var exp map[string]any
	if err := json.Unmarshal([]byte(raw), &exp); err != nil {
		t.Fatalf("export.json: %v\n%s", err, raw)
	}
	if !strings.Contains(raw, runID) || !strings.Contains(raw, `"pass"`) {
		t.Fatalf("export.json lacks the run:\n%s", raw)
	}
}
