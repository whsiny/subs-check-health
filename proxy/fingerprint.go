package proxies

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strconv"
)

// FingerprintVersion identifies the field set that Fingerprint hashes.
//
// v1 was the plan's three-field rule, SHA256(protocol|server|port).
// v2 adds the node's credential, because a subscription that rotates a password
// or UUID while keeping host and port produced a stale pool entry that could
// never connect again: the old config was reused for ever and the node eventually
// failed its health checks and was deleted.
//
// The health database stores this number and rebuilds the pool when it changes,
// so every stored fingerprint always belongs to exactly one definition.
const FingerprintVersion = 2

// Fingerprint is the unified node identity used by both de-duplication and the
// health node pool:
//
//	SHA256(protocol + "|" + server + "|" + port + "|" + credential)
//
// Name, network parameters, SNI and every other field are still excluded, so the
// identity stays stable across renames and transport tweaks. The rule applies
// whether or not the health module is enabled: de-duplication and the pool must
// agree, otherwise a merged node would carry a fingerprint computed from only one
// of its configs.
//
// No normalisation (case folding, whitespace trimming, IPv6 canonicalisation) is
// applied: that open question is tracked separately.
func Fingerprint(proxy map[string]any) (string, bool) {
	protocol, server, port, credential, ok := FingerprintParts(proxy)
	if !ok {
		return "", false
	}
	return FingerprintOf(protocol, server, port, credential), true
}

// FingerprintOf hashes the four already-extracted fields.
func FingerprintOf(protocol, server, port, credential string) string {
	sum := sha256.Sum256([]byte(protocol + "|" + server + "|" + port + "|" + credential))
	return hex.EncodeToString(sum[:])
}

// FingerprintParts extracts the fields that make up a fingerprint.
//
// protocol comes from "type" (the key mihomo and both subscription parsers use)
// and falls back to "protocol" for sources that spell it that way. port is
// rendered to its canonical base-10 form so an int from YAML and a float64 from
// the v2ray converter produce the same digest. credential is the UUID when the
// protocol has one and otherwise the password, which is the same fallback the
// project's original de-duplication used; without it, credential rotation on
// Shadowsocks/Trojan/Hysteria2 nodes would still go unnoticed.
//
// ok is false when the mapping cannot be identified; such a node is unusable by
// mihomo's parser anyway ("missing type") and is dropped by de-duplication.
func FingerprintParts(proxy map[string]any) (protocol, server, port, credential string, ok bool) {
	protocol = stringField(proxy, "type")
	if protocol == "" {
		protocol = stringField(proxy, "protocol")
	}
	server = stringField(proxy, "server")
	port, portOK := PortString(proxy["port"])
	if protocol == "" || server == "" || !portOK {
		return "", "", "", "", false
	}
	return protocol, server, port, Credential(proxy), true
}

// Credential returns the secret that identifies a node's login: the UUID when the
// protocol uses one, otherwise the password. An empty string is legitimate (some
// protocols authenticate by other means) and simply contributes nothing to the
// digest.
func Credential(proxy map[string]any) string {
	if uuid := stringField(proxy, "uuid"); uuid != "" {
		return uuid
	}
	return stringField(proxy, "password")
}

func stringField(proxy map[string]any, key string) string {
	if value, ok := proxy[key].(string); ok {
		return value
	}
	return ""
}

// PortString renders a port value to its canonical decimal text.
//
// Subscription sources disagree on the Go type of a port (yaml gives int, the
// v2ray converter gives float64, some sources give a string); all of them must
// map onto one fingerprint, so the value is normalised to base-10 digits here.
// This is a rendering of a single field, not a change to the field set above.
func PortString(value any) (string, bool) {
	switch v := value.(type) {
	case nil:
		return "", false
	case string:
		if v == "" {
			return "", false
		}
		return v, true
	case int:
		return strconv.Itoa(v), true
	case int8:
		return strconv.FormatInt(int64(v), 10), true
	case int16:
		return strconv.FormatInt(int64(v), 10), true
	case int32:
		return strconv.FormatInt(int64(v), 10), true
	case int64:
		return strconv.FormatInt(v, 10), true
	case uint:
		return strconv.FormatUint(uint64(v), 10), true
	case uint8:
		return strconv.FormatUint(uint64(v), 10), true
	case uint16:
		return strconv.FormatUint(uint64(v), 10), true
	case uint32:
		return strconv.FormatUint(uint64(v), 10), true
	case uint64:
		return strconv.FormatUint(v, 10), true
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 64), true
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64), true
	case json.Number:
		if v.String() == "" {
			return "", false
		}
		return v.String(), true
	default:
		return "", false
	}
}
