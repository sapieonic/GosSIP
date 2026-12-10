package media

import (
	"strings"
	"testing"

	"github.com/sapieonic/gossip/internal/testportal/model"
)

type peer struct{ closed int }

func (p *peer) SendPCM([]byte) bool               { return true }
func (p *peer) SendState(model.MediaMode, string) {}
func (p *peer) Close(code int, _ string)          { p.closed = code }

func TestFakeSessions(t *testing.T) {
	f := NewFakeSessions("wss://portal.test/gossip/media/")
	url, sid := f.NewStream(model.ModeEcho, "")
	if !strings.HasSuffix(url, "/"+sid) || !strings.HasPrefix(url, f.Base) {
		t.Fatalf("NewStream = %q %q", url, sid)
	}
	if err := f.SetMode("c1", model.ModeTone, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.SetMode("c1", "loud", ""); err == nil {
		t.Fatal("unknown mode accepted")
	}
	if m, _ := f.Mode("c1"); m != model.ModeTone || f.Clears("c1") != 1 {
		t.Fatalf("mode %q clears %d", m, f.Clears("c1"))
	}
	if n, _ := f.SendMark("c1"); n != "tp-1" {
		t.Fatalf("mark = %q", n)
	}
	a, b := &peer{}, &peer{}
	_, _ = f.AttachBrowser("c1", a)
	detach, _ := f.AttachBrowser("c1", b)
	if a.closed != 4000 {
		t.Fatalf("first browser closed with %d", a.closed)
	}
	detach()
	if _, ok := f.Browser("c1"); ok {
		t.Fatal("browser still attached after detach")
	}
}

func TestFakeClips(t *testing.T) {
	var c FakeClips
	info, err := c.Add("hello", make([]byte, 161))
	if err != nil || info.Frames != 2 {
		t.Fatalf("Add = %+v %v", info, err)
	}
	fr, ok := c.Frames("hello")
	if !ok || len(fr) != 2 || fr[1][1] != 0xD5 {
		t.Fatalf("Frames = %d %v", len(fr), ok)
	}
	c.Delete("hello")
	if len(c.List()) != 0 {
		t.Fatal("clip not deleted")
	}
}
