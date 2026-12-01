package client

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/a2a"
)

// setRawCard points the peer at exact card bytes a test controls (the same
// fixture shape TestAPIKeySchemeFromCard uses for a raw foreign card).
func setRawCard(t *testing.T, p *peer, card map[string]any) {
	t.Helper()
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal card: %v", err)
	}
	p.mu.Lock()
	p.card = raw
	p.mu.Unlock()
}

// rawFragment decodes a raw requirements fragment so the fixture bytes are
// exactly what a peer would serve, not a drifted map literal.
func rawFragment(t *testing.T, fragment string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(fragment), &v); err != nil {
		t.Fatalf("fixture fragment is not JSON: %v", err)
	}
	return v
}

// emptyReqCard builds a minimal foreign card whose securityRequirements are the
// `reqs` fragment, served on this peer's own origin.
func emptyReqCard(t *testing.T, p *peer, reqs string) map[string]any {
	return map[string]any{
		"name":        "foreign-vacuous",
		"description": "a peer that accepts unauthenticated calls",
		"version":     "1",
		"supportedInterfaces": []any{map[string]any{
			"url": p.origin() + a2a.JSONRPCBindingPath, "protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
		"capabilities":         map[string]any{"streaming": false, "pushNotifications": false},
		"defaultInputModes":    []any{"application/json"},
		"defaultOutputModes":   []any{"application/json"},
		"skills":               []any{},
		"securityRequirements": rawFragment(t, `[`+reqs+`]`),
	}
}

// TestEmptyRequirementIsVacuouslySatisfiable is the DF-CRIER-522 regression: an
// independent peer served `securityRequirements: [{"schemes": {}}]`, and the
// CLI refused with a blank scheme name and exit 7. An empty requirement names
// no scheme, so under A2A's OR-of-ANDs it is satisfiable without ANY
// credential: discovery and the send proceed unauthenticated, and the peer sees
// no credential headers at all.
func TestEmptyRequirementIsVacuouslySatisfiable(t *testing.T) {
	cases := map[string]string{
		"schemes-empty-object":        `{"schemes": {}}`,
		"no-schemes-member":           `{}`,
		"unsatisfiable-then-empty":    `{"schemes": {"peerKey": {"list": []}}}, {"schemes": {}}`,
		"empty-then-nonempty-nonheld": `{"schemes": {}}, {"schemes": {"peerKey": {"list": []}}}`,
	}
	for name, reqs := range cases {
		t.Run(name, func(t *testing.T) {
			p := newPeer(t)
			// peerKey is NOT declared in securitySchemes: any alternative
			// naming it is unsatisfiable by construction, so only the empty
			// alternative can be the first satisfiable one.
			card := emptyReqCard(t, p, reqs)
			setRawCard(t, p, card)

			c := newClient(t, p, nil)
			card2, err := c.Discover(context.Background())
			if err != nil {
				t.Fatalf("Discover with requirements %s: %v", reqs, err)
			}
			if _, err := c.Send(context.Background(), card2, SendRequest{Text: "x"}); err != nil {
				t.Fatalf("Send with requirements %s: %v", reqs, err)
			}
			if hits := len(p.rpcRequests()); hits != 1 {
				t.Errorf("peer saw %d POSTs, want 1", hits)
			}
			for i, s := range p.seenCopy() {
				if s.auth != "" {
					t.Errorf("request #%d (%s %s) carried Authorization %q, want none — "+
						"an empty requirement demands no credential", i, s.method, s.path, s.auth)
				}
			}
		})
	}
}

// TestEmptyRequirementWinsOverHeldBearer pins the choice made by the empty
// requirement even when the client happens to HOLD a bearer credential: the
// card named no scheme, so presenting one is not what the card asked for. (A
// card with no requirements at all still presents held bearer credentials —
// that is matchedCredentials' documented no-requirements branch.)
func TestEmptyRequirementWinsOverHeldBearer(t *testing.T) {
	p := newPeer(t)
	setRawCard(t, p, emptyReqCard(t, p, `{"schemes": {}}`))

	c := newClient(t, p, nil)
	card2, err := c.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, err := c.Send(context.Background(), card2, SendRequest{Text: "x"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for i, s := range p.seenCopy() {
		if s.auth != "" {
			t.Errorf("request #%d (%s %s) carried Authorization %q, want none", i, s.method, s.path, s.auth)
		}
	}
}

// TestSatisfiableNonEmptyAlternativeStillWins orders the alternatives the other
// way around: `[{bearerAuth (satisfiable)}, {empty}]` uses the FIRST
// satisfiable alternative, which still applies the held credential.
func TestSatisfiableNonEmptyAlternativeStillWins(t *testing.T) {
	p := newPeer(t)
	card := emptyReqCard(t, p, `{"schemes": {"bearerAuth": {"list": []}}}, {"schemes": {}}`)
	card["securitySchemes"] = map[string]any{
		"bearerAuth": map[string]any{"httpAuthSecurityScheme": map[string]any{"scheme": "Bearer"}},
	}
	setRawCard(t, p, card)

	path := writeCredentialFile(t, "tok-1\n", 0o600)
	cred, err := CredentialFromFile("bearerAuth", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	c := newClient(t, p, func(o *Options) { o.Credentials = []Credential{cred} })
	card2, err := c.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if _, err := c.Send(context.Background(), card2, SendRequest{Text: "x"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	for i, s := range p.seenCopy() {
		if s.auth != "Bearer tok-1" {
			t.Errorf("request #%d (%s %s) carried Authorization %q, want the first alternative's bearer", i, s.method, s.path, s.auth)
		}
	}
}

// TestGenuinelyUnsatisfiableStillRefusesBeforeSending proves the empty-
// requirement fix did not open the posture gate: a non-empty requirement whose
// scheme this client holds no credential for is still CREDENTIAL_REQUIRED, the
// error names the peer's own scheme, and the peer sees NO POST at all.
func TestGenuinelyUnsatisfiableStillRefusesBeforeSending(t *testing.T) {
	cases := []struct {
		name     string
		schemes  bool // declare peerKey in securitySchemes
		holdCred bool // give the client a credential for it anyway
	}{
		{name: "undeclared-scheme"},
		{name: "declared-but-not-held", schemes: true},
		{name: "declared-and-held-wrong-scheme-elsewhere", schemes: true, holdCred: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPeer(t)
			card := emptyReqCard(t, p, `{"schemes": {"peerKey": {"list": []}}}`)
			if tc.schemes {
				card["securitySchemes"] = map[string]any{
					"peerKey": map[string]any{"apiKeySecurityScheme": map[string]any{
						"location": "header", "name": "X-Peer-Key",
					}},
				}
			}
			setRawCard(t, p, card)

			var opts []Credential
			if tc.holdCred {
				// A credential for a DIFFERENT scheme name does not satisfy
				// the requirement: the match is on the peer's own name.
				path := writeCredentialFile(t, "key-1\n", 0o600)
				cred, err := CredentialFromFile("otherKey", path)
				if err != nil {
					t.Fatalf("CredentialFromFile: %v", err)
				}
				opts = []Credential{cred}
			}
			c := newClient(t, p, func(o *Options) { o.Credentials = opts })
			_, err := c.Discover(context.Background())
			if !isNamed(err, ErrCredentialRequired, NameCredentialRequired) {
				t.Fatalf("Discover error = %v, want %s", err, NameCredentialRequired)
			}
			if !strings.Contains(err.Error(), "peerKey") {
				t.Errorf("the refusal does not name the required scheme: %v", err)
			}
			if strings.Contains(err.Error(), "  ") {
				t.Errorf("the refusal has a blank scheme name (doubled space): %q", err.Error())
			}
			if hits := len(p.rpcRequests()); hits != 0 {
				t.Errorf("peer saw %d JSON-RPC requests, want 0 — the refusal must precede any send", hits)
			}
		})
	}
}

// TestCredentialRequiredNeverEmitsAnEmptyName covers the honest-error half: the
// constructor's message for a card whose requirements carry no scheme names at
// all (only reachable defensively, since the satisfier now treats one as
// vacuously satisfiable) must never read "requires  and …" with a blank name
// and a doubled space, and a mixed card must name only real schemes.
func TestCredentialRequiredNeverEmitsAnEmptyName(t *testing.T) {
	cases := []struct {
		name    string
		card    a2a.AgentCard
		wantSub string // a scheme name the message MUST carry
	}{
		{
			name: "only-empty-requirements",
			card: a2a.AgentCard{SecurityRequirements: []a2a.SecurityRequirement{{}}},
		},
		{
			name: "empty-then-named",
			card: a2a.AgentCard{SecurityRequirements: []a2a.SecurityRequirement{
				{},
				{Schemes: map[string]a2a.StringList{"bearerAuth": {}}},
			}},
			wantSub: "bearerAuth",
		},
		{
			name: "only-named-schemes",
			card: a2a.AgentCard{SecurityRequirements: []a2a.SecurityRequirement{
				{Schemes: map[string]a2a.StringList{"peerKey": {}}},
			}},
			wantSub: "peerKey",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := credentialRequired(&tc.card)
			if e.Name != NameCredentialRequired {
				t.Fatalf("error name = %s, want %s", e.Name, NameCredentialRequired)
			}
			msg := e.Detail
			if strings.Contains(msg, "  ") {
				t.Errorf("message has a doubled space / blank scheme name: %q", msg)
			}
			if tc.wantSub != "" && !strings.Contains(msg, tc.wantSub) {
				t.Errorf("message does not name the real scheme %q: %q", tc.wantSub, msg)
			}
			if tc.wantSub == "" && strings.Contains(msg, "requires") {
				t.Errorf("message says \"requires\" without naming a scheme: %q", msg)
			}
		})
	}
}
