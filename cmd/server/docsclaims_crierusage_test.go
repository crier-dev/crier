// docsclaims_crierusage_test.go — DF-CRIER-527: the operator skill
// skills/crier-usage/SKILL.md makes load-bearing wire claims, but no docs claim
// anchored it, so `make docs-check` could not catch its prose drifting back to
// the stale 204-noop ack or the never-sends-REGISTER_ACK wording that
// DF-CRIER-525/526 corrected.
//
// Why a sibling test rather than docs/claims.yaml: the claims gate scans EVERY
// doc it references for path-looking tokens and requires each to be a live GET
// route or an ignore_paths entry. SKILL.md is an 823-line operator recipe full
// of POST-only templates, client file paths and shell snippets; wiring it into
// the scanner would need a large ignore_paths surface for no extra coverage.
// These anchors pin the two prose contracts that the gate exists to protect
// (the row's acceptance criteria (1) and (2)).
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestDocsClaimsCrierUsageAnchors pins the two prose contracts the operator
// skill must keep: the ack contract refuses a message_ids-less body with 400
// (never a 204 no-op) and a full ack answers 204 draining the queue, and the
// mesh answers a REGISTER with exactly one REGISTER_ACK while KEEPALIVE draws
// no reply frame.
//
// Each quote is the load-bearing half of its sentence: a revert to the stale
// wording removes it and this test FAILS. Red-proven both directions in
// DF-CRIER-524/527's tick: reverting either phrase fails, restoring passes.
func TestDocsClaimsCrierUsageAnchors(t *testing.T) {
	repoRoot := resolveRepoRoot(t)
	raw, err := os.ReadFile(filepath.Join(repoRoot, "skills", "crier-usage", "SKILL.md"))
	if err != nil {
		t.Fatalf("read skills/crier-usage/SKILL.md: %v", err)
	}
	doc := string(raw)

	anchors := []struct {
		id    string
		quote string
		why   string
	}{
		{
			id:    "CRIER-USAGE-ACK-400-NOT-204-NOOP",
			quote: "ack without message IDs is a",
			why:   "a lease-only ack body must stay documented as HTTP 400 with a message_ids requirement, not the stale 204 no-op",
		},
		{
			id:    "CRIER-USAGE-ACK-204-DRAINS",
			quote: "answers **204** and drains the queue",
			why:   "a complete ack (lease_id + message_ids) is the request that answers 204 and drains, and the doc must say so",
		},
		{
			id:    "CRIER-USAGE-MESH-REGISTER-ACK",
			quote: "The server answers each `REGISTER` with exactly one `REGISTER_ACK`",
			why:   "the mesh answers every REGISTER with one REGISTER_ACK; a revert to 'never sends REGISTER_ACK' must fail here",
		},
		{
			id:    "CRIER-USAGE-MESH-KEEPALIVE-NO-REPLY",
			quote: "`KEEPALIVE` is liveness evidence only — it draws no reply frame",
			why:   "KEEPALIVE must stay documented as drawing no reply frame",
		},
	}

	for _, a := range anchors {
		if !strings.Contains(doc, a.quote) {
			t.Errorf("claim %s: anchor missing in skills/crier-usage/SKILL.md: quote=%q observed=absent (%s)",
				a.id, a.quote, a.why)
		}
	}
}
