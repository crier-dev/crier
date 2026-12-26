package kanbanbridge

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"time"
)

// AuditEvent is one structured audit record. It carries the trusted principal
// (verified before population), digests instead of raw caller identifiers, and
// never a token, signature, body, title, CLI output, or credential.
type AuditEvent struct {
	Time              string `json:"ts"`
	RequestID         string `json:"request_id,omitempty"`
	Decision          string `json:"decision"` // allow | refuse | outcome
	Code              string `json:"code,omitempty"`
	TrustBasis        string `json:"trust_basis,omitempty"`
	Agent             string `json:"agent,omitempty"`
	Realm             string `json:"realm,omitempty"`
	Board             string `json:"board,omitempty"`
	Tenant            string `json:"tenant,omitempty"`
	PolicyRevision    int    `json:"policy_revision,omitempty"`
	KeyDigest         string `json:"key_digest,omitempty"`
	CorrelationDigest string `json:"correlation_digest,omitempty"`
	ScopeDigest       string `json:"scope_digest,omitempty"`
	State             string `json:"state,omitempty"`
	CardID            string `json:"card_id,omitempty"`
	Detail            string `json:"detail,omitempty"`
}

// Auditor persists audit events. An allow-path Record error is fatal for the
// request (fail closed before the side effect); refusal-path failures are
// logged and surfaced to the operator without changing the refusal.
type Auditor interface {
	Record(AuditEvent) error
}

// FileAuditor appends one JSON object per line to a durable local file and
// fsyncs before returning, so an audit "allow" is on stable storage before
// the external create starts.
type FileAuditor struct {
	mu sync.Mutex
	f  *os.File
}

func OpenAuditor(path string) (*FileAuditor, error) {
	if path == "" || path[0] != '/' {
		return nil, errors.New("absolute audit file path required")
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	return &FileAuditor{f: f}, nil
}

func (a *FileAuditor) Record(e AuditEvent) error {
	if e.Time == "" {
		e.Time = nowRFC3339()
	}
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	a.mu.Lock()
	defer a.mu.Unlock()
	if _, err := a.f.Write(line); err != nil {
		return err
	}
	return a.f.Sync()
}

func (a *FileAuditor) Close() error { return a.f.Close() }

// AuditDigest is a domain-separated SHA-256 for caller-controlled identifiers
// (key, correlation id). Raw values never reach the audit log; the digest is
// for correlation, not secrecy.
func AuditDigest(kind, value string) string {
	h := sha256.Sum256([]byte("crier.kanban.audit.v1\x00" + kind + "\x00" + value))
	return hex.EncodeToString(h[:])
}

func nowRFC3339() string { return time.Now().UTC().Format(time.RFC3339Nano) }
