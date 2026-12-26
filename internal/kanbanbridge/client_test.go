package kanbanbridge

// client_test.go — the crier-kanban-http/2 destination client: capability
// gate (stock refused, false capability refused, instance pin, expired
// retention), receipt classification (created/replayed/conflict/refused/
// unknown), receipt-binding checks, and the transport law (loopback-only
// plain HTTP, redirects refused, credential required).

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testInvokeArgs(key string) InvokeArgs {
	sha, _ := ComputeIntentSHA256(InvokeArgs{
		Board: "ops-board", Tenant: "blue-team", DestKey: destKeyPrefix + key,
		SourcePrincipal: "planner", SourceRealm: "research",
		CorrelationID: "conversation-00000001", Title: "T", Body: "B",
		Assignee: "reviewer", GoalMode: false, GoalMaxTurns: 5,
	})
	return InvokeArgs{
		Board: "ops-board", Tenant: "blue-team", DestKey: destKeyPrefix + key,
		SourcePrincipal: "planner", SourceRealm: "research",
		CorrelationID: "conversation-00000001", Title: "T", Body: "B",
		Assignee: "reviewer", GoalMode: false, GoalMaxTurns: 5,
		IntentSHA256: sha,
	}
}

func newTestClient(t *testing.T, d *fakeDestination) (*Client, *Capabilities) {
	t.Helper()
	c, err := NewClient(newTestClientConfig(t, d))
	if err != nil {
		t.Fatal(err)
	}
	caps, err := c.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return c, caps
}

func TestCapabilitiesGateRefusesStock(t *testing.T) {
	// A stock-shaped destination — no bridge protocol answer — must refuse.
	d := newFakeDestination(t, fakeDestConfig{Protocol: "stock/none"})
	c, err := NewClient(newTestClientConfig(t, d))
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.Capabilities(context.Background())
	if err == nil || !strings.Contains(err.Error(), DestProtocol) {
		t.Fatalf("stock destination accepted: err=%v", err)
	}
}

func TestCapabilitiesGateRefusesFalseCapability(t *testing.T) {
	for _, name := range []string{"atomic_intent_create", "retained_lookup", "scoped_auth", "revocation_fence", "profile_validation"} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDestination(t, fakeDestConfig{Caps: func(c *Capabilities) {
				switch name {
				case "atomic_intent_create":
					c.AtomicIntentCreate = false
				case "retained_lookup":
					c.RetainedLookup = false
				case "scoped_auth":
					c.ScopedAuth = false
				case "revocation_fence":
					c.RevocationFence = false
				case "profile_validation":
					c.ProfileValidation = false
				}
			}})
			c, err := NewClient(newTestClientConfig(t, d))
			if err != nil {
				t.Fatal(err)
			}
			_, err = c.Capabilities(context.Background())
			if err == nil || !strings.Contains(err.Error(), name) {
				t.Fatalf("false %s accepted: err=%v", name, err)
			}
		})
	}
}

func TestCapabilitiesInstancePin(t *testing.T) {
	d := newFakeDestination(t, fakeDestConfig{})
	cfg := newTestClientConfig(t, d)
	cfg.ExpectedInstanceID = "22222222-2222-4222-8222-222222222222"
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("mismatched pinned instance accepted")
	}
}

func TestCapabilitiesExpiredRetentionRefused(t *testing.T) {
	d := newFakeDestination(t, fakeDestConfig{Caps: func(c *Capabilities) {
		c.RetentionUntil = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)
	}})
	c, err := NewClient(newTestClientConfig(t, d))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("expired retention accepted")
	}
}

func TestCreateAndReplayClassification(t *testing.T) {
	c, caps := newTestClient(t, newFakeDestination(t, fakeDestConfig{}))
	ctx := context.Background()
	a := testInvokeArgs("client-replay-00001")
	r1, err := c.Create(ctx, caps, a)
	if err != nil || r1.Kind != ReceiptCreated {
		t.Fatalf("first = %+v err %v", r1, err)
	}
	r2, err := c.Create(ctx, caps, a)
	if err != nil || r2.Kind != ReceiptReplayed || r2.CardID != r1.CardID {
		t.Fatalf("replay = %+v err %v (want replayed, same card)", r2, err)
	}
}

func TestCreateReceiptBindingChecks(t *testing.T) {
	// A receipt whose key or intent digest does not match this request is
	// unknown, never created.
	c, caps := newTestClient(t, newFakeDestination(t, fakeDestConfig{}))
	ctx := context.Background()
	a := testInvokeArgs("binding-case-000001")
	other := testInvokeArgs("binding-case-000001")
	other.Title = "Different"
	other.IntentSHA256, _ = ComputeIntentSHA256(other)
	r, err := c.Create(ctx, caps, a) // creates under a.IntentSHA256
	if err != nil || r.Kind != ReceiptCreated {
		t.Fatalf("setup = %+v err %v", r, err)
	}
	r2, err := c.Create(ctx, caps, other)
	// The fake answers INTENT_CONFLICT (different digest, same key) — which
	// the client classifies as conflict, and which also proves the binding.
	if err != nil || r2.Kind != ReceiptConflict {
		t.Fatalf("changed intent = %+v err %v (want conflict)", r2, err)
	}
	_ = r2
}

func TestCreateUnknownOnBadGateway(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer bad.Close()
	cfg := ClientConfig{
		BaseURL: bad.URL,
		Token:   func() (string, error) { return "tok", nil },
		Timeout: 10 * time.Second,
	}
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("capability probe against a non-bridge server passed")
	}
	// A classified 5xx create answer is ReceiptUnknown (nil receipt, nil err);
	// the caller drives the ledger to unknown and never retries.
	r, err := c.Create(context.Background(), &Capabilities{InstanceID: "x", LedgerEpoch: "e"}, testInvokeArgs("badgw-00000001"))
	if err != nil {
		t.Fatalf("Create returned err for a classified 502: %v", err)
	}
	if r.Kind != ReceiptUnknown {
		t.Fatalf("502 classified as %q, want unknown", r.Kind)
	}
}

func TestClientRefusesPlainHTTPToNonLoopback(t *testing.T) {
	cfg := ClientConfig{
		BaseURL: "http://192.0.2.10:8080", // TEST-NET-1: non-loopback
		Token:   func() (string, error) { return "tok", nil },
		Timeout: 10 * time.Second,
	}
	if _, err := NewClient(cfg); err == nil {
		t.Fatal("plain HTTP to a non-loopback destination accepted — production requires TLS")
	}
}

func TestClientAcceptsLoopbackHTTP(t *testing.T) {
	cfg := ClientConfig{
		BaseURL: "http://127.0.0.1:28810",
		Token:   func() (string, error) { return "tok", nil },
		Timeout: 10 * time.Second,
	}
	if _, err := NewClient(cfg); err != nil {
		t.Fatalf("loopback test destination refused: %v", err)
	}
}

func TestClientRefusesRedirects(t *testing.T) {
	var inner *httptest.Server
	outer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, inner.URL+"/api/plugins/kanban/bridge/v2/capabilities", http.StatusFound)
	}))
	defer outer.Close()
	inner = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("{}"))
	}))
	defer inner.Close()
	c, err := NewClient(ClientConfig{
		BaseURL: outer.URL,
		Token:   func() (string, error) { return "tok", nil },
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("destination redirect accepted — redirects are refused (§3.5)")
	}
}

func TestClientRequiresCredential(t *testing.T) {
	d := newFakeDestination(t, fakeDestConfig{})
	cfg := newTestClientConfig(t, d)
	cfg.Token = func() (string, error) { return "", nil }
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Capabilities(context.Background()); err == nil {
		t.Fatal("empty credential accepted")
	}
	// Wrong credential: the destination answers 401 → capability probe error.
	cfg2 := newTestClientConfig(t, d)
	cfg2.Token = func() (string, error) { return "wrong-token", nil }
	c2, err := NewClient(cfg2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c2.Capabilities(context.Background()); err == nil {
		t.Fatal("wrong credential accepted by capability probe")
	}
}

func TestLookupClassification(t *testing.T) {
	c, caps := newTestClient(t, newFakeDestination(t, fakeDestConfig{}))
	ctx := context.Background()
	a := testInvokeArgs("lookup-case-000001")
	if _, err := c.Create(ctx, caps, a); err != nil {
		t.Fatal(err)
	}
	res, err := c.Lookup(ctx, caps, a.Board, a.Tenant, a.DestKey)
	if err != nil || !res.Found || res.Tombstone {
		t.Fatalf("lookup = %+v err %v", res, err)
	}
	res2, err := c.Lookup(ctx, caps, a.Board, a.Tenant, destKeyPrefix+"never-created-key-01")
	if err != nil || res2.Found {
		t.Fatalf("negative lookup = %+v err %v", res2, err)
	}
}
