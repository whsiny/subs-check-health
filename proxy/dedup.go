package proxies

import (
	"fmt"
	"log/slog"
)

// DeduplicateProxies collapses nodes that share a unified fingerprint.
//
// The identity rule is fixed: SHA256(protocol|server|port|credential), regardless
// of whether the health module is enabled. See Fingerprint for why the credential
// participates.
//
// The first occurrence wins, so the caller controls precedence by ordering the
// slice (check.Check puts keep-days history and the node pool first, then the
// current subscription). Nodes whose identifying fields cannot be extracted are
// dropped with a debug log: mihomo cannot build an adapter for them either.
func DeduplicateProxies(proxies []map[string]any) []map[string]any {
	seenKeys := make(map[string]bool, len(proxies))
	result := make([]map[string]any, 0, len(proxies))
	dropped := 0

	for _, proxy := range proxies {
		key, ok := Fingerprint(proxy)
		if !ok {
			dropped++
			continue
		}
		if seenKeys[key] {
			continue
		}
		seenKeys[key] = true
		result = append(result, proxy)
	}

	if dropped > 0 {
		slog.Debug(fmt.Sprintf("统一指纹去重跳过无法识别的节点: %d", dropped))
	}
	return result
}
