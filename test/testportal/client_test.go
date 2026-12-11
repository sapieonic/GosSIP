//go:build testportal

package testportal

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/sapieonic/gossip/internal/testportal/web"
)

// client is one browser-like session on the portal: a cookie jar, the session's CSRF
// token read from the HTML, and its own client address (X-Forwarded-For, believed from
// loopback), so that one test's failed logins never lock another test out.
type client struct {
	t    testing.TB
	st   *stack
	hc   *http.Client
	xff  string
	csrf string
}

func newClient(t testing.TB, st *stack, clientIP string) *client {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	return &client{t: t, st: st, xff: clientIP, hc: &http.Client{Jar: jar, Timeout: 20 * time.Second}}
}

// page is one answer from the portal.
type page struct {
	Status int
	URL    *url.URL // after redirects
	Body   string
	doc    *html.Node
}

func (p *page) Doc() *html.Node {
	if p.doc == nil {
		d, err := html.Parse(strings.NewReader(p.Body))
		if err != nil {
			panic(err)
		}
		p.doc = d
	}
	return p.doc
}

func (c *client) do(method, path string, form url.Values, hdr http.Header) *page {
	c.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.st.PortalURL+path, body)
	if err != nil {
		c.t.Fatal(err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if method != http.MethodGet {
		req.Header.Set("Origin", c.st.PortalURL)
	}
	if c.xff != "" {
		req.Header.Set("X-Forwarded-For", c.xff)
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		c.t.Fatalf("%s %s: reading: %v", method, path, err)
	}
	return &page{Status: resp.StatusCode, URL: resp.Request.URL, Body: string(b)}
}

func (c *client) get(path string) *page {
	c.t.Helper()
	p := c.do(http.MethodGet, path, nil, nil)
	if tok := csrfOf(p.Doc()); tok != "" && p.URL.Path != "/login" {
		c.csrf = tok
	}
	return p
}

// post posts form with the session's CSRF token (unless form sets csrf itself).
func (c *client) post(path string, form url.Values) *page {
	c.t.Helper()
	if form == nil {
		form = url.Values{}
	}
	if !form.Has("csrf") {
		if c.csrf == "" {
			c.get("/")
		}
		form.Set("csrf", c.csrf)
	}
	return c.do(http.MethodPost, path, form, nil)
}

// mustOK fails the test unless the page answered 200.
func (p *page) mustOK(t testing.TB, what string) *page {
	t.Helper()
	if p.Status != http.StatusOK {
		t.Fatalf("%s: HTTP %d at %s\n%s", what, p.Status, p.URL, visibleText(p.Doc(), 3000))
	}
	return p
}

// login signs in and keeps the session's CSRF token.
func (c *client) login() {
	c.t.Helper()
	p := c.tryLogin(portalUser, c.st.Password)
	if p.URL.Path != "/" || p.Status != http.StatusOK {
		c.t.Fatalf("login: ended at %s with %d:\n%s", p.URL, p.Status, visibleText(p.Doc(), 2000))
	}
	c.csrf = csrfOf(p.Doc())
	if c.csrf == "" {
		c.t.Fatal("login: no CSRF token on the status page")
	}
}

// tryLogin posts the login form with the pre-session token of a fresh login page.
func (c *client) tryLogin(user, password string) *page {
	c.t.Helper()
	lp := c.do(http.MethodGet, "/login", nil, nil)
	tok := csrfOf(lp.Doc())
	if tok == "" {
		c.t.Fatalf("login page has no csrf field:\n%s", lp.Body)
	}
	return c.do(http.MethodPost, "/login", url.Values{"csrf": {tok}, "username": {user}, "password": {password}}, nil)
}

// callJSON reads the portal's JSON view of a call.
func (c *client) callJSON(id string) web.CallJSON {
	c.t.Helper()
	p := c.do(http.MethodGet, "/calls/"+url.PathEscape(id), nil, http.Header{"Accept": {"application/json"}})
	if p.Status != http.StatusOK {
		c.t.Fatalf("call %s: HTTP %d: %s", id, p.Status, p.Body)
	}
	var j web.CallJSON
	if err := json.Unmarshal([]byte(p.Body), &j); err != nil {
		c.t.Fatalf("call %s: %v\n%s", id, err, p.Body)
	}
	return j
}

// waitCall polls the call's JSON view until cond holds.
func (c *client) waitCall(id string, d time.Duration, what string, cond func(web.CallJSON) bool) web.CallJSON {
	c.t.Helper()
	deadline := time.Now().Add(d)
	for {
		j := c.callJSON(id)
		if cond(j) {
			return j
		}
		if time.Now().After(deadline) {
			b, _ := json.MarshalIndent(j, "", "  ")
			c.t.Fatalf("call %s: %s not reached after %v:\n%s", id, what, d, b)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// waitFinal waits for the call's final outcome (hangup or inbound-status).
func (c *client) waitFinal(id string, d time.Duration) web.CallJSON {
	c.t.Helper()
	return c.waitCall(id, d, "final", func(j web.CallJSON) bool { return j.Final != nil && !j.Live })
}

// dial posts the dial form and returns the call id from the redirect.
func (c *client) dial(form url.Values) string {
	c.t.Helper()
	p := c.post("/dial", form)
	id, ok := strings.CutPrefix(p.URL.Path, "/calls/")
	if !ok || p.Status != http.StatusOK {
		c.t.Fatalf("dial %s: ended at %s with %d:\n%s", form.Get("to"), p.URL, p.Status, visibleText(p.Doc(), 3000))
	}
	return id
}

func dialForm(trunk, to, mode string) url.Values {
	return url.Values{"to": {to}, "from": {"+918045671234"}, "trunk_id": {trunk}, "mode": {mode}}
}

// trunkForm is the trunk form for the simulated trunk with ip authentication.
func (st *stack) trunkForm(id string) url.Values {
	return url.Values{
		"id": {id}, "host": {trunkIP}, "port": {fmt.Sprint(st.TrunkPort)}, "transport": {"udp"},
		"auth_mode": {"ip"}, "number_format": {"e164_plus"}, "caller_id_header": {"from"},
		"allowed_prefixes": {"+91"}, "inbound_source_cidrs": {trunkIP + "/32"},
		"max_channels": {"6"}, "cps": {"10"}, "options_enabled": {"false"},
	}
}

// pushTrunk posts the trunk form and fails unless the edge accepted it: the portal then
// redirects to the trunks list (POST-redirect-GET), which shows the trunk.
func (c *client) pushTrunk(form url.Values) *page {
	c.t.Helper()
	p := c.post("/trunks", form)
	if p.Status != http.StatusOK || p.URL.Path != "/trunks" || findTestID(p.Doc(), "trunk-"+form.Get("id")) == nil {
		c.t.Fatalf("push trunk %s: %d\n%s", form.Get("id"), p.Status, visibleText(p.Doc(), 3000))
	}
	return p
}

// ---------------------------------------------------------------------------------------
// HTML helpers

func attr(n *html.Node, key string) string {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val
		}
	}
	return ""
}

func walk(n *html.Node, f func(*html.Node) bool) {
	if !f(n) {
		return
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, f)
	}
}

func findAll(root *html.Node, match func(*html.Node) bool) []*html.Node {
	var out []*html.Node
	walk(root, func(n *html.Node) bool {
		if n.Type == html.ElementNode && match(n) {
			out = append(out, n)
		}
		return true
	})
	return out
}

func findTestID(root *html.Node, id string) *html.Node {
	all := findAll(root, func(n *html.Node) bool { return attr(n, "data-testid") == id })
	if len(all) == 0 {
		return nil
	}
	return all[0]
}

func allTestID(root *html.Node, id string) []*html.Node {
	return findAll(root, func(n *html.Node) bool { return attr(n, "data-testid") == id })
}

// csrfOf returns the value of the first input named csrf.
func csrfOf(root *html.Node) string {
	for _, n := range findAll(root, func(n *html.Node) bool { return n.Data == "input" && attr(n, "name") == "csrf" }) {
		return attr(n, "value")
	}
	return ""
}

// text returns the visible text of n, whitespace collapsed.
func text(n *html.Node) string {
	if n == nil {
		return ""
	}
	var b strings.Builder
	walk(n, func(x *html.Node) bool {
		if x.Type == html.ElementNode && (x.Data == "script" || x.Data == "style") {
			return false
		}
		if x.Type == html.TextNode {
			b.WriteString(x.Data)
			b.WriteByte(' ')
		}
		return true
	})
	return strings.Join(strings.Fields(b.String()), " ")
}

func visibleText(root *html.Node, max int) string {
	s := text(root)
	if len(s) > max {
		s = s[:max] + "…"
	}
	return s
}

// callRow is one row of the live calls page.
type callRow struct {
	ID    string
	Cells []string
}

func callRows(root *html.Node) []callRow {
	var out []callRow
	for _, tr := range allTestID(root, "call-row") {
		r := callRow{ID: attr(tr, "data-call-id")}
		for td := tr.FirstChild; td != nil; td = td.NextSibling {
			if td.Type == html.ElementNode && td.Data == "td" {
				r.Cells = append(r.Cells, text(td))
			}
		}
		out = append(out, r)
	}
	return out
}

type htmlNode = html.Node
