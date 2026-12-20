package adminapi

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

// TestClientAddressBehindATrustedProxy: a header is believed only from a
// trusted peer, and only as far as trusted proxies vouch for it; whatever a
// client writes itself - from outside, or at the left of the chain - never
// becomes its address.
func TestClientAddressBehindATrustedProxy(t *testing.T) {
	t.Parallel()
	proxies := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("fd00:1::/64")}
	xff := ClientAddresses{TrustedProxies: proxies, Header: ClientIPHeaderForwardedFor}
	cf := ClientAddresses{TrustedProxies: proxies, Header: ClientIPHeaderCFConnectingIP}
	for _, c := range []struct {
		name    string
		setting ClientAddresses
		peer    string
		headers map[string][]string
		want    string
	}{
		{
			"off: the peer, whatever the header",
			ClientAddresses{},
			"10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"10.1.2.3",
		},
		{
			"off: no proxies, a header named",
			ClientAddresses{Header: ClientIPHeaderForwardedFor},
			"10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"10.1.2.3",
		},
		{
			"an untrusted peer spoofs X-Forwarded-For", xff, "198.51.100.7:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"198.51.100.7",
		},
		{
			"an untrusted peer spoofs a trusted hop", xff, "198.51.100.7:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9, 10.9.9.9"}},
			"198.51.100.7",
		},
		{
			"an untrusted peer spoofs CF-Connecting-IP", cf, "198.51.100.7:5000",
			map[string][]string{"Cf-Connecting-Ip": {"203.0.113.9"}},
			"198.51.100.7",
		},
		{
			"a trusted proxy names the client", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"203.0.113.9",
		},
		{
			"the client's own entry at the left is not believed", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.9"}},
			"203.0.113.9",
		},
		{
			"two trusted proxies in a chain", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.9, 10.200.0.1"}},
			"203.0.113.9",
		},
		{
			"the chain over several header lines", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"1.2.3.4, 203.0.113.9", "10.200.0.1"}},
			"203.0.113.9",
		},
		{
			"every hop trusted: the leftmost", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"10.7.7.7, 10.200.0.1"}},
			"10.7.7.7",
		},
		{"no header from a trusted proxy", xff, "10.1.2.3:5000", nil, "10.1.2.3"},
		{
			"an unreadable hop stops at the proxy that wrote it", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9, garbage, 10.200.0.1"}},
			"10.200.0.1",
		},
		{
			"an empty hop stops the walk", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9,"}},
			"10.1.2.3",
		},
		{
			"a hop with a port", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9:61000"}},
			"203.0.113.9",
		},
		{
			"a hop of IPv4 written as IPv6", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"::ffff:203.0.113.9"}},
			"203.0.113.9",
		},
		{
			"a hop with a zone is unreadable", xff, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"fe80::1%eth0"}},
			"10.1.2.3",
		},
		{
			"IPv6 behind an IPv6 proxy", xff, "[fd00:1::5]:443",
			map[string][]string{"X-Forwarded-For": {"2001:db8::42"}},
			"2001:db8::42",
		},
		{
			"IPv6 in brackets with a port", xff, "[fd00:1::5]:443",
			map[string][]string{"X-Forwarded-For": {"[2001:db8::42]:51000"}},
			"2001:db8::42",
		},
		{
			"a peer outside the IPv6 proxies' range", xff, "[fd00:2::5]:443",
			map[string][]string{"X-Forwarded-For": {"2001:db8::42"}},
			"fd00:2::5",
		},
		{
			"a trusted peer written as IPv4 in IPv6", xff, "[::ffff:10.1.2.3]:443",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"203.0.113.9",
		},
		{
			"Cloudflare names the client", cf, "10.1.2.3:5000",
			map[string][]string{"Cf-Connecting-Ip": {"203.0.113.9"}, "X-Forwarded-For": {"1.2.3.4"}},
			"203.0.113.9",
		},
		{
			"CF-Connecting-IP given twice is not believed", cf, "10.1.2.3:5000",
			map[string][]string{"Cf-Connecting-Ip": {"203.0.113.9", "1.2.3.4"}},
			"10.1.2.3",
		},
		{
			"CF-Connecting-IP unreadable", cf, "10.1.2.3:5000",
			map[string][]string{"Cf-Connecting-Ip": {"203.0.113.9, 1.2.3.4"}},
			"10.1.2.3",
		},
		{
			"X-Forwarded-For is not read for Cloudflare", cf, "10.1.2.3:5000",
			map[string][]string{"X-Forwarded-For": {"203.0.113.9"}},
			"10.1.2.3",
		},
		{"a peer that cannot be read", xff, "pipe", map[string][]string{"X-Forwarded-For": {"203.0.113.9"}}, "invalid IP"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/buckets", nil)
		r.RemoteAddr = c.peer
		for key, values := range c.headers {
			for _, v := range values {
				r.Header.Add(key, v)
			}
		}
		if got := c.setting.Of(r).String(); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}

	// A chain longer than is read ends at the last proxy read.
	hops := strings.Repeat("10.0.0.1, ", 100) + "10.0.0.2"
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	r.RemoteAddr = "10.1.2.3:5000"
	r.Header.Set("X-Forwarded-For", "203.0.113.9, "+hops)
	if got := xff.Of(r).String(); got != "10.0.0.1" {
		t.Errorf("a chain of 101 trusted hops: %s", got)
	}
}

// TestClientAddressesValidate: ranges from their first address and a
// header this listener reads; a header without proxies is no setting.
func TestClientAddressesValidate(t *testing.T) {
	t.Parallel()
	good := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for name, c := range map[string]struct {
		setting ClientAddresses
		ok      bool
	}{
		"off":                      {ClientAddresses{}, true},
		"X-Forwarded-For":          {ClientAddresses{TrustedProxies: good, Header: ClientIPHeaderForwardedFor}, true},
		"CF-Connecting-IP":         {ClientAddresses{TrustedProxies: good, Header: ClientIPHeaderCFConnectingIP}, true},
		"a header without proxies": {ClientAddresses{Header: ClientIPHeaderForwardedFor}, true},
		"proxies without a header": {ClientAddresses{TrustedProxies: good}, false},
		"an unknown header":        {ClientAddresses{TrustedProxies: good, Header: "x-real-ip"}, false},
		"a range not from its start": {ClientAddresses{
			TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.1.2.3/8")}, Header: ClientIPHeaderForwardedFor,
		}, false},
		"no range": {ClientAddresses{TrustedProxies: []netip.Prefix{{}}, Header: ClientIPHeaderForwardedFor}, false},
	} {
		if err := c.setting.Validate(); (err == nil) != c.ok {
			t.Errorf("%s: Validate = %v", name, err)
		}
	}
}
