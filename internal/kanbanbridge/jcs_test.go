package kanbanbridge

// jcs_test.go — RFC 8785 verification: the intent digest is computed by
// recomputing JCS bytes (never trusting a submitted digest), so the
// serializer must hold against the RFC's string-escaping and key-ordering
// rules plus the intent-shape determinism of crier-kanban-http/2 (§6).

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// RFC 8785 §3.2.2.2 string escaping: only ", \ and C0 controls are escaped,
// with short escapes where defined and lowercase \u00xx otherwise; every
// other code point stays literal UTF-8.
func TestJCSStringEscapingRFC8785Vectors(t *testing.T) {
	cases := []struct{ in, want string }{
		{"\u20ac Euro Sign", "\"\u20ac Euro Sign\""},
		{"\b\f\n\r\t", "\"\\b\\f\\n\\r\\t\""},
		{"\x00\x01\x1f", "\"\\u0000\\u0001\\u001f\""},
		{"\"\\", "\"\\\"\\\\\""},
		{"plain ASCII", "\"plain ASCII\""},
		{"emoji 🚀 stays literal", "\"emoji 🚀 stays literal\""},
	}
	for _, tc := range cases {
		var b strings.Builder
		jcsString(&b, tc.in)
		if got := b.String(); got != tc.want {
			t.Fatalf("jcsString(%q) = %s, want %s", tc.in, got, tc.want)
		}
	}
}

// RFC 8785 §3.2.3 key ordering: object members sorted by UTF-16 code-unit
// sequences.
func TestJCSKeyOrdering(t *testing.T) {
	got, err := jcsCanonical(map[string]any{
		"title":               "t",
		"assignee":            "a",
		"goal_max_turns":      5,
		"not_before":          nil,
		"completion_contract": "local-only",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"assignee":"a","completion_contract":"local-only","goal_max_turns":5,"not_before":null,"title":"t"}`
	if got != want {
		t.Fatalf("jcsCanonical = %s, want %s", got, want)
	}
}

func TestIntentSHADeterministicAndBinding(t *testing.T) {
	a := InvokeArgs{
		Board: "ops-board", Tenant: "blue-team", DestKey: destKeyPrefix + "abc",
		SourcePrincipal: "planner", SourceRealm: "research",
		CorrelationID: "conversation-00000001", Title: "T", Body: "B",
		Assignee: "reviewer", GoalMode: false, GoalMaxTurns: 5,
	}
	sha1, err := ComputeIntentSHA256(a)
	if err != nil {
		t.Fatal(err)
	}
	if len(sha1) != 64 {
		t.Fatalf("digest length = %d, want 64 hex chars", len(sha1))
	}
	sha2, err := ComputeIntentSHA256(a)
	if err != nil || sha1 != sha2 {
		t.Fatalf("digest not deterministic: %s vs %s (%v)", sha1, sha2, err)
	}
	// Any validated-field change must move the digest: replays bind the full
	// intent, including correlation.
	b := a
	b.CorrelationID = "conversation-00000002"
	sha3, _ := ComputeIntentSHA256(b)
	if sha3 == sha1 {
		t.Fatal("correlation change did not move the intent digest")
	}
	c := a
	c.GoalMaxTurns = 3
	sha4, _ := ComputeIntentSHA256(c)
	if sha4 == sha1 {
		t.Fatal("budget change did not move the intent digest")
	}
	// The digest is the SHA-256 of the canonical bytes (recomputed, not
	// trusted — recompute here independently).
	canonical, err := jcsCanonical(destIntentObject(a))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(canonical))
	if hex.EncodeToString(sum[:]) != sha1 {
		t.Fatalf("digest %s != independent JCS recompute %s", sha1, hex.EncodeToString(sum[:]))
	}
}

func TestIntentSHARefusesInvalidShapes(t *testing.T) {
	if _, err := IntentSHA256(jcsIntent{GoalMaxTurns: 0, CompletionContract: "local-only"}); err == nil {
		t.Fatal("zero budget accepted")
	}
	if _, err := IntentSHA256(jcsIntent{GoalMaxTurns: 5, CompletionContract: "other"}); err == nil {
		t.Fatal("non local-only completion contract accepted")
	}
}
