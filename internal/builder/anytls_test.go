package builder

import (
	"testing"

	"easy_proxies/internal/config"
	"github.com/sagernet/sing-box/option"
)

func TestAnyTLSImplicitTLS(t *testing.T) {
	nodes, err := config.ParseSubscriptionContent(`proxies:
  - name: test
    type: anytls
    server: entry.example.com
    port: 443
    password: example
    sni: tls.example.com
    client-fingerprint: chrome
`)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("parse Clash subscription: %v (%d nodes)", err, len(nodes))
	}

	const base = "anytls://example@entry.example.com:443"
	for _, tt := range []struct {
		name, uri, wantSNI string
	}{
		{"Clash", nodes[0].URI, "tls.example.com"},
		{"URI", base + "?sni=tls.example.com&fp=chrome", "tls.example.com"},
		{"explicit TLS", base + "?security=tls&sni=tls.example.com&fp=chrome", "tls.example.com"},
		{"default SNI", base, "entry.example.com"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := buildNodeOutbound("test", tt.uri, false)
			if err != nil {
				t.Fatal(err)
			}
			opts := out.Options.(*option.AnyTLSOutboundOptions)
			tls := opts.TLS
			if tls == nil || !tls.Enabled || tls.Insecure || tls.ServerName != tt.wantSNI {
				t.Fatalf("want verified TLS with SNI %q, got %+v", tt.wantSNI, tls)
			}
			if tt.uri != base && (tls.UTLS == nil || !tls.UTLS.Enabled || tls.UTLS.Fingerprint != "chrome") {
				t.Errorf("expected chrome fingerprint, got %+v", tls.UTLS)
			}
		})
	}
}
