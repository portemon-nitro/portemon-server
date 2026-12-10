package server

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"

	"github.com/portemon-nitro/portemon-server/internal/config"
)

// clientKey derives the admission peer: forwarded addresses are
// honored only from a trusted peer (a loopback peer, or an exact
// configured proxy IP/CIDR), IPv6 peers coalesce to their /64.
func TestClientKeyTrustedProxy(t *testing.T) {
	cases := []struct {
		name    string
		trusted []netip.Prefix
		remote  string
		forward string
		want    string
	}{
		{name: "loopback peer honors forwarded", remote: "127.0.0.1:9000", forward: "203.0.113.7", want: "203.0.113.7"},
		{name: "direct peer ignores forwarded", remote: "198.51.100.9:9000", forward: "203.0.113.7", want: "198.51.100.9"},
		{
			name:    "configured proxy IP honors forwarded",
			trusted: []netip.Prefix{netip.MustParsePrefix("172.18.0.2/32")},
			remote:  "172.18.0.2:9000",
			forward: "203.0.113.7, 10.0.0.1",
			want:    "203.0.113.7",
		},
		{
			name:    "configured proxy CIDR honors forwarded",
			trusted: []netip.Prefix{netip.MustParsePrefix("172.18.0.0/16")},
			remote:  "172.18.5.4:9000",
			forward: "203.0.113.8",
			want:    "203.0.113.8",
		},
		{
			name:    "unconfigured private peer does not honor forwarded",
			trusted: []netip.Prefix{netip.MustParsePrefix("172.18.0.2/32")},
			remote:  "172.19.0.2:9000",
			forward: "203.0.113.7",
			want:    "172.19.0.2",
		},
		{
			name:    "trusted proxy with unparseable forwarded keeps peer",
			trusted: []netip.Prefix{netip.MustParsePrefix("172.18.0.2/32")},
			remote:  "172.18.0.2:9000",
			forward: "not-an-ip",
			want:    "172.18.0.2",
		},
		{name: "ipv4-mapped peer unmaps", remote: "[::ffff:203.0.113.7]:9000", want: "203.0.113.7"},
		{name: "forwarded ipv6 keeps /64", remote: "127.0.0.1:9000", forward: "2001:db8:abcd:12::99", want: "2001:db8:abcd:12::"},
		{name: "ipv6 peer keeps /64", remote: "[2001:db8:abcd:12::99]:9000", want: "2001:db8:abcd:12::"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &Server{cfg: config.Config{TrustedProxies: tc.trusted}}
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			if tc.forward != "" {
				r.Header.Set("X-Forwarded-For", tc.forward)
			}
			if got := s.clientKey(r); got != tc.want {
				t.Errorf("clientKey() = %q, want %q", got, tc.want)
			}
		})
	}
}
