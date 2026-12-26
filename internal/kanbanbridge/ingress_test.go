package kanbanbridge

// ingress_test.go — production-mux-shaped fixtures for POST /kanban/v2/cards
// against a test-only crier-kanban-http/2 destination (§7.6 tests row):
// authorized create with exact readback, denial, replay, conflict, signature
// body-binding, unknown/refused classification, and the rule that a transport
// acknowledgment is never represented as card creation.

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crier-dev/crier/internal/ratelimit"
	"github.com/crier-dev/crier/internal/registry"
)

const (
	testAgent  = "planner"
	testRealm  = "research"
	testBoard  = "ops-board"
	testTenant = "blue-team"
)

func testPolicy() *Policy {
	raw := []byte(`{
  "version": "crier.kanban.policy.v1",
  "revision": 7,
  "grants": [{
    "agent": "planner", "realm": "research", "board": "ops-board", "tenant": "blue-team",
    "assignees": ["reviewer"], "allow_goal": true, "allow_single": true, "max_goal_turns": 5,
    "quota": {"per_minute": 0, "max_outstanding": 0}
  }]
}`)
	p, err := ParsePolicy(raw)
	if err != nil {
		panic(err)
	}
	return p
}

type testEnv struct {
	bridge     *Bridge
	server     *httptest.Server
	store      *registry.MemoryStore
	priv       ed25519.PrivateKey
	dest       *fakeDestination
	auditPath  string
	ledgerPath string
}

func newTestEnv(t *testing.T) *testEnv {
	t.Helper()
	dest := newFakeDestination(t, fakeDestConfig{})
	store := registry.NewMemoryStore()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Register(&registry.Agent{ID: testAgent, Namespace: testRealm, PublicKey: registry.HexKey(pub)}); err != nil {
		t.Fatal(err)
	}
	handler := registry.NewHandler(store)
	ledgerPath := filepath.Join(t.TempDir(), "ledger.jsonl")
	ledger, err := OpenLedger(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ledger.Close() })
	auditPath := filepath.Join(t.TempDir(), "audit.jsonl")
	auditor, err := OpenAuditor(auditPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = auditor.Close() })
	client, err := NewClient(newTestClientConfig(t, dest))
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := NewBridge(BridgeConfig{
		Policy: testPolicy(), Ledger: ledger, Client: client, Audit: auditor,
		MaxConcurrency: 2, Timeout: 10 * time.Second,
	}, handler, store)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(bridge.ServeHTTP))
	t.Cleanup(server.Close)
	return &testEnv{bridge: bridge, server: server, store: store, priv: priv, dest: dest, auditPath: auditPath, ledgerPath: ledgerPath}
}

func testRequestBody(key string, mutate func(map[string]any)) []byte {
	body := map[string]any{
		"version": Version, "sender": testAgent, "source_namespace": testRealm,
		"destination": map[string]any{"board": testBoard, "tenant": testTenant},
		"title":       "Bridge test card", "body": "body line one\ntbody two\n",
		"assignee": "reviewer", "goal": true, "goal_max_turns": 5,
		"key": key, "correlation_id": "conversation-00000001",
	}
	if mutate != nil {
		mutate(body)
	}
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return raw
}

const testRoutePath = "/kanban/v2/cards"

func (e *testEnv) sign(t *testing.T, body []byte, mutateReq func(*http.Request)) *http.Request {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, testRoutePath, bytes.NewReader(body))
	ts := fmt.Sprint(time.Now().Unix())
	digest := sha256HexTest(body)
	r.Header.Set("X-Agent-ID", testAgent)
	r.Header.Set("X-Agent-Ts", ts)
	r.Header.Set("X-Agent-Body-SHA256", digest)
	r.Header.Set("X-Agent-Sig", hex.EncodeToString(ed25519.Sign(e.priv, sigPayload("POST", testRoutePath, ts, digest))))
	r.RequestURI = ""
	if mutateReq != nil {
		mutateReq(r)
	}
	return r
}

func sigPayload(method, path, ts, digest string) []byte {
	return []byte(method + "\n" + path + "\n" + ts + "\nsha256:" + digest)
}

func sha256HexTest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (e *testEnv) do(t *testing.T, body []byte, mutateReq func(*http.Request)) *http.Response {
	t.Helper()
	req := e.sign(t, body, mutateReq)
	u, err := url.Parse(e.server.URL)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Scheme = u.Scheme
	req.URL.Host = u.Host
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func decodeBody(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("body not JSON: %q", raw)
	}
	return m
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestIngressMethodAndBodyBounds(t *testing.T) {
	e := newTestEnv(t)
	resp, err := http.Get(e.server.URL + testRoutePath)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /kanban/v2/cards = %d, want 405", resp.StatusCode)
	}
	oversized := make([]byte, maxRequest+1)
	resp2 := e.do(t, oversized, nil)
	defer func() { _ = resp2.Body.Close() }()
	if resp2.StatusCode != http.StatusBadRequest {
		t.Fatalf("oversized body = %d, want 400", resp2.StatusCode)
	}
}

func TestIngressHappyPathAndReplay(t *testing.T) {
	e := newTestEnv(t)
	body := testRequestBody("replay-case-0000001", nil)
	resp := e.do(t, body, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first create = %d, want 201 (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	first := decodeBody(t, resp)
	if first["status"] != "created" || first["card_id"] == "" {
		t.Fatalf("reply shape: %v", first)
	}
	if first["version"] != ReplyVersion {
		t.Fatalf("reply version = %v, want %v", first["version"], ReplyVersion)
	}
	// A `created` reply requires a verified receipt+card readback: the
	// destination must show exactly one card with the transmitted intent.
	if got := e.dest.cardCount(); got != 1 {
		t.Fatalf("destination card count = %d, want 1", got)
	}
	// Identical replay: stored reply, no second destination write.
	resp2 := e.do(t, body, nil)
	if resp2.StatusCode != http.StatusCreated {
		t.Fatalf("replay = %d, want 201", resp2.StatusCode)
	}
	second := decodeBody(t, resp2)
	if second["card_id"] != first["card_id"] {
		t.Fatalf("replay card_id = %v, want stored %v", second["card_id"], first["card_id"])
	}
	if got := e.dest.createCalls(); got != 1 {
		t.Fatalf("destination create calls = %d, want 1 (replay must not re-execute)", got)
	}
}

func TestIngressDenyTable(t *testing.T) {
	e := newTestEnv(t)
	cases := []struct {
		name   string
		body   []byte
		req    func(*http.Request)
		status int
		code   string
	}{
		{"no signature", testRequestBody("deny-nosig-000001", nil), func(r *http.Request) {
			for _, h := range []string{"X-Agent-ID", "X-Agent-Ts", "X-Agent-Sig", "X-Agent-Body-SHA256"} {
				r.Header.Del(h)
			}
		}, http.StatusUnauthorized, CodeUnauthenticated},
		{"tampered body", testRequestBody("deny-tamper-00001", nil), func(r *http.Request) {
			// The signature covers the exact raw body; swapping the body after
			// signing must refuse.
			const swapped = `{"swapped":true}`
			r.Body = io.NopCloser(bytes.NewBufferString(swapped))
			r.ContentLength = int64(len(swapped))
		}, http.StatusUnauthorized, CodeUnauthenticated},
		{"sender mismatch", testRequestBody("deny-sender-00001", func(m map[string]any) { m["sender"] = "other-agent" }), nil, http.StatusUnauthorized, CodeUnauthenticated},
		{"realm mismatch", testRequestBody("deny-realm-000001", func(m map[string]any) { m["source_namespace"] = "other" }), nil, http.StatusForbidden, CodeNotAuthorized},
		{"no grant", testRequestBody("deny-grant-000001", func(m map[string]any) {
			m["destination"] = map[string]any{"board": "other-board", "tenant": testTenant}
		}), nil, http.StatusForbidden, CodeNotAuthorized},
		{"assignee not allowlisted", testRequestBody("deny-assign-00001", func(m map[string]any) { m["assignee"] = "unlisted" }), nil, http.StatusForbidden, CodeNotAuthorized},
		{"goal over ceiling", testRequestBody("deny-ceiling-00001", func(m map[string]any) { m["goal_max_turns"] = 6 }), nil, http.StatusForbidden, CodeNotAuthorized},
		{"v1 wire on v2 route", []byte(strings.Replace(string(testRequestBody("deny-v1wire-00001", nil)), Version, "crier.kanban.create.v1", 1)), nil, http.StatusBadRequest, CodeUnsupportedVersion},
		{"unknown field", testRequestBody("deny-unknown-00001", func(m map[string]any) { m["model_override"] = "gpt-9" }), nil, http.StatusBadRequest, CodeInvalidRequest},
		{"goal true without budget", testRequestBody("deny-nobudget-0001", func(m map[string]any) { delete(m, "goal_max_turns") }), nil, http.StatusBadRequest, CodeInvalidRequest},
		{"goal false with budget", testRequestBody("deny-fbudget-00001", func(m map[string]any) { m["goal"] = false; m["goal_max_turns"] = 3 }), nil, http.StatusBadRequest, CodeInvalidRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := e.do(t, tc.body, tc.req)
			if resp.StatusCode != tc.status {
				t.Fatalf("status = %d, want %d (%v)", resp.StatusCode, tc.status, decodeBody(t, resp))
			}
			got := decodeBody(t, resp)
			if got["code"] != tc.code {
				t.Fatalf("code = %v, want %v", got["code"], tc.code)
			}
		})
	}
	// None of the refusals may leave a reservation behind.
	rows := strings.Count(readFile(t, e.ledgerPath), `"op":"reserve"`)
	if rows != 0 {
		t.Fatalf("refusals left %d reservation(s) behind, want 0", rows)
	}
	if e.dest.cardCount() != 0 {
		t.Fatal("refusals produced destination effects")
	}
}

func TestIngressSingleModeNullBudgetMapsGrantCeiling(t *testing.T) {
	e := newTestEnv(t)
	body := testRequestBody("single-null-0000001", func(m map[string]any) {
		m["goal"] = false
		m["goal_max_turns"] = nil
	})
	resp := e.do(t, body, nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("single-mode create = %d, want 201 (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	// The commit proves the destination accepted the mapped positive budget
	// (the grant ceiling) even though the wire carried null (ruling 2026-12-25).
	raw := readFile(t, e.ledgerPath)
	if !strings.Contains(raw, `"op":"commit"`) {
		t.Fatalf("ledger missing commit event: %s", raw)
	}
	if got := e.dest.cardCount(); got != 1 {
		t.Fatalf("destination card count = %d, want 1", got)
	}
}

func TestIngressKeyConflict(t *testing.T) {
	e := newTestEnv(t)
	key := "conflict-case-0000001"
	resp := e.do(t, testRequestBody(key, nil), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first = %d, want 201", resp.StatusCode)
	}
	resp2 := e.do(t, testRequestBody(key, func(m map[string]any) { m["title"] = "Different intent" }), nil)
	if resp2.StatusCode != http.StatusConflict {
		t.Fatalf("changed intent = %d, want 409", resp2.StatusCode)
	}
	if got := decodeBody(t, resp2)["code"]; got != CodeKeyConflict {
		t.Fatalf("code = %v, want %v", got, CodeKeyConflict)
	}
	if got := e.dest.cardCount(); got != 1 {
		t.Fatalf("conflict produced destination effects: %d cards", got)
	}
}

func TestIngressUnknownOutcomeNeverRetried(t *testing.T) {
	e := newTestEnv(t)
	e.dest.failNextCreate(http.StatusServiceUnavailable)
	body := testRequestBody("unknown-case-0000001", nil)
	resp := e.do(t, body, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("destination failure = %d, want 503", resp.StatusCode)
	}
	got := decodeBody(t, resp)
	if got["code"] != CodeUnknownOutcome || got["status"] != "unknown" {
		t.Fatalf("reply = %v, want unknown/%s", got, CodeUnknownOutcome)
	}
	// Replay of an unknown reservation must answer the same refusal, never
	// re-invoke.
	resp2 := e.do(t, body, nil)
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unknown replay = %d, want 503", resp2.StatusCode)
	}
	if got := e.dest.createCalls(); got != 1 {
		t.Fatalf("destination create calls = %d, want 1 (unknown is never retried)", got)
	}
}

func TestIngressRefusedOutcomeStored(t *testing.T) {
	e := newTestEnv(t)
	e.dest.failNextCreate(http.StatusUnprocessableEntity) // e.g. PROFILE_UNAVAILABLE
	body := testRequestBody("refused-case-0000001", nil)
	resp := e.do(t, body, nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("destination refusal = %d, want 503", resp.StatusCode)
	}
	// The refusal is terminal in the ledger: replay answers the refusal.
	resp2 := e.do(t, body, nil)
	if resp2.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("refused replay = %d, want 503", resp2.StatusCode)
	}
	if e.dest.createCalls() != 1 {
		t.Fatal("refused outcome re-invoked the destination")
	}
}

func TestIngressTransportAckIsNotCreation(t *testing.T) {
	// The destination answers 201 but the readback cannot verify the stored
	// card: the ingress MUST answer unknown, never created — a transport
	// acknowledgment is not card creation (§F2, task acceptance criterion).
	e := newTestEnv(t)
	e.dest.corruptNextLookup()
	resp := e.do(t, testRequestBody("ack-not-create-00001", nil), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("unverifiable readback = %d, want 503", resp.StatusCode)
	}
	got := decodeBody(t, resp)
	if got["status"] != "unknown" {
		t.Fatalf("status = %v, want unknown", got["status"])
	}
}

func TestIngressConcurrentSameKeyOneCard(t *testing.T) {
	e := newTestEnv(t)
	body := testRequestBody("concurrent-key-000001", nil)
	const n = 5
	var wg sync.WaitGroup
	statuses := make([]int, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			resp := e.do(t, body, nil)
			statuses[i] = resp.StatusCode
		}(i)
	}
	wg.Wait()
	for _, s := range statuses {
		if s != http.StatusCreated && s != http.StatusConflict {
			t.Fatalf("unexpected concurrent status %d (all: %v)", s, statuses)
		}
	}
	// Whatever the interleaving, the destination holds EXACTLY one card and
	// saw exactly one create call — the serialized ledger is the damper.
	if got := e.dest.cardCount(); got != 1 {
		t.Fatalf("destination cards = %d, want exactly 1 (statuses: %v)", got, statuses)
	}
	if got := e.dest.createCalls(); got != 1 {
		t.Fatalf("destination create calls = %d, want 1", got)
	}
}

func TestIngressQuotaRateLimited(t *testing.T) {
	e := newTestEnv(t)
	policy := testPolicy()
	policy.Grants[0].Quota.PerMinute = 1
	e.bridge.cfg.Policy = policy
	e.bridge.rate = ratelimit.NewWindow(time.Minute)
	resp := e.do(t, testRequestBody("quota-case-00000001", nil), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first = %d, want 201", resp.StatusCode)
	}
	resp2 := e.do(t, testRequestBody("quota-case-00000002", nil), nil)
	if resp2.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("over quota = %d, want 429", resp2.StatusCode)
	}
}

func TestIngressQuarantinedBoardRefused(t *testing.T) {
	e := newTestEnv(t)
	if err := e.bridge.cfg.Ledger.QuarantineBoard(t.Context(), testBoard, "operator incident"); err != nil {
		t.Fatal(err)
	}
	resp := e.do(t, testRequestBody("quarantine-case-0001", nil), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("quarantined board = %d, want 503", resp.StatusCode)
	}
}

func TestIngressEpochChangeIsUnknown(t *testing.T) {
	// A post-restore epoch change must fence old attempts: a retained receipt
	// from a different epoch can never confirm `created` (§F7).
	e := newTestEnv(t)
	e.dest.state.mu.Lock()
	e.dest.cfg.Epoch = "epoch-2"
	e.dest.state.mu.Unlock()
	resp := e.do(t, testRequestBody("epoch-case-0000001", nil), nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("epoch change = %d, want 503", resp.StatusCode)
	}
	if got := decodeBody(t, resp)["status"]; got != "unknown" {
		t.Fatalf("status = %v, want unknown", got)
	}
}
