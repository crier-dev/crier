package fabric

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeResponse struct {
	status int
	body   string
}

// fakeFabric is a hermetic DuckBrain-shaped fake: no network beyond the
// loopback httptest server, no DuckBrain process, no live DuckDB.
type fakeFabric struct {
	srv *httptest.Server

	mu sync.Mutex
	// calls records each wire call in arrival order: "METHOD path".
	calls []string
	// bodies records the request body per call.
	bodies []string
	// headerSeen captures the headers of the last binding-write call.
	headerSeen http.Header
}

func fakeResponses(script map[string]fakeResponse) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = r.Body.Close()
		resp, hit := pickResponse(script, r.Method+" "+r.URL.Path)
		if !hit {
			resp = fakeResponse{status: http.StatusOK, body: `{"outcome":"inserted"}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(resp.status)
		if resp.body != "" {
			_, _ = w.Write([]byte(resp.body))
		}
	}
}

func newFakeFabric(t *testing.T, script map[string]fakeResponse) (*fakeFabric, *httptest.Server) {
	t.Helper()
	f := &fakeFabric{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.calls = append(f.calls, r.Method+" "+r.URL.Path)
		f.bodies = append(f.bodies, readAll(r))
		if strings.Contains(r.URL.Path, "/tables/"+BindingTable+"/") &&
			!strings.HasSuffix(r.URL.Path, "/declare") {
			f.headerSeen = r.Header.Clone()
		}
		f.mu.Unlock()
		fakeResponses(script)(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f, f.srv
}

func readAll(r *http.Request) string {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		return ""
	}
	return string(b)
}

// pickResponse matches the scripted response by a substring of the call.
func pickResponse(script map[string]fakeResponse, call string) (fakeResponse, bool) {
	for pattern, resp := range script {
		if strings.Contains(call, pattern) {
			return resp, true
		}
	}
	return fakeResponse{}, false
}

func (f *fakeFabric) callsInOrder() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, len(f.calls))
	copy(out, f.calls)
	return out
}

func (f *fakeFabric) callBody(call string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, c := range f.calls {
		if c == call {
			return f.bodies[i]
		}
	}
	return ""
}

func (f *fakeFabric) count(method string) int {
	n := 0
	for _, c := range f.callsInOrder() {
		if strings.HasPrefix(c, method+" ") {
			n++
		}
	}
	return n
}

func testConfig(baseURL string) Config {
	return Config{
		BaseURL:     baseURL,
		APIKeyEnv:   "FABRIC_TEST_KEY",
		Namespace:   "fabric",
		Timeout:     2 * time.Second,
		MaxAttempts: 3,
	}
}

func newTestClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	c, err := New(testConfig(baseURL), Deps{
		Env: func(key string) string {
			if key == "FABRIC_TEST_KEY" {
				return "test-fabric-key"
			}
			return ""
		},
		Sleep: func(time.Duration) {}, // deterministic: no real backoff
	})
	if err != nil {
		t.Fatalf("fabric.New: %v", err)
	}
	return c
}

func testIdentity() Identity {
	return Identity{
		SessionID: "sess-001",
		Project:   "crier",
		TaskID:    "tag-001",
		Mode:      "live",
		Platform:  "crier",
	}
}

func TestNewRejectsBrokenConfig(t *testing.T) {
	if _, err := New(Config{}, Deps{}); err == nil {
		t.Fatalf("New accepted a disabled config; the caller decides enabled-vs-disabled")
	}
	if _, err := New(Config{BaseURL: "http://127.0.0.1:1", APIKeyEnv: "FABRIC_MISSING_XYZ"},
		Deps{Env: func(string) string { return "" }}); err == nil {
		t.Fatalf("New accepted a config whose api_key_env names no value")
	}
	if _, err := New(Config{BaseURL: "not a url"}, Deps{Env: func(string) string { return "k" }}); err == nil {
		t.Fatalf("New accepted a non-absolute base URL")
	}
}

func TestValidateIdentityRefusesBlankFields(t *testing.T) {
	cases := map[string]Identity{
		"project":    {SessionID: "s", TaskID: "t"},
		"task_id":    {SessionID: "s", Project: "p"},
		"session_id": {SessionID: "", Project: "p", TaskID: "t"},
	}
	for field, id := range cases {
		err := ValidateIdentity(id)
		var idErr *IdentityError
		if !errors.As(err, &idErr) {
			t.Fatalf("%s: expected IdentityError, got %v", field, err)
		}
		if idErr.Field != field {
			t.Fatalf("%s: refusal named %q", field, idErr.Field)
		}
	}
	if err := ValidateIdentity(Identity{SessionID: "s", Project: "p", TaskID: "t"}); err != nil {
		t.Fatalf("complete identity refused: %v", err)
	}
}

func TestTagDeclaresThenWritesBinding(t *testing.T) {
	f, srv := newFakeFabric(t, nil)
	c := newTestClient(t, srv.URL)

	cit, err := c.Tag(context.Background(), testIdentity())
	if err != nil {
		t.Fatalf("Tag: %v", err)
	}
	if !cit.Tagged() || cit.Outcome != "inserted" {
		t.Fatalf("expected a written binding, got %+v", cit)
	}

	got := f.callsInOrder()
	if len(got) != 2 ||
		!strings.HasSuffix(got[0], "/tables/"+BindingTable+"/declare") ||
		!strings.HasSuffix(got[1], "/tables/"+BindingTable+"/sess-001") {
		t.Fatalf("expected declare-then-write, got %v", got)
	}

	var declared struct {
		Columns []Column `json:"columns"`
		Primary string   `json:"primary"`
	}
	if err := json.Unmarshal([]byte(f.callBody(got[0])), &declared); err != nil {
		t.Fatalf("declare body: %v", err)
	}
	if declared.Primary != "session_id" || len(declared.Columns) != 11 {
		t.Fatalf("declared %d columns (primary %q), expected the protocol's 11", len(declared.Columns), declared.Primary)
	}

	var row map[string]any
	if err := json.Unmarshal([]byte(f.callBody(got[1])), &row); err != nil {
		t.Fatalf("write body: %v", err)
	}
	for key, want := range map[string]any{
		"session_id": "sess-001", "project": "crier", "task_id": "tag-001",
		"mode": "live", "platform": "crier", "grade": "unknown",
	} {
		if row[key] != want {
			t.Fatalf("row[%s] = %v, want %v", key, row[key], want)
		}
	}
	if !strings.Contains(f.callBody(got[1]), "last_activity_at") {
		t.Fatalf("binding row carries no last_activity_at: %s", f.callBody(got[1]))
	}
}

func TestTagSendsProtocolHeaders(t *testing.T) {
	f, srv := newFakeFabric(t, nil)
	c := newTestClient(t, srv.URL)

	if _, err := c.Tag(context.Background(), testIdentity()); err != nil {
		t.Fatalf("Tag: %v", err)
	}
	h := f.headerSeen
	if h.Get("X-Fabric-Version") != Version {
		t.Fatalf("X-Fabric-Version = %q, want %q", h.Get("X-Fabric-Version"), Version)
	}
	if h.Get("x-api-key") != "test-fabric-key" {
		t.Fatalf("x-api-key missing from the write call")
	}
	if h.Get("Idempotency-Key") == "" {
		t.Fatalf("write call carries no Idempotency-Key")
	}
}

func TestTagDeterministicRefusalDegradesWithoutRetry(t *testing.T) {
	f, srv := newFakeFabric(t, map[string]fakeResponse{
		"/tables/" + BindingTable + "/sess": {status: 409, body: `{"error":"session exists","code":"SESSION_CONFLICT"}`},
	})
	c := newTestClient(t, srv.URL)

	cit, err := c.Tag(context.Background(), testIdentity())
	if err != nil {
		t.Fatalf("a deterministic refusal must degrade, not error: %v", err)
	}
	if cit.Tagged() || cit.Degraded == "" {
		t.Fatalf("expected untagged degraded citation, got %+v", cit)
	}
	if !strings.Contains(cit.Degraded, "refused by fabric") {
		t.Fatalf("degraded reason names the refusal class: %q", cit.Degraded)
	}
	if n := f.count("PUT"); n != 1 {
		t.Fatalf("a 409 is never retried; write attempts = %d", n)
	}
}

func TestTagRetries503BoundedThenDegrades(t *testing.T) {
	f, srv := newFakeFabric(t, map[string]fakeResponse{
		"/tables/" + BindingTable + "/sess": {status: 503, body: `{"error":"try later","code":"SERIALIZER_LOCKED"}`},
	})
	c := newTestClient(t, srv.URL)

	cit, err := c.Tag(context.Background(), testIdentity())
	if err != nil {
		t.Fatalf("Tag on a 503ing fabric degrades: %v", err)
	}
	if cit.Tagged() || cit.Degraded == "" {
		t.Fatalf("expected untagged degraded citation, got %+v", cit)
	}
	if n := f.count("PUT"); n != 3 {
		t.Fatalf("503 retries bounded at MaxAttempts=3, got %d write attempts", n)
	}
}

func TestTagUnreachableDegrades(t *testing.T) {
	// A closed loopback port: no server, no DNS, no real network beyond the
	// local socket stack.
	c, err := New(Config{BaseURL: "http://127.0.0.1:1", APIKeyEnv: "FABRIC_TEST_KEY", Timeout: time.Second, MaxAttempts: 1},
		Deps{Env: func(string) string { return "k" }, Sleep: func(time.Duration) {}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	cit, err := c.Tag(context.Background(), testIdentity())
	if err != nil {
		t.Fatalf("Tag on an unreachable fabric must degrade: %v", err)
	}
	if cit.Tagged() || cit.Degraded == "" || !strings.Contains(cit.Degraded, "unavailable") {
		t.Fatalf("expected degrade with reason, got %+v", cit)
	}
}

func TestTagsValueDeterministicFormat(t *testing.T) {
	got := TagsValue(Identity{SessionID: "s1", Project: "crier", TaskID: "tag-1", Mode: "live"})
	want := "mode=live;project=crier;session=s1;task=tag-1"
	if got != want {
		t.Fatalf("TagsValue = %q, want %q", got, want)
	}
	if again := TagsValue(Identity{SessionID: "s1", Project: "crier", TaskID: "tag-1", Mode: "live"}); again != got {
		t.Fatalf("TagsValue is not stable across calls")
	}
}
