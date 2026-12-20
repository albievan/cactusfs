package adminapi_test

import (
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"github.com/albievan/cactusfs/internal/adapters/adminapi"
)

// spoofedKey is the access key ID of a credential no store holds.
const spoofedKey = "AKIDSPOOFED000000000"

// TestTheAuditRecordsTheClientBehindATrustedProxy: through the handler, the
// address an audit record names is the client's only when the peer - here
// the test's loopback client - is a proxy the setting trusts; otherwise a
// header that names another address is ignored.
func TestTheAuditRecordsTheClientBehindATrustedProxy(t *testing.T) {
	t.Parallel()
	loopback := []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
	elsewhere := []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}
	for _, c := range []struct {
		name    string
		setting adminapi.ClientAddresses
		want    string
	}{
		{"no proxy trusted", adminapi.ClientAddresses{}, "127.0.0.1"},
		{"the peer is not a trusted proxy", adminapi.ClientAddresses{TrustedProxies: elsewhere, Header: adminapi.ClientIPHeaderForwardedFor}, "127.0.0.1"},
		{"the peer is a trusted proxy", adminapi.ClientAddresses{TrustedProxies: loopback, Header: adminapi.ClientIPHeaderForwardedFor}, "203.0.113.9"},
		{"Cloudflare's header", adminapi.ClientAddresses{TrustedProxies: loopback, Header: adminapi.ClientIPHeaderCFConnectingIP}, "198.51.100.20"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := newFixtureWith(t, func(cfg *adminapi.Config) { cfg.ClientAddresses = c.setting })
			r := f.do(call{
				method: "GET", path: "/buckets", bearer: spoofedKey + ":" + strings.Repeat("x", 40),
				headers: map[string]string{"X-Forwarded-For": "1.2.3.4, 203.0.113.9", "CF-Connecting-IP": "198.51.100.20"},
			})
			if r.status != http.StatusUnauthorized {
				t.Fatalf("status %d", r.status)
			}
			found := false
			for _, record := range f.trail() {
				if record.AccessKeyID != spoofedKey {
					continue
				}
				found = true
				if record.SourceIP != c.want {
					t.Errorf("the refusal is recorded from %q, want %q", record.SourceIP, c.want)
				}
			}
			if !found {
				t.Fatal("the refused credential is not in the audit trail")
			}
		})
	}
}
