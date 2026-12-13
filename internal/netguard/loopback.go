package netguard

import (
	"net/netip"
	"strings"
)

// IsLoopbackHost reports whether host (a URL host without its port, as url.Hostname
// returns it) is "localhost" or a loopback IP literal. Names other than localhost are not
// resolved.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	a, err := netip.ParseAddr(host)
	return err == nil && a.Unmap().IsLoopback()
}
