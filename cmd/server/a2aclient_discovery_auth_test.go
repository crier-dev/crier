package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/a2a"
)

// DF-CRIER-521 at the SHIPPED surface: `crier a2a-client` must read a protected
// card route from a peer that names its bearer scheme anything it likes. The
// proof shape is the frame's own: a stub peer whose card route 401s without
// `Authorization` and 200s with `Bearer <tok>`, declaring scheme `peerBearer`,
// driven through the CLI with `-scheme peerBearer` and an explicit
// `-discovery-auth`.

// setForeignCard points the CLI peer at a non-crier card. scheme is declared as
// an HTTP bearer (or, when apiKeyHeader is non-empty, as an apiKey header
// scheme named apiKeyHeader), and the card requires it.
func (p *a2aCLIPeer) setForeignCard(t *testing.T, scheme, apiKeyHeader string) {
	t.Helper()
	def := map[string]any{"httpAuthSecurityScheme": map[string]any{"scheme": "Bearer"}}
	if apiKeyHeader != "" {
		def = map[string]any{"apiKeySecurityScheme": map[string]any{
			"location": "header", "name": apiKeyHeader,
		}}
	}
	card := map[string]any{
		"name":        "foreign-" + scheme,
		"description": "a peer that names its own scheme",
		"version":     "1",
		"supportedInterfaces": []any{map[string]any{
			"url": p.srv.URL + a2a.JSONRPCBindingPath, "protocolBinding": "JSONRPC",
			"protocolVersion": "1.0",
		}},
		"capabilities":       map[string]any{"streaming": false, "pushNotifications": false},
		"defaultInputModes":  []any{"application/json"},
		"defaultOutputModes": []any{"application/json"},
		"skills":             []any{},
		"securitySchemes":    map[string]any{scheme: def},
		"securityRequirements": []any{map[string]any{
			"schemes": map[string]any{scheme: map[string]any{"list": []any{}}},
		}},
	}
	raw, err := json.Marshal(card)
	if err != nil {
		t.Fatalf("marshal foreign card: %v", err)
	}
	p.mu.Lock()
	p.card = raw
	p.mu.Unlock()
}

// TestA2AClientDiscoveryBearerAcceptsPeerSchemeName is the DF-CRIER-521
// acceptance criterion end to end: success through the CLI, exactly one
// discovery request, no retry, the card digest and ETag reported, and the
// credential never printed.
func TestA2AClientDiscoveryBearerAcceptsPeerSchemeName(t *testing.T) {
	p := newA2ACLIPeer(t)
	p.setForeignCard(t, "peerBearer", "")
	p.cardAuth = true
	p.requireAuth = "peer-tok"

	dir := t.TempDir()
	credPath := writeA2ACLIFile(t, dir, "peer.token", "peer-tok\n", 0o600)
	record := filepath.Join(dir, "record.json")

	code, stdout, stderr := runCLI("card", "-url", p.srv.URL,
		"-scheme", "peerBearer", "-credential-file", credPath,
		"-discovery-auth", "bearer", "-record", record)
	if code != 0 {
		t.Fatalf("card exit = %d, want 0 (stdout: %s, stderr: %s)", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "card digest: sha256:") {
		t.Errorf("stdout does not report the card digest:\n%s", stdout)
	}
	if !strings.Contains(stdout, "card etag:") {
		t.Errorf("stdout does not report the card ETag:\n%s", stdout)
	}

	// Exactly one discovery request — no retry, and no JSON-RPC POST for a
	// card-only call.
	if got := p.cardHits(); got != 1 {
		t.Errorf("peer saw %d discovery requests, want exactly 1 (no retry)", got)
	}
	if got := p.rpcCount(); got != 0 {
		t.Errorf("peer saw %d JSON-RPC POSTs, want 0 for the card verb", got)
	}

	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("read record: %v", err)
	}
	var rec struct {
		CardDigest string `json:"card_digest"`
		CardETag   string `json:"card_etag"`
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatalf("record is not JSON: %v\n%s", err, raw)
	}
	if want := "sha256:" + fmt.Sprintf("%x", sha256Of(p.cardBytes())); rec.CardDigest != want {
		t.Errorf("record card_digest = %q, want %q", rec.CardDigest, want)
	}
	if rec.CardETag == "" {
		t.Error("record carries no card_etag, want the peer's validator")
	}
	if strings.Contains(stdout+stderr, "peer-tok") {
		t.Errorf("the credential reached the output (stdout: %s, stderr: %s)", stdout, stderr)
	}
}

// TestA2AClientDiscoveryCredentialGenuine401StaysUnauthenticated keeps the
// other half: the credential WAS presented and the peer refused it, so the CLI
// exits UNAUTHENTICATED after exactly one request, and the credential is not
// printed.
func TestA2AClientDiscoveryCredentialGenuine401StaysUnauthenticated(t *testing.T) {
	p := newA2ACLIPeer(t)
	p.setForeignCard(t, "peerBearer", "")
	p.cardAuth = true
	p.requireAuth = "the-real-token"

	dir := t.TempDir()
	credPath := writeA2ACLIFile(t, dir, "peer.token", "a-wrong-token\n", 0o600)

	code, stdout, stderr := runCLI("card", "-url", p.srv.URL,
		"-scheme", "peerBearer", "-credential-file", credPath,
		"-discovery-auth", "bearer", "-json")
	if code != a2aExitUnauthenticated {
		t.Fatalf("exit = %d, want %d (stdout: %s, stderr: %s)", code, a2aExitUnauthenticated, stdout, stderr)
	}
	if !strings.Contains(stderr, "UNAUTHENTICATED") {
		t.Errorf("stderr does not name UNAUTHENTICATED:\n%s", stderr)
	}
	var reported struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(stdout), &reported); err != nil {
		t.Fatalf("-json output is not a JSON object: %v\n%s", err, stdout)
	}
	if reported.Name != "UNAUTHENTICATED" {
		t.Errorf("-json reported %q, want UNAUTHENTICATED", reported.Name)
	}
	if got := p.cardHits(); got != 1 {
		t.Errorf("peer saw %d discovery requests, want exactly 1 (no retry)", got)
	}
	if got := p.rpcCount(); got != 0 {
		t.Errorf("peer saw %d JSON-RPC POSTs, want 0 — the discovery refusal precedes any send", got)
	}
	if strings.Contains(stdout+stderr, "a-wrong-token") {
		t.Errorf("the credential reached the output (stdout: %s, stderr: %s)", stdout, stderr)
	}
}

// TestA2AClientDiscoveryHeaderForAPIKeyCardRoute covers the apiKey-style card
// route: its header name cannot come from the card (the card is what the route
// refuses to serve), so the operator names it and the CLI presents it.
func TestA2AClientDiscoveryHeaderForAPIKeyCardRoute(t *testing.T) {
	p := newA2ACLIPeer(t)
	p.setForeignCard(t, "peerKey", "X-Peer-Key")
	p.cardHeader = "X-Peer-Key"
	p.cardHeaderVal = "key-1"

	dir := t.TempDir()
	credPath := writeA2ACLIFile(t, dir, "peer.key", "key-1\n", 0o600)

	code, stdout, stderr := runCLI("card", "-url", p.srv.URL,
		"-scheme", "peerKey", "-credential-file", credPath,
		"-discovery-auth", "header:X-Peer-Key")
	if code != 0 {
		t.Fatalf("card exit = %d, want 0 (stdout: %s, stderr: %s)", code, stdout, stderr)
	}
	if got := p.cardHits(); got != 1 {
		t.Errorf("peer saw %d discovery requests, want exactly 1", got)
	}
	if strings.Contains(stdout+stderr, "key-1") {
		t.Errorf("the credential reached the output (stdout: %s, stderr: %s)", stdout, stderr)
	}
}

// TestA2AClientHelpDocumentsDiscoveryAuth keeps the help surface honest: the
// flag an operator needs for a protected card route is listed by `-h`.
func TestA2AClientHelpDocumentsDiscoveryAuth(t *testing.T) {
	code, stdout, stderr := runCLI("-h")
	if code != 0 {
		t.Fatalf("-h exit = %d, want 0 (stderr: %s)", code, stderr)
	}
	if !strings.Contains(stdout, "-discovery-auth") {
		t.Errorf("help does not list -discovery-auth:\n%s", stdout)
	}
}
