package config

import (
	"errors"
	"slices"
	"testing"
)

func TestForTestDerived(t *testing.T) {
	c := ForTest()
	if c.CallbackURL != "https://portal.test/gossip/callbacks" || c.OfferURL != "https://portal.test/gossip/offers" ||
		c.MediaURLPrefix != "wss://portal.test/gossip/media/" {
		t.Fatalf("derived = %q %q %q", c.CallbackURL, c.OfferURL, c.MediaURLPrefix)
	}
	want := []string{
		"GOSSIP_CONSUMER_TESTPORTAL_CALLBACK_URL=https://portal.test/gossip/callbacks",
		"GOSSIP_CONSUMER_TESTPORTAL_INBOUND_OFFER_URL=https://portal.test/gossip/offers",
		"GOSSIP_CONSUMER_TESTPORTAL_ALLOWED_URL_PREFIXES=https://portal.test/gossip/,wss://portal.test/gossip/media/",
	}
	if got := c.EdgeEnv(); !slices.Equal(got, want) {
		t.Fatalf("EdgeEnv = %q", got)
	}
}

func TestSetDerivedDev(t *testing.T) {
	c := Config{PublicURL: "http://127.0.0.1:8088/"}
	if err := c.SetDerived(); err != nil {
		t.Fatal(err)
	}
	if c.PublicURL != "http://127.0.0.1:8088" || c.MediaURLPrefix != "ws://127.0.0.1:8088/gossip/media/" {
		t.Fatalf("got %q %q", c.PublicURL, c.MediaURLPrefix)
	}
	for _, bad := range []string{"", "ftp://h", "https://h/path", "https://"} {
		c := Config{PublicURL: bad}
		if err := c.SetDerived(); err == nil {
			t.Errorf("SetDerived(%q) accepted", bad)
		}
	}
}

func TestLoadNotImplemented(t *testing.T) {
	_, err := Load(func(string) (string, bool) { return "", false })
	var ce *Error
	if !errors.As(err, &ce) || len(ce.Problems) == 0 {
		t.Fatalf("Load error = %v", err)
	}
}
