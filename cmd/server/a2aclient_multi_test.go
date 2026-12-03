package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/a2a"
)

func TestA2AClientMultipleCredentials(t *testing.T) {
	const bearer = "secret-bearer-value"
	const key = "secret-key-value"
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte(bearer), 0600); err != nil {
		t.Fatal(err)
	}
	req := func(names ...string) a2a.SecurityRequirement {
		m := map[string]a2a.StringList{}
		for _, n := range names {
			m[n] = a2a.StringList{}
		}
		return a2a.SecurityRequirement{Schemes: m}
	}
	cases := []struct {
		name                 string
		requirements         []a2a.SecurityRequirement
		flags                []string
		code                 int
		auth, key, errorText string
	}{
		{"and", []a2a.SecurityRequirement{req("peerBearer", "peerKey")}, []string{"-credential-file", "peerBearer=" + path, "-credential-env", "peerKey=KEY"}, 0, "Bearer " + bearer, key, ""},
		{"missing", []a2a.SecurityRequirement{req("peerBearer", "peerKey")}, []string{"-credential-file", "peerBearer=" + path}, 7, "", "", "this client is missing peerKey"},
		{"or-first-satisfiable", []a2a.SecurityRequirement{req("peerBearer", "peerKey"), req("peerBearer")}, []string{"-credential-file", "peerBearer=" + path}, 0, "Bearer " + bearer, "", ""},
		{"or-first", []a2a.SecurityRequirement{req("peerBearer"), req("peerBearer", "peerKey")}, []string{"-credential-file", "peerBearer=" + path, "-credential-env", "peerKey=KEY"}, 0, "Bearer " + bearer, "", ""},
		{"legacy", []a2a.SecurityRequirement{req("peerBearer")}, []string{"-scheme", "peerBearer", "-credential-file", path}, 0, "Bearer " + bearer, "", ""},
		{"duplicate", nil, []string{"-credential-file", "peerBearer=" + path, "-credential-env", "peerBearer=KEY"}, 2, "", "", "duplicate scheme"},
		{"mixed", nil, []string{"-credential-file", path, "-credential-env", "peerKey=KEY"}, 2, "", "", "bare credential"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newA2ACLIPeer(t)
			var card a2a.AgentCard
			if err := json.Unmarshal(p.cardBytes(), &card); err != nil {
				t.Fatal(err)
			}
			card.SecuritySchemes = map[string]a2a.SecurityScheme{"peerBearer": {HTTPAuth: &a2a.HTTPAuthSecurityScheme{Scheme: "bearer"}}, "peerKey": {APIKey: &a2a.APIKeySecurityScheme{Location: "header", Name: "X-Peer-Key"}}}
			card.SecurityRequirements = tc.requirements
			raw, err := json.Marshal(card)
			if err != nil {
				t.Fatal(err)
			}
			p.mu.Lock()
			p.card = raw
			p.mu.Unlock()
			args := append([]string{"send", "-url", p.srv.URL, "-text", "hello"}, tc.flags...)
			var out, stderr bytes.Buffer
			code := runA2AClient(args, &out, &stderr, func(name string) string {
				if name == "KEY" {
					return key
				}
				return ""
			})
			if code != tc.code || !strings.Contains(stderr.String(), tc.errorText) {
				t.Fatalf("code %d stderr %s", code, stderr.String())
			}
			p.mu.Lock()
			auth, gotKey, hits := p.lastAuthSeen, p.lastKeySeen, p.rpcHits
			p.mu.Unlock()
			if code == 0 && (auth != tc.auth || gotKey != tc.key || hits != 1) {
				t.Fatalf("headers auth=%q key=%q hits=%d", auth, gotKey, hits)
			}
			for _, secret := range []string{bearer, key} {
				if strings.Contains(out.String(), secret) || strings.Contains(stderr.String(), secret) || strings.Contains(strings.Join(args, " "), secret) {
					t.Fatal("secret leaked")
				}
			}
		})
	}
}
