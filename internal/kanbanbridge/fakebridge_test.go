package kanbanbridge

// fakebridge_test.go — a TEST-ONLY stand-in for a crier-kanban-http/2
// destination (specs/CRIER-HERMES-REMOTE-HTTP-V2.md §6 "bounded prototype":
// explicitly labeled test-only server; mock results test the client state
// machine and the ingress wiring only and are NOT evidence of Hermes
// guarantees). It implements the three operations of the protocol:
// authenticated capabilities, atomic intent-bound create with immutable
// receipts, and retained lookup — with enough fidelity (same-key replay,
// INTENT_CONFLICT, transport-failure injection) to exercise every classified
// outcome the client can produce.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"sync"
	"testing"
	"time"
)

type fakeDestCard struct {
	ID                 string `json:"id"`
	Title              string `json:"title"`
	Body               string `json:"body"`
	Assignee           string `json:"assignee"`
	Tenant             string `json:"tenant"`
	IdempotencyKey     string `json:"idempotency_key"`
	GoalMode           bool   `json:"goal_mode"`
	GoalMaxTurns       int    `json:"goal_max_turns"`
	WorkspaceKind      string `json:"workspace_kind"`
	CompletionContract string `json:"completion_contract"`
}

type fakeDestReceipt struct {
	InstanceID     string        `json:"instance_id"`
	LedgerEpoch    string        `json:"ledger_epoch"`
	Key            string        `json:"key"`
	IntentSHA256   string        `json:"intent_sha256"`
	Card           *fakeDestCard `json:"card,omitempty"`
	RetentionUntil string        `json:"retention_until"`
	Tombstone      bool          `json:"tombstone"`
}

type fakeDestConfig struct {
	InstanceID string
	Epoch      string
	Protocol   string              // defaults to DestProtocol; override to test stock refusal
	Caps       func(*Capabilities) // post-parse mutation hook
	Token      string
}

type fakeDestState struct {
	mu                sync.Mutex
	receipts          map[string]*fakeDestReceipt
	createCalls       int
	failCreateWith    int // answers the NEXT create with this status, once
	corruptNextLookup bool
	breakAuth         bool
}

type fakeDestination struct {
	cfg    fakeDestConfig
	state  *fakeDestState
	server *httptest.Server
}

func newFakeDestination(t *testing.T, cfg fakeDestConfig) *fakeDestination {
	t.Helper()
	if cfg.Protocol == "" {
		cfg.Protocol = DestProtocol
	}
	if cfg.InstanceID == "" {
		cfg.InstanceID = "11111111-1111-4111-8111-111111111111"
	}
	if cfg.Epoch == "" {
		cfg.Epoch = "epoch-1"
	}
	if cfg.Token == "" {
		cfg.Token = "test-only-destination-token"
	}
	d := &fakeDestination{cfg: cfg, state: &fakeDestState{receipts: map[string]*fakeDestReceipt{}}}
	d.server = httptest.NewServer(http.HandlerFunc(d.serve))
	t.Cleanup(d.server.Close)
	return d
}

func (d *fakeDestination) capabilitiesJSON() []byte {
	caps := Capabilities{
		Protocol:           d.cfg.Protocol,
		InstanceID:         d.cfg.InstanceID,
		LedgerEpoch:        d.cfg.Epoch,
		RetentionUntil:     time.Now().Add(365 * 24 * time.Hour).UTC().Format(time.RFC3339),
		ScopedAuth:         true,
		AtomicIntentCreate: true,
		RetainedLookup:     true,
		ProfileValidation:  true,
		RevocationFence:    true,
		AtomicSchedule:     false,
	}
	if d.cfg.Caps != nil {
		d.cfg.Caps(&caps)
	}
	raw, _ := json.Marshal(caps)
	return raw
}

var fakeKeyPath = regexp.MustCompile(`^/api/plugins/kanban/bridge/v2/requests/([^/?]+)`)

func (d *fakeDestination) serve(w http.ResponseWriter, r *http.Request) {
	d.state.mu.Lock()
	breakAuth := d.state.breakAuth
	d.state.mu.Unlock()
	if breakAuth || r.Header.Get("Authorization") != "Bearer "+d.cfg.Token {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "INVALID_REQUEST"})
		return
	}
	switch {
	case r.URL.Path == "/api/plugins/kanban/bridge/v2/capabilities" && r.Method == http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(d.capabilitiesJSON())
	case r.URL.Path == "/api/plugins/kanban/bridge/v2/requests" && r.Method == http.MethodPost:
		d.create(w, r)
	case fakeKeyPath.MatchString(r.URL.Path) && r.Method == http.MethodGet:
		d.lookup(w, r)
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (d *fakeDestination) create(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var body struct {
		Protocol     string         `json:"protocol"`
		InstanceID   string         `json:"instance_id"`
		Board        string         `json:"board"`
		Tenant       string         `json:"tenant"`
		Key          string         `json:"key"`
		IntentSHA256 string         `json:"intent_sha256"`
		Intent       map[string]any `json:"intent"`
	}
	if err := json.Unmarshal(raw, &body); err != nil || body.Key == "" || body.IntentSHA256 == "" || body.Intent == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "INVALID_REQUEST"})
		return
	}
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	d.state.createCalls++
	if d.state.failCreateWith != 0 {
		code := d.state.failCreateWith
		d.state.failCreateWith = 0
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "UNAVAILABLE"})
		return
	}
	if existing, ok := d.state.receipts[body.Key]; ok {
		if existing.IntentSHA256 != body.IntentSHA256 {
			w.WriteHeader(http.StatusConflict)
			_ = json.NewEncoder(w).Encode(map[string]string{"code": "INTENT_CONFLICT"})
			return
		}
		// Same-key same-intent replay: 200 + the ORIGINAL receipt.
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]any{"receipt": existing})
		return
	}
	get := func(k string) string {
		if v, ok := body.Intent[k].(string); ok {
			return v
		}
		return ""
	}
	goalMode := false
	if v, ok := body.Intent["goal_mode"].(bool); ok {
		goalMode = v
	}
	turns := 0
	if v, ok := body.Intent["goal_max_turns"].(float64); ok {
		turns = int(v)
	}
	card := &fakeDestCard{
		ID:                 fmt.Sprintf("card-%d", d.state.createCalls),
		Title:              get("title"),
		Body:               get("body"),
		Assignee:           get("assignee"),
		Tenant:             body.Tenant,
		IdempotencyKey:     body.Key,
		GoalMode:           goalMode,
		GoalMaxTurns:       turns,
		WorkspaceKind:      "scratch",
		CompletionContract: "local-only",
	}
	rc := &fakeDestReceipt{
		InstanceID:     d.cfg.InstanceID,
		LedgerEpoch:    d.cfg.Epoch,
		Key:            body.Key,
		IntentSHA256:   body.IntentSHA256,
		Card:           card,
		RetentionUntil: time.Now().Add(365 * 24 * time.Hour).UTC().Format(time.RFC3339),
	}
	d.state.receipts[body.Key] = rc
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{"receipt": rc})
}

func (d *fakeDestination) lookup(w http.ResponseWriter, r *http.Request) {
	m := fakeKeyPath.FindStringSubmatch(r.URL.Path)
	key := m[1]
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	if d.state.corruptNextLookup {
		d.state.corruptNextLookup = false
		_, _ = w.Write([]byte(`{"receipt":`))
		return
	}
	rc, ok := d.state.receipts[key]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"code": "NO_RECEIPT"})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"receipt": rc})
}

// --- test accessors ---

func (d *fakeDestination) createCalls() int {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	return d.state.createCalls
}

func (d *fakeDestination) failNextCreate(status int) {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	d.state.failCreateWith = status
}

func (d *fakeDestination) corruptNextLookup() {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	d.state.corruptNextLookup = true
}

func (d *fakeDestination) cardCount() int {
	d.state.mu.Lock()
	defer d.state.mu.Unlock()
	n := 0
	for _, rc := range d.state.receipts {
		if !rc.Tombstone && rc.Card != nil {
			n++
		}
	}
	return n
}

func newTestClientConfig(t *testing.T, d *fakeDestination) ClientConfig {
	t.Helper()
	token := d.cfg.Token
	return ClientConfig{
		BaseURL: d.server.URL,
		Token:   func() (string, error) { return token, nil },
		Timeout: 10 * time.Second,
	}
}
