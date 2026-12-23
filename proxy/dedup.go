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
// The last occurrence wins: check.Check appends the current subscription after
// keep-days history, so a fresh configuration replaces an older one with the same
// fingerprint. The slot stays at the first occurrence's position, which keeps
// the output order stable. Nodes whose identifying fields cannot be extracted
// are dropped with a debug log: mihomo cannot build an adapter for them either.
func DeduplicateProxies(proxies []map[string]any) []map[string]any {
	index := make(map[string]int, len(proxies))
	result := make([]map[string]any, 0, len(proxies))
	dropped := 0

	for _, proxy := range proxies {
		key, ok := Fingerprint(proxy)
		if !ok {
			dropped++
			continue
		}
		if i, seen := index[key]; seen {
			result[i] = proxy
			continue
		}
		index[key] = len(result)
		result = append(result, proxy)
	}

	if dropped > 0 {
		slog.Debug(fmt.Sprintf("统一指纹去重跳过无法识别的节点: %d", dropped))
	}
	return result
}
