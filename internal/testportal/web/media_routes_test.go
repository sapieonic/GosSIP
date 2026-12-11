package web

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/sapieonic/gossip/internal/testportal/auth"
	"github.com/sapieonic/gossip/internal/testportal/media"
	"github.com/sapieonic/gossip/internal/testportal/model"
)

const audioCall = "call_01KBZ3V8Q6W2M5N7P9R1T3X5Y7"

func audioServer(t *testing.T) (*httptest.Server, Deps) {
	t.Helper()
	d := fakeDeps()
	d.Store.UpdateCall(audioCall, func(c *model.CallView) { c.Mode = model.ModeBrowser })
	srv := httptest.NewServer(newTestServer(t, d))
	t.Cleanup(srv.Close)
	return srv, d
}

func dialAudio(t *testing.T, srv *httptest.Server, callID, origin string) (*websocket.Conn, int, error) {
	t.Helper()
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/calls/"+callID+"/audio", &websocket.DialOptions{HTTPHeader: h})
	status := 0
	if resp != nil {
		status = resp.StatusCode
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
	}
	if err == nil {
		t.Cleanup(func() { _ = conn.CloseNow() })
	}
	return conn, status, err
}

func ctx5(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestAudioWrongOriginRefused(t *testing.T) {
	srv, d := audioServer(t)
	for _, origin := range []string{"", "https://evil.test", "http://portal.test", "https://portal.test.evil.test"} {
		if _, status, err := dialAudio(t, srv, audioCall, origin); err == nil || status != http.StatusForbidden {
			t.Fatalf("origin %q: status %d err %v", origin, status, err)
		}
	}
	if _, status, err := dialAudio(t, srv, "call_unknown", d.Cfg.PublicURL); err == nil || status != http.StatusNotFound {
		t.Fatalf("unknown call: status %d err %v", status, err)
	}
}

func TestAudioHelloNeedsCSRF(t *testing.T) {
	srv, d := audioServer(t)
	for _, hello := range []string{
		`{"type":"hello","talk":true}`,
		`{"type":"hello","csrf":"wrong","talk":true}`,
		`{"type":"hello","csrf":"` + auth.FakeCSRF + `x","talk":false}`,
		`{"csrf":"` + auth.FakeCSRF + `"}`,
	} {
		conn, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL)
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx5(t), websocket.MessageText, []byte(hello)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := conn.Read(ctx5(t)); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("%s: %v", hello, err)
		}
	}
	if _, ok := d.Media.(*media.FakeSessions).Browser(audioCall); ok {
		t.Fatal("a browser without the CSRF token was attached")
	}
}

func TestAudioSecondBrowserReplacesFirst(t *testing.T) {
	srv, d := audioServer(t)
	fake := d.Media.(*media.FakeSessions)
	hello := []byte(`{"type":"hello","csrf":"` + auth.FakeCSRF + `","talk":true}`)
	first, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Write(ctx5(t), websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first browser attached", func() bool { _, ok := fake.Browser(audioCall); return ok })
	b1, _ := fake.Browser(audioCall)
	second, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := second.Write(ctx5(t), websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	if _, _, err := first.Read(ctx5(t)); websocket.CloseStatus(err) != 4000 {
		t.Fatalf("first browser: %v, want close 4000", err)
	}
	b2, ok := fake.Browser(audioCall)
	if !ok || b2 == b1 {
		t.Fatal("second browser not attached")
	}
	// The server side of the browser socket sends PCM as binary messages.
	pcm := bytes.Repeat([]byte{1, 2}, media.PCMFrameBytes/2)
	b2.SendPCM(pcm)
	typ, msg, err := second.Read(ctx5(t))
	if err != nil || typ != websocket.MessageBinary || !bytes.Equal(msg, pcm) {
		t.Fatalf("browser got %v %d bytes %v", typ, len(msg), err)
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestHookRoutesRegistered(t *testing.T) {
	s := newTestServer(t, fakeDeps())
	want := map[string]int64{
		"POST /gossip/callbacks":  64 << 10,
		"POST /gossip/offers":     16 << 10,
		"GET /gossip/media/{sid}": DefaultBodyLimit,
		"POST /clips":             clipUploadLimit,
	}
	for _, r := range s.Routes() {
		if limit, ok := want[r.Pattern]; ok {
			if (r.Class != ClassHook && strings.HasPrefix(r.Path, "/gossip/")) || r.BodyLimit != limit {
				t.Fatalf("%s: class %v limit %d", r.Pattern, r.Class, r.BodyLimit)
			}
			delete(want, r.Pattern)
		}
	}
	if len(want) != 0 {
		t.Fatalf("not registered: %v", want)
	}
	// Unsigned edge requests are refused; with the fake media sessions no stream is known.
	if w := do(t, s, http.MethodPost, "/gossip/callbacks", nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned callback: %d", w.Code)
	}
	if w := do(t, s, http.MethodGet, "/gossip/media/fake-1", nil); w.Code != http.StatusNotFound {
		t.Fatalf("media with the fake sessions: %d", w.Code)
	}
}

// wav16k returns a 0.2 s 1 kHz PCM16 WAV at 16 kHz.
func wav16k() []byte {
	var data []byte
	for i := range 3200 {
		data = binary.LittleEndian.AppendUint16(data, uint16(int16(8000*math.Sin(2*math.Pi*1000*float64(i)/16000))))
	}
	fmtc := make([]byte, 16)
	binary.LittleEndian.PutUint16(fmtc[0:], 1)
	binary.LittleEndian.PutUint16(fmtc[2:], 1)
	binary.LittleEndian.PutUint32(fmtc[4:], 16000)
	binary.LittleEndian.PutUint32(fmtc[8:], 32000)
	binary.LittleEndian.PutUint16(fmtc[12:], 2)
	binary.LittleEndian.PutUint16(fmtc[14:], 16)
	chunk := func(id string, b []byte) []byte {
		return append(binary.LittleEndian.AppendUint32([]byte(id), uint32(len(b))), b...)
	}
	body := append([]byte("WAVE"), chunk("fmt ", fmtc)...)
	body = append(body, chunk("data", data)...)
	return chunk("RIFF", body)
}

func upload(t *testing.T, h http.Handler, csrf, id, filename string, file []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if csrf != "" {
		_ = mw.WriteField(auth.CSRFField, csrf)
	}
	if id != "" {
		_ = mw.WriteField("id", id)
	}
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fw.Write(file)
	_ = mw.Close()
	r := httptest.NewRequest(http.MethodPost, "/clips", &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

// busyClips is a clip library that is always decoding another upload.
type busyClips struct{ media.FakeClips }

func (*busyClips) Add(string, []byte) (media.ClipInfo, error) {
	return media.ClipInfo{}, media.ErrDecodeBusy
}

// TestClipUploadBusy: an upload while another is being decoded gets 503 with Retry-After
// and a clear message.
func TestClipUploadBusy(t *testing.T) {
	d := fakeDeps()
	d.Clips = &busyClips{}
	w := upload(t, newTestServer(t, d), auth.FakeCSRF, "", "hello.wav", wav16k())
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" ||
		!strings.Contains(w.Body.String(), "Another clip is being decoded") {
		t.Fatalf("busy upload = %d %q\n%s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

func TestClipsPages(t *testing.T) {
	d := fakeDeps()
	d.Clips = media.NewClips(d.Clock)
	s := newTestServer(t, d)
	if w := do(t, s, http.MethodGet, "/clips", nil); w.Code != 200 || !strings.Contains(w.Body.String(), Banner) ||
		!strings.Contains(w.Body.String(), "No clips yet.") {
		t.Fatalf("GET /clips = %d\n%s", w.Code, w.Body)
	}
	if w := upload(t, s, "", "", "Hello There.wav", wav16k()); w.Code != http.StatusForbidden {
		t.Fatalf("upload without CSRF: %d", w.Code)
	}
	w := upload(t, s, auth.FakeCSRF, "", "Hello There.wav", wav16k())
	body := w.Body.String()
	if w.Code != http.StatusCreated || !strings.Contains(body, `data-testid="clip-hello-there"`) || !strings.Contains(body, "16000 Hz") {
		t.Fatalf("upload = %d\n%s", w.Code, body)
	}
	if w := upload(t, s, auth.FakeCSRF, "junk", "x.wav", []byte("not a wav file at all")); w.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(w.Body.String(), "not a WAV file") {
		t.Fatalf("junk upload = %d\n%s", w.Code, w.Body)
	}
	if w := upload(t, s, auth.FakeCSRF, "Bad Id", "x.wav", wav16k()); w.Code != http.StatusBadRequest {
		t.Fatalf("bad id = %d", w.Code)
	}
	big := make([]byte, media.MaxUploadBytes+1)
	if w := upload(t, s, auth.FakeCSRF, "big", "big.wav", big); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("big upload = %d", w.Code)
	}
	r := httptest.NewRequest(http.MethodPost, "/clips/hello-there/delete", strings.NewReader(auth.CSRFField+"="+auth.FakeCSRF))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	dw := httptest.NewRecorder()
	s.ServeHTTP(dw, r)
	if dw.Code != http.StatusSeeOther || len(d.Clips.List()) != 0 {
		t.Fatalf("delete = %d, %d clips", dw.Code, len(d.Clips.List()))
	}
	got := strings.Join(d.Audit.(*auth.FakeAuditor).Actions(), ",")
	if got != "csrf.reject,clip.upload,clip.upload,clip.upload,clip.upload,clip.delete" {
		t.Fatalf("audit %s", got)
	}
}

// expiringAuth is the fake manager whose session can be ended.
type expiringAuth struct {
	auth.FakeManager
	gone *atomic.Bool
}

func (m expiringAuth) Session(r *http.Request) (*auth.Session, bool) {
	if m.gone.Load() {
		return nil, false
	}
	return m.FakeManager.Session(r)
}

// openAudio dials the audio socket and sends a good hello; it returns once attached.
func openAudio(t *testing.T, srv *httptest.Server, d Deps) *websocket.Conn {
	t.Helper()
	conn, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Write(ctx5(t), websocket.MessageText, []byte(`{"type":"hello","csrf":"`+auth.FakeCSRF+`","talk":false}`)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "browser attached", func() bool { _, ok := d.Media.(*media.FakeSessions).Browser(audioCall); return ok })
	return conn
}

// readUntilClosed reads (and drops state messages) until the socket closes.
func readUntilClosed(t *testing.T, c *websocket.Conn) error {
	t.Helper()
	for {
		if _, _, err := c.Read(ctx5(t)); err != nil {
			return err
		}
	}
}

// TestAudioClosedWhenSessionEnds: a browser audio socket does not outlive its session: it
// is closed with 1008 once the session expires, and at once when the user signs out.
func TestAudioClosedWhenSessionEnds(t *testing.T) {
	t.Run("expiry", func(t *testing.T) {
		d := fakeDeps()
		gone := &atomic.Bool{}
		d.Auth = expiringAuth{gone: gone}
		d.Store.UpdateCall(audioCall, func(c *model.CallView) { c.Mode = model.ModeBrowser })
		s := newTestServer(t, d)
		s.audioCheck = 20 * time.Millisecond
		srv := httptest.NewServer(s)
		t.Cleanup(srv.Close)
		conn := openAudio(t, srv, d)
		gone.Store(true)
		if err := readUntilClosed(t, conn); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("after expiry: %v, want close 1008", err)
		}
	})
	t.Run("logout", func(t *testing.T) {
		srv, d := audioServer(t)
		conn := openAudio(t, srv, d)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/logout", strings.NewReader(auth.CSRFField+"="+auth.FakeCSRF))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		cl := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		resp, err := cl.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusSeeOther {
			t.Fatalf("logout = %d", resp.StatusCode)
		}
		if err := readUntilClosed(t, conn); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
			t.Fatalf("after logout: %v, want close 1008", err)
		}
	})
}

// TestAudioOverLimitCloses1013: beyond media.MaxBrowsers sockets the upgrade is accepted
// and closed with 1013 (try again later), which a browser can see (an HTTP 503 before the
// upgrade reaches it only as 1006).
func TestAudioOverLimitCloses1013(t *testing.T) {
	srv, d := audioServer(t)
	for range media.MaxBrowsers {
		if _, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL); err != nil {
			t.Fatal(err)
		}
	}
	conn, _, err := dialAudio(t, srv, audioCall, d.Cfg.PublicURL)
	if err != nil {
		t.Fatalf("over the limit: upgrade refused: %v", err)
	}
	if _, _, err := conn.Read(ctx5(t)); websocket.CloseStatus(err) != websocket.StatusTryAgainLater {
		t.Fatalf("over the limit: %v, want close 1013", err)
	}
}
