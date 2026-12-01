package client

import (
	"context"
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/a2a"
)

// DF-CRIER-521. A card route is authenticated like every other route (§5.3.1),
// but the card is what declares the scheme NAMES — so a peer that calls its
// bearer `peerBearer` cannot be read at all by a client that only presents a
// credential named `bearerAuth` before the card. These tests pin the explicit
// discovery presentation (Options.DiscoveryBearer / Options.DiscoveryHeader)
// against an independent stub peer, and pin the unchanged legacy default plus
// the genuine-401 path.

// foreignBearerCard is a non-crier card that declares the given scheme name as
// an HTTP bearer and requires it — the shape that used to make discovery
// unreachable.
func foreignBearerCard(t *testing.T, p *peer, scheme string) map[string]any {
	t.Helper()
	return map[string]any{
		"name":        "foreign-bearer",
		"description": "a peer that names its own bearer scheme",
		"version":     "1",
		"supportedInterfaces": []any{map[string]any{
			"url": p.origin() + a2a.JSONRPCBindingPath, "protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
		"capabilities":       map[string]any{"streaming": false, "pushNotifications": false},
		"defaultInputModes":  []any{"application/json"},
		"defaultOutputModes": []any{"application/json"},
		"skills":             []any{},
		"securitySchemes": map[string]any{
			scheme: map[string]any{"httpAuthSecurityScheme": map[string]any{"scheme": "Bearer"}},
		},
		"securityRequirements": []any{map[string]any{
			"schemes": map[string]any{scheme: map[string]any{"list": []any{}}},
		}},
	}
}

// foreignAPIKeyCard is the apiKey-style counterpart: the card route's header
// name is knowable only from the card the route refuses to serve.
func foreignAPIKeyCard(t *testing.T, p *peer, scheme, header string) map[string]any {
	t.Helper()
	return map[string]any{
		"name":        "foreign-apikey",
		"description": "a peer with an apiKey card route",
		"version":     "1",
		"supportedInterfaces": []any{map[string]any{
			"url": p.origin() + a2a.JSONRPCBindingPath, "protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
		"capabilities":       map[string]any{"streaming": false, "pushNotifications": false},
		"defaultInputModes":  []any{"application/json"},
		"defaultOutputModes": []any{"application/json"},
		"skills":             []any{},
		"securitySchemes": map[string]any{
			scheme: map[string]any{"apiKeySecurityScheme": map[string]any{
				"location": "header", "name": header,
			}},
		},
		"securityRequirements": []any{map[string]any{
			"schemes": map[string]any{scheme: map[string]any{"list": []any{}}},
		}},
	}
}

// discoveryRequests returns the requests the stub peer saw on the card route.
func discoveryRequests(p *peer) []seenRequest {
	var out []seenRequest
	for _, s := range p.seenCopy() {
		if s.path == a2a.AgentCardPath {
			out = append(out, s)
		}
	}
	return out
}

// TestDiscoveryBearerAcceptsPeerSchemeName is the DF-CRIER-521 regression: a
// peer whose card route 401s without `Authorization` and declares scheme
// `peerBearer` is reached with ONE request when the operator names the
// discovery presentation, and the card's digest and ETag come back.
func TestDiscoveryBearerAcceptsPeerSchemeName(t *testing.T) {
	p := newPeer(t)
	p.cardAuth = true
	p.requireAuth = "peer-tok"
	setRawCard(t, p, foreignBearerCard(t, p, "peerBearer"))

	path := writeCredentialFile(t, "peer-tok\n", 0o600)
	cred, err := CredentialFromFile("peerBearer", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	c := newClient(t, p, func(o *Options) {
		o.Credentials = []Credential{cred}
		o.DiscoveryBearer = true
	})

	card, err := c.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if got, want := card.Digest, DigestOf(p.card); got != want {
		t.Errorf("digest = %q, want %q (sha256 over the served bytes)", got, want)
	}
	if card.CardETag == "" {
		t.Error("card etag is empty, want the peer's validator")
	}

	// Exactly one discovery request, and no retry: the peer's counter is the
	// only proof that matters.
	seen := discoveryRequests(p)
	if len(seen) != 1 {
		t.Fatalf("peer saw %d discovery requests, want exactly 1 (no retry)", len(seen))
	}
	if got := seen[0].auth; got != "Bearer peer-tok" {
		t.Errorf("discovery carried Authorization %q, want the presented bearer", got)
	}
	if hits := len(p.rpcRequests()); hits != 0 {
		t.Errorf("peer saw %d JSON-RPC POSTs, want 0 for a card-only call", hits)
	}

	// The credential's own scheme name still applies after discovery, from the
	// card's own securitySchemes (§5.7.2).
	if _, err := c.Send(context.Background(), card, SendRequest{Text: "x"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	sent := p.rpcRequests()
	if len(sent) != 1 {
		t.Fatalf("peer saw %d JSON-RPC POSTs, want 1", len(sent))
	}
	if got := sent[0].auth; got != "Bearer peer-tok" {
		t.Errorf("send carried Authorization %q, want the peerBearer credential", got)
	}
}

// TestDiscoveryWithheldCredentialExplainsTheFlag pins the unchanged default AND
// the honest error: without an explicit discovery form a `peerBearer`
// credential is held but not presented, the 401 stays UNAUTHENTICATED, ONE
// request is made, and the detail names the flag that fixes it — never the
// credential.
func TestDiscoveryWithheldCredentialExplainsTheFlag(t *testing.T) {
	p := newPeer(t)
	p.cardAuth = true
	p.requireAuth = "peer-tok"
	setRawCard(t, p, foreignBearerCard(t, p, "peerBearer"))

	path := writeCredentialFile(t, "peer-tok", 0o600)
	cred, err := CredentialFromFile("peerBearer", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	c := newClient(t, p, func(o *Options) { o.Credentials = []Credential{cred} })

	_, err = c.Discover(context.Background())
	if !isNamed(err, ErrUnauthenticated, NameUnauthenticated) {
		t.Fatalf("Discover error = %v, want %s", err, NameUnauthenticated)
	}
	if !strings.Contains(err.Error(), "-discovery-auth") {
		t.Errorf("the refusal does not name the discovery presentation flag: %v", err)
	}
	if strings.Contains(err.Error(), "peer-tok") {
		t.Errorf("the refusal echoes the credential: %v", err)
	}
	if got := len(discoveryRequests(p)); got != 1 {
		t.Errorf("peer saw %d discovery requests, want exactly 1 (no retry)", got)
	}
}

// TestDiscoveryCredentialGenuine401StaysUnauthenticated is the other half of
// the contract: a credential WAS presented and the peer still refused it, so
// the failure is the plain UNAUTHENTICATED (no "you withheld it" hint), one
// request, and no credential in the error.
func TestDiscoveryCredentialGenuine401StaysUnauthenticated(t *testing.T) {
	p := newPeer(t)
	p.cardAuth = true
	p.requireAuth = "the-real-token"
	setRawCard(t, p, foreignBearerCard(t, p, "peerBearer"))

	path := writeCredentialFile(t, "a-wrong-token", 0o600)
	cred, err := CredentialFromFile("peerBearer", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	c := newClient(t, p, func(o *Options) {
		o.Credentials = []Credential{cred}
		o.DiscoveryBearer = true
	})

	_, err = c.Discover(context.Background())
	if !isNamed(err, ErrUnauthenticated, NameUnauthenticated) {
		t.Fatalf("Discover error = %v, want %s", err, NameUnauthenticated)
	}
	if strings.Contains(err.Error(), "-discovery-auth") {
		t.Errorf("the refusal blames a withheld credential that was in fact presented: %v", err)
	}
	if strings.Contains(err.Error(), "a-wrong-token") {
		t.Errorf("the refusal echoes the credential: %v", err)
	}
	if got := len(discoveryRequests(p)); got != 1 {
		t.Errorf("peer saw %d discovery requests, want exactly 1 (no retry)", got)
	}
}

// TestDiscoveryHeaderCarriesUserNamedHeader covers the apiKey-style card route:
// the header name is the operator's, because the card that would declare it
// cannot be read. The same header is then applied from the card for the send.
func TestDiscoveryHeaderCarriesUserNamedHeader(t *testing.T) {
	p := newPeer(t)
	p.cardHeader = "X-Peer-Key"
	p.cardHeaderVal = "key-1"
	setRawCard(t, p, foreignAPIKeyCard(t, p, "peerKey", "X-Peer-Key"))

	path := writeCredentialFile(t, "key-1\n", 0o600)
	cred, err := CredentialFromFile("peerKey", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	c := newClient(t, p, func(o *Options) {
		o.Credentials = []Credential{cred}
		o.DiscoveryHeader = "X-Peer-Key"
	})

	card, err := c.Discover(context.Background())
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	seen := discoveryRequests(p)
	if len(seen) != 1 {
		t.Fatalf("peer saw %d discovery requests, want exactly 1", len(seen))
	}
	if got := seen[0].headers.Get("X-Peer-Key"); got != "key-1" {
		t.Errorf("discovery carried X-Peer-Key %q, want key-1", got)
	}

	if _, err := c.Send(context.Background(), card, SendRequest{Text: "x"}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got := p.rpcRequests()[0].headers.Get("X-Peer-Key"); got != "key-1" {
		t.Errorf("send carried X-Peer-Key %q, want key-1 (the header the card names)", got)
	}
}

// TestDiscoveryCredentialConfigRefusals pins the fail-closed configuration: a
// presentation the client cannot honour is refused by New, before any request.
func TestDiscoveryCredentialConfigRefusals(t *testing.T) {
	path := writeCredentialFile(t, "tok", 0o600)
	cred, err := CredentialFromFile("peerBearer", path)
	if err != nil {
		t.Fatalf("CredentialFromFile: %v", err)
	}
	cases := map[string]Options{
		"bothForms": {Origin: "http://peer", Credentials: []Credential{cred},
			DiscoveryBearer: true, DiscoveryHeader: "X-Peer-Key"},
		"bearerNoCredential": {Origin: "http://peer", DiscoveryBearer: true},
		"headerNoCredential": {Origin: "http://peer", DiscoveryHeader: "X-Peer-Key"},
		"invalidHeader": {Origin: "http://peer", Credentials: []Credential{cred},
			DiscoveryHeader: "X Peer Key"},
		"emptyHeaderName": {Origin: "http://peer", Credentials: []Credential{cred},
			DiscoveryHeader: "   "},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := New(opts); !isNamed(err, ErrConfigInvalid, NameConfigInvalid) {
				t.Fatalf("New accepted an unusable discovery presentation: err = %v", err)
			}
		})
	}

	if _, err := New(Options{Origin: "http://peer", Credentials: []Credential{cred},
		DiscoveryHeader: "X-Peer-Key"}); err != nil {
		t.Fatalf("New refused a valid discovery header: %v", err)
	}
	if _, err := New(Options{Origin: "http://peer", Credentials: []Credential{cred},
		DiscoveryBearer: true}); err != nil {
		t.Fatalf("New refused a valid discovery bearer: %v", err)
	}
}
