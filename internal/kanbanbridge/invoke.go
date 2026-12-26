package kanbanbridge

import (
	"encoding/json"
	"fmt"
	"strings"
)

// invoke.go — secret-free attempt description and small shared helpers.

// AttemptFingerprint is the secret-free invocation description stored with a
// reservation. It records shape and pinned destination facts, never content:
// no title, body, credential or caller key material.
func AttemptFingerprint(a InvokeArgs) string {
	return fmt.Sprintf("proto=%s board=%s tenant-set=%t destkey=%dB intent_sha256=%s goal=%t turns=%d timeout=%s",
		DestProtocol, a.Board, a.Tenant != "", len(a.DestKey), a.IntentSHA256[:12], a.GoalMode, a.GoalMaxTurns, a.Timeout)
}

func jsonUnmarshal(raw []byte, v any) error { return json.Unmarshal(raw, v) }

// boundedDetail trims collaborator text to a bounded, log-safe detail string.
func boundedDetail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n]
}
