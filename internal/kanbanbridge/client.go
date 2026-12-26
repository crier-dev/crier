package kanbanbridge

// client.go — the v2 destination client (specs/CRIER-HERMES-REMOTE-HTTP-V2.md
// §6, the proposed destination protocol `crier-kanban-http/2`).
//
// The parent ruling (2026-12-25) binds this implementation to the v2
// destination protocol and REFUSES stock: stock Hermes has no caller identity,
// no atomic intent-bound create, no retained lookup and no per-board/tenant
// authorization (§2.2, §2.4), so a stock destination MUST NOT be treated as a
// compliant create path. The client therefore pins `protocol:
// crier-kanban-http/2` and requires the binding capability set; anything else
// (stock, unknown protocol, missing or false capabilities, mismatched
// instance) is refused, not adapted to.
//
// Transport law (§3): one canonical `Authorization: Bearer` spelling; TLS with
// server-name and certificate validation except that plain HTTP is accepted
// ONLY to a loopback address (isolated test instances); redirects refused; no
// proxy environment honored; strict JSON decoding that rejects duplicate
// members; bounded response sizes; credentials read per use and never logged.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// DestProtocol is the only destination protocol this client speaks. A
// destination advertising anything else — including stock Hermes, which
// advertises no bridge capability endpoint at all — is refused.
const DestProtocol = "crier-kanban-http/2"

// destMaxResponse bounds every destination response body.
const destMaxResponse = 1 << 20

// Capabilities is the authenticated capability document (§6). A missing field
// or false required capability prevents create.
type Capabilities struct {
	Protocol           string `json:"protocol"`
	InstanceID         string `json:"instance_id"`
	LedgerEpoch        string `json:"ledger_epoch"`
	RetentionUntil     string `json:"retention_until"`
	RetentionUntilTime time.Time
	ScopedAuth         bool `json:"scoped_auth"`
	AtomicIntentCreate bool `json:"atomic_intent_create"`
	RetainedLookup     bool `json:"retained_lookup"`
	ProfileValidation  bool `json:"profile_validation"`
	RevocationFence    bool `json:"revocation_fence"`
	AtomicSchedule     bool `json:"atomic_schedule"`
}

// destCard is the card snapshot inside a receipt or lookup.
type destCard struct {
	ID                 string  `json:"id"`
	Title              string  `json:"title"`
	Body               string  `json:"body"`
	Assignee           string  `json:"assignee"`
	Tenant             string  `json:"tenant"`
	IdempotencyKey     string  `json:"idempotency_key"`
	GoalMode           *bool   `json:"goal_mode"`
	GoalMaxTurns       *int    `json:"goal_max_turns"`
	WorkspaceKind      string  `json:"workspace_kind"`
	CompletionContract *string `json:"completion_contract"`
}

// Receipt is the immutable destination binding of scope+key+intent+card.
type destReceipt struct {
	InstanceID     string    `json:"instance_id"`
	LedgerEpoch    string    `json:"ledger_epoch"`
	Key            string    `json:"key"`
	IntentSHA256   string    `json:"intent_sha256"`
	Card           *destCard `json:"card"`
	RetentionUntil string    `json:"retention_until"`
	Tombstone      bool      `json:"tombstone"`
}

// ReceiptKind classifies one invocation attempt. Only a provably zero-side-
// effect outcome may be refused; everything else is unknown and must never be
// retried automatically.
type ReceiptKind string

const (
	ReceiptCreated  ReceiptKind = "created"
	ReceiptReplayed ReceiptKind = "replayed"
	ReceiptRefused  ReceiptKind = "refused"
	// ReceiptConflict: the destination answered INTENT_CONFLICT for a scope
	// this adapter believed unclaimed. Never a retry.
	ReceiptConflict ReceiptKind = "conflict"
	ReceiptUnknown  ReceiptKind = "unknown"
)

// Receipt is the classified outcome of one invocation attempt.
type Receipt struct {
	Kind         ReceiptKind
	CardID       string
	IntentSHA256 string
	InstanceID   string
	LedgerEpoch  string
	Note         string
}

// InvokeArgs carries one validated create intent.
type InvokeArgs struct {
	Board           string
	Tenant          string
	DestKey         string
	SourcePrincipal string
	SourceRealm     string
	CorrelationID   string
	Title           string
	Body            string
	Assignee        string
	GoalMode        bool
	GoalMaxTurns    int // always positive; the grant ceiling when goal mode is off
	IntentSHA256    string
	Timeout         time.Duration
}

// ClientConfig pins the destination at boot.
type ClientConfig struct {
	// BaseURL is the destination origin, e.g. https://hermes.internal:8443.
	// Plain http is refused unless the host is a loopback address (isolated
	// test instances); production requires TLS with validation (§3.2).
	BaseURL string
	// Token reads the machine credential per use (never cached, never logged).
	Token func() (string, error)
	// Timeout bounds every destination call (5s..120s).
	Timeout time.Duration
	// ExpectedInstanceID optionally pins the provisioned instance; when set,
	// a capabilities answer from any other instance refuses the boot.
	ExpectedInstanceID string
}

// Client is the crier-kanban-http/2 destination client.
type Client struct {
	cfg  ClientConfig
	base *url.URL
	http *http.Client
}

// NewClient validates the pinned configuration. Plain HTTP to a non-loopback
// host is refused: production traffic uses TLS with validation (§3.2).
func NewClient(cfg ClientConfig) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("destination URL required")
	}
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return nil, errors.New("destination URL must be a bare origin (scheme://host[:port])")
	}
	switch u.Scheme {
	case "https":
		// TLS with server-name and certificate validation (the default transport).
	case "http":
		host := u.Hostname()
		if !isLoopbackHost(host) {
			return nil, errors.New("plain HTTP destination refused: production requires TLS; loopback test instances only")
		}
	default:
		return nil, errors.New("destination URL scheme must be https (or http to a loopback test instance)")
	}
	if cfg.Token == nil {
		return nil, errors.New("destination machine credential provider required")
	}
	if cfg.Timeout < 5*time.Second || cfg.Timeout > 120*time.Second {
		return nil, errors.New("timeout must be 5s..120s")
	}
	transport := &http.Transport{
		// No proxy environment is honored for destination calls (§3.5).
		Proxy:                 nil,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          4,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: cfg.Timeout,
	}
	return &Client{
		cfg:  cfg,
		base: u,
		http: &http.Client{
			Transport: transport,
			// Redirects are refused (house rule, §3.5).
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return errors.New("destination redirects are refused")
			},
			Timeout: cfg.Timeout + 10*time.Second,
		},
	}, nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func destPath(suffix string) string { return "/api/plugins/kanban/bridge/v2/" + suffix }

// do executes one authenticated destination call with the shared transport
// discipline: bearer credential, no redirects, bounded response, strict decode.
func (c *Client) do(ctx context.Context, method, suffix string, body []byte) (*http.Response, []byte, error) {
	token, err := c.cfg.Token()
	if err != nil {
		return nil, nil, fmt.Errorf("destination credential: %w", err)
	}
	if token == "" {
		return nil, nil, errors.New("destination credential is empty")
	}
	var rdr io.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	}
	u := *c.base
	u.Path = destPath(suffix)
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rdr)
	if err != nil {
		return nil, nil, err
	}
	// One canonical credential spelling (§3.1).
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, destMaxResponse+1))
	_ = resp.Body.Close()
	if err != nil {
		return nil, nil, fmt.Errorf("destination read: %w", err)
	}
	if len(raw) > destMaxResponse {
		return resp, nil, errors.New("destination response exceeded the size bound")
	}
	return resp, raw, nil
}

// Capabilities fetches and verifies the authenticated capability document.
// Missing fields, an unknown protocol, false required capabilities, an
// expired retention window or a mismatched pinned instance all refuse —
// the destination contract makes these answers BINDING (§6).
func (c *Client) Capabilities(ctx context.Context) (*Capabilities, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	resp, raw, err := c.do(ctx, http.MethodGet, "capabilities", nil)
	if err != nil {
		return nil, fmt.Errorf("capability probe: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("capability probe: destination answered %d", resp.StatusCode)
	}
	var caps Capabilities
	if err := strictJSONDecode(raw, &caps); err != nil {
		return nil, fmt.Errorf("capability document: %w", err)
	}
	if caps.Protocol != DestProtocol {
		return nil, fmt.Errorf("destination protocol %q is not %s: stock and unknown destinations are refused", caps.Protocol, DestProtocol)
	}
	if caps.InstanceID == "" || caps.LedgerEpoch == "" {
		return nil, errors.New("destination capability document lacks instance_id or ledger_epoch")
	}
	if c.cfg.ExpectedInstanceID != "" && caps.InstanceID != c.cfg.ExpectedInstanceID {
		return nil, fmt.Errorf("destination instance %q does not match the pinned instance", caps.InstanceID)
	}
	rt, perr := time.Parse(time.RFC3339, caps.RetentionUntil)
	if perr != nil {
		return nil, fmt.Errorf("destination retention_until is not RFC3339: %v", perr)
	}
	caps.RetentionUntilTime = rt
	if !rt.After(time.Now()) {
		return nil, errors.New("destination retention_until is already past")
	}
	for name, val := range map[string]bool{
		"scoped_auth":          caps.ScopedAuth,
		"atomic_intent_create": caps.AtomicIntentCreate,
		"retained_lookup":      caps.RetainedLookup,
		"profile_validation":   caps.ProfileValidation,
		"revocation_fence":     caps.RevocationFence,
	} {
		if !val {
			return nil, fmt.Errorf("destination capability %s is false: refuse rather than adapt", name)
		}
	}
	return &caps, nil
}

type destCreateBody struct {
	Protocol     string         `json:"protocol"`
	InstanceID   string         `json:"instance_id"`
	Board        string         `json:"board"`
	Tenant       string         `json:"tenant"`
	Key          string         `json:"key"`
	IntentSHA256 string         `json:"intent_sha256"`
	Intent       map[string]any `json:"intent"`
}

type destCreateResp struct {
	Receipt destReceipt `json:"receipt"`
}

// destIntentObject builds the transmitted intent object for one validated
// create. completion_contract is pinned to `local-only` and not_before to
// null for this protocol version (§6); timed requests cannot be expressed on
// this wire and are refused at ingress (§F5).
func destIntentObject(a InvokeArgs) map[string]any {
	return jcsIntent{
		SourcePrincipal:    a.SourcePrincipal,
		SourceRealm:        a.SourceRealm,
		CorrelationID:      a.CorrelationID,
		Title:              a.Title,
		Body:               a.Body,
		Assignee:           a.Assignee,
		GoalMode:           a.GoalMode,
		GoalMaxTurns:       a.GoalMaxTurns,
		CompletionContract: "local-only",
	}.object()
}

// ComputeIntentSHA256 derives the RFC 8785 intent digest the destination
// protocol binds receipts to.
func ComputeIntentSHA256(a InvokeArgs) (string, error) {
	d := jcsIntent{
		SourcePrincipal:    a.SourcePrincipal,
		SourceRealm:        a.SourceRealm,
		CorrelationID:      a.CorrelationID,
		Title:              a.Title,
		Body:               a.Body,
		Assignee:           a.Assignee,
		GoalMode:           a.GoalMode,
		GoalMaxTurns:       a.GoalMaxTurns,
		CompletionContract: "local-only",
	}
	return IntentSHA256(d)
}

// Create issues one intent-bound create. It never retries. The caller drives
// the ledger transition from the classified receipt; a POST success alone is
// not creation proof (the caller re-verifies with Lookup, §F2).
func (c *Client) Create(ctx context.Context, caps *Capabilities, a InvokeArgs) (Receipt, error) {
	if a.IntentSHA256 == "" || a.DestKey == "" || caps == nil {
		return Receipt{}, errors.New("create arguments incomplete")
	}
	body, err := json.Marshal(destCreateBody{
		Protocol:     DestProtocol,
		InstanceID:   caps.InstanceID,
		Board:        a.Board,
		Tenant:       a.Tenant,
		Key:          a.DestKey,
		IntentSHA256: a.IntentSHA256,
		Intent:       destIntentObject(a),
	})
	if err != nil {
		return Receipt{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, c.callTimeout(a))
	defer cancel()
	resp, raw, err := c.do(ctx, http.MethodPost, "requests", body)
	if err != nil {
		return Receipt{Kind: ReceiptUnknown, Note: "destination transport failure"}, nil
	}
	switch {
	case resp.StatusCode == http.StatusCreated || resp.StatusCode == http.StatusOK:
		var parsed destCreateResp
		if err := strictJSONDecode(raw, &parsed); err != nil {
			return Receipt{Kind: ReceiptUnknown, Note: "unparseable destination receipt"}, nil
		}
		r := parsed.Receipt
		if r.Key != a.DestKey || r.IntentSHA256 != a.IntentSHA256 {
			return Receipt{Kind: ReceiptUnknown, Note: "destination receipt does not match this request's key or intent"}, nil
		}
		if r.InstanceID != caps.InstanceID || r.LedgerEpoch != caps.LedgerEpoch {
			return Receipt{Kind: ReceiptUnknown, Note: "destination receipt instance or epoch disagrees with the pinned capability answer"}, nil
		}
		if r.Card == nil || r.Card.ID == "" {
			return Receipt{Kind: ReceiptUnknown, Note: "destination receipt carries no card id"}, nil
		}
		kind := ReceiptCreated
		if resp.StatusCode == http.StatusOK {
			kind = ReceiptReplayed
		}
		return Receipt{Kind: kind, CardID: r.Card.ID, IntentSHA256: r.IntentSHA256,
			InstanceID: r.InstanceID, LedgerEpoch: r.LedgerEpoch}, nil
	case resp.StatusCode == http.StatusConflict:
		var parsed struct {
			Code string `json:"code"`
		}
		_ = strictJSONDecode(raw, &parsed)
		if parsed.Code == "INTENT_CONFLICT" {
			return Receipt{Kind: ReceiptConflict, Note: "destination key already bound to a different intent"}, nil
		}
		return Receipt{Kind: ReceiptUnknown, Note: "destination answered an unclassified conflict"}, nil
	case resp.StatusCode >= 400 && resp.StatusCode < 500:
		// The destination contract refuses before any effect for 4xx; the
		// caller still performs the refused-with-readback check (§F7.1).
		var parsed struct {
			Code string `json:"code"`
		}
		code := ""
		if strictJSONDecode(raw, &parsed) == nil {
			code = parsed.Code
		}
		return Receipt{Kind: ReceiptRefused, Note: boundedDetail("destination refused: "+resp.Status+" "+code, 200)}, nil
	default:
		return Receipt{Kind: ReceiptUnknown, Note: boundedDetail("destination answered "+resp.Status, 200)}, nil
	}
}

func (c *Client) callTimeout(a InvokeArgs) time.Duration {
	if a.Timeout > 0 {
		return a.Timeout
	}
	return c.cfg.Timeout
}

// LookupResult is the authorized retained lookup of one scoped key.
type LookupResult struct {
	// Found is true when the destination returned a receipt (active card or
	// tombstone). An authenticated 404 sets Found=false — authoritative
	// absence ONLY because retained_lookup binds the destination to keep the
	// receipt for the advertised retention window; it is never permission to
	// retry or re-create (§F6.4, §F7).
	Found     bool
	Tombstone bool
	Receipt   destReceipt
}

// Lookup performs the authorized readback GET for one scoped key.
func (c *Client) Lookup(ctx context.Context, caps *Capabilities, board, tenant, key string) (LookupResult, error) {
	ctx, cancel := context.WithTimeout(ctx, c.cfg.Timeout)
	defer cancel()
	resp, raw, err := c.do(ctx, http.MethodGet, "requests/"+url.PathEscape(key)+"?board="+url.QueryEscape(board)+"&tenant="+url.QueryEscape(tenant), nil)
	if err != nil {
		return LookupResult{}, fmt.Errorf("destination lookup: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK:
		var parsed struct {
			Receipt destReceipt `json:"receipt"`
		}
		if err := strictJSONDecode(raw, &parsed); err != nil {
			return LookupResult{}, fmt.Errorf("destination lookup receipt: %w", err)
		}
		if parsed.Receipt.Key != key {
			return LookupResult{}, errors.New("destination lookup returned a different key")
		}
		return LookupResult{Found: true, Tombstone: parsed.Receipt.Tombstone, Receipt: parsed.Receipt}, nil
	case http.StatusNotFound:
		return LookupResult{Found: false}, nil
	default:
		return LookupResult{}, fmt.Errorf("destination lookup answered %d", resp.StatusCode)
	}
}

// strictJSONDecode decodes one strict JSON object: UTF-8, no duplicate
// members at any depth, no trailing data, no unknown-type surprises.
func strictJSONDecode(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanValue(dec); err != nil {
		return fmt.Errorf("strict decode: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("strict decode: trailing JSON")
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	return strict.Decode(v)
}
