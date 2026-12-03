package client

import (
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/a2a"
)

func TestCredentialRequiredMissingSchemes(t *testing.T) {
	card := &a2a.AgentCard{SecurityRequirements: []a2a.SecurityRequirement{{Schemes: map[string]a2a.StringList{"peerBearer": {}, "peerKey": {}, "peerOther": {}}}}}
	for _, tc := range []struct {
		name  string
		creds []Credential
		want  string
	}{
		{"none", nil, "holds no credential for it"},
		{"partial", []Credential{{Scheme: "peerBearer"}}, "this client is missing peerKey+peerOther"},
		{"two", []Credential{{Scheme: "peerBearer"}, {Scheme: "peerOther"}}, "this client is missing peerKey"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := credentialRequired(card, tc.creds...)
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("got %v; want %s", err, tc.want)
			}
		})
	}
}
