package proxies

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

// TestFingerprintFormula pins the exact rule:
// SHA256(protocol + "|" + server + "|" + port + "|" + credential).
func TestFingerprintFormula(t *testing.T) {
	sum := sha256.Sum256([]byte("vmess|example.com|443|11111111-2222-3333-4444-555555555555"))
	want := hex.EncodeToString(sum[:])

	got, ok := Fingerprint(map[string]any{
		"type":   "vmess",
		"server": "example.com",
		"port":   float64(443),
		"uuid":   "11111111-2222-3333-4444-555555555555",
	})
	if !ok {
		t.Fatal("expected a usable fingerprint")
	}
	if got != want {
		t.Fatalf("Fingerprint = %s, want %s", got, want)
	}
	if len(got) != 64 {
		t.Fatalf("fingerprint must be lower-case hex sha256, got %q", got)
	}
}

// TestFingerprintVersionIsRecorded guards the version constant that makes the
// health database rebuild its pool when the field set changes.
func TestFingerprintVersionIsRecorded(t *testing.T) {
	// v1 was the three-field rule; v2 added the credential. Bumping this without
	// updating the stored scheme would leave stale fingerprints in the pool.
	if FingerprintVersion != 2 {
		t.Fatalf("FingerprintVersion = %d, want 2", FingerprintVersion)
	}
}

// TestCredentialPrefersUUIDThenPassword covers the fallback that makes rotation
// detection work for protocols without a UUID.
func TestCredentialPrefersUUIDThenPassword(t *testing.T) {
	cases := []struct {
		name  string
		proxy map[string]any
		want  string
	}{
		{"uuid wins when both are present", map[string]any{"uuid": "u-1", "password": "p-1"}, "u-1"},
		{"password is used without a uuid", map[string]any{"password": "p-1"}, "p-1"},
		{"empty when neither exists", map[string]any{"type": "socks5"}, ""},
		{"non-string values are ignored", map[string]any{"uuid": 42, "password": "p-1"}, "p-1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Credential(tc.proxy); got != tc.want {
				t.Fatalf("Credential = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestFingerprintIsStableAcrossPortTypes checks that the same port expressed as
// int, float64 or string produces one identity, because subscriptions disagree
// on the Go type.
func TestFingerprintIsStableAcrossPortTypes(t *testing.T) {
	want, ok := Fingerprint(map[string]any{"type": "vmess", "server": "example.com", "port": 443, "uuid": "u"})
	if !ok {
		t.Fatal("baseline fingerprint failed")
	}
	for _, port := range []any{443, int16(443), int32(443), int64(443), uint(443), uint16(443), uint32(443), uint64(443), float32(443), float64(443), "443"} {
		got, ok := Fingerprint(map[string]any{"type": "vmess", "server": "example.com", "port": port, "uuid": "u"})
		if !ok {
			t.Fatalf("port %T(%v) should be identifiable", port, port)
		}
		if got != want {
			t.Fatalf("port %T(%v) produced a different fingerprint: %s != %s", port, port, got, want)
		}
	}
}

// TestFingerprintPartsFallsBackToProtocolKey accepts sources that spell the
// protocol field "protocol" instead of mihomo's "type".
func TestFingerprintPartsFallsBackToProtocolKey(t *testing.T) {
	viaType, _ := Fingerprint(map[string]any{"type": "trojan", "server": "a.example.com", "port": 443, "password": "p"})
	viaProtocol, _ := Fingerprint(map[string]any{"protocol": "trojan", "server": "a.example.com", "port": 443, "password": "p"})
	if viaType != viaProtocol {
		t.Fatalf("type/protocol spellings must agree: %s != %s", viaType, viaProtocol)
	}
}

// TestFingerprintRejectsIncompleteNodes checks that a node missing any required
// field has no identity. The credential is optional, so it is not listed here.
func TestFingerprintRejectsIncompleteNodes(t *testing.T) {
	cases := []map[string]any{
		{"server": "a.example.com", "port": 443},
		{"type": "ss", "port": 443},
		{"type": "ss", "server": "a.example.com"},
		{"type": "ss", "server": "a.example.com", "port": ""},
		{"type": "ss", "server": "", "port": 443},
		{"type": "", "server": "a.example.com", "port": 443},
		{"type": "ss", "server": "a.example.com", "port": nil},
	}
	for i, node := range cases {
		if _, ok := Fingerprint(node); ok {
			t.Fatalf("case %d (%v) should not be identifiable", i, node)
		}
	}
}

// TestFingerprintTracksCredentialRotation is the behaviour that motivated adding
// the credential: a subscription that rotates a password or UUID while keeping
// host and port must produce a new identity, so the pool picks up the new config
// instead of retrying a dead one for ever.
func TestFingerprintTracksCredentialRotation(t *testing.T) {
	before, _ := Fingerprint(map[string]any{"type": "ss", "server": "a.example.com", "port": 443, "password": "old"})
	after, _ := Fingerprint(map[string]any{"type": "ss", "server": "a.example.com", "port": 443, "password": "new"})
	if before == after {
		t.Fatal("a rotated password must change the fingerprint")
	}

	vmessBefore, _ := Fingerprint(map[string]any{"type": "vmess", "server": "a.example.com", "port": 443, "uuid": "uuid-old"})
	vmessAfter, _ := Fingerprint(map[string]any{"type": "vmess", "server": "a.example.com", "port": 443, "uuid": "uuid-new"})
	if vmessBefore == vmessAfter {
		t.Fatal("a rotated UUID must change the fingerprint")
	}
}

// TestFingerprintIgnoresNonIdentityFields documents what still does not
// participate, so a rename or a transport tweak cannot split a node.
func TestFingerprintIgnoresNonIdentityFields(t *testing.T) {
	base := map[string]any{"type": "ss", "server": "a.example.com", "port": 443, "password": "p"}
	reference, _ := Fingerprint(base)

	for name, mutation := range map[string]func(map[string]any){
		"name":    func(m map[string]any) { m["name"] = "renamed" },
		"cipher":  func(m map[string]any) { m["cipher"] = "chacha20-ietf-poly1305" },
		"sni":     func(m map[string]any) { m["sni"] = "x.example.com" },
		"network": func(m map[string]any) { m["network"] = "ws" },
		"sub_url": func(m map[string]any) { m["sub_url"] = "https://example.com/sub.txt" },
	} {
		t.Run(name, func(t *testing.T) {
			mutated := map[string]any{}
			for k, v := range base {
				mutated[k] = v
			}
			mutation(mutated)
			got, _ := Fingerprint(mutated)
			if got != reference {
				t.Fatalf("changing %s must not change the fingerprint", name)
			}
		})
	}
}

// TestDeduplicateProxiesUsesCredentialAwareKey checks the replacement rule end to
// end: same host/port but different credentials are now two nodes, and a later
// configuration for an existing fingerprint replaces the earlier one.
func TestDeduplicateProxiesUsesCredentialAwareKey(t *testing.T) {
	nodes := []map[string]any{
		{"name": "first", "type": "ss", "server": "a.example.com", "port": 443, "password": "p1"},
		{"name": "rotated", "type": "ss", "server": "a.example.com", "port": 443, "password": "p2"},
		{"name": "duplicate-of-first", "type": "ss", "server": "a.example.com", "port": 443, "password": "p1"},
		{"name": "other-server", "type": "ss", "server": "b.example.com", "port": 443, "password": "p1"},
		{"name": "other-protocol", "type": "vmess", "server": "a.example.com", "port": 443, "uuid": "p1"},
		{"name": "other-port", "type": "ss", "server": "a.example.com", "port": 8443, "password": "p1"},
	}

	got := DeduplicateProxies(nodes)
	if len(got) != 5 {
		t.Fatalf("expected 5 survivors, got %d: %v", len(got), got)
	}
	if got[0]["name"] != "duplicate-of-first" {
		t.Fatalf("last occurrence must win while keeping the first position, got %v", got[0]["name"])
	}
	if got[1]["name"] != "rotated" {
		t.Fatalf("a rotated credential must survive de-duplication, got %v", got[1]["name"])
	}
}

// TestDeduplicateProxiesKeepsOrderAndDropsUnidentifiable checks that the result
// preserves input order and that unusable nodes are dropped rather than hashed.
func TestDeduplicateProxiesKeepsOrderAndDropsUnidentifiable(t *testing.T) {
	nodes := []map[string]any{
		{"name": "one", "type": "ss", "server": "a.example.com", "port": 443, "password": "p"},
		{"name": "broken"},
		{"name": "two", "type": "ss", "server": "b.example.com", "port": 80, "password": "p"},
	}

	got := DeduplicateProxies(nodes)
	if len(got) != 2 {
		t.Fatalf("expected 2 survivors, got %d", len(got))
	}
	if got[0]["name"] != "one" || got[1]["name"] != "two" {
		t.Fatalf("order not preserved: %v", got)
	}
}

// TestPortString covers the rendering helper directly.
func TestPortString(t *testing.T) {
	for value, want := range map[any]string{
		443:          "443",
		int64(8443):  "8443",
		float64(443): "443",
		float32(80):  "80",
		"8080":       "8080",
	} {
		got, ok := PortString(value)
		if !ok || got != want {
			t.Fatalf("PortString(%T(%v)) = %q,%v want %q,true", value, value, got, ok, want)
		}
	}
	for _, value := range []any{nil, "", true, []int{443}} {
		if _, ok := PortString(value); ok {
			t.Fatalf("PortString(%T(%v)) should fail", value, value)
		}
	}
}
