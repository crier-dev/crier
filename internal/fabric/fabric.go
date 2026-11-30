// Package fabric is a thin client of the Memory Fabric wire plus the
// declared-table write that stores a spawned child session's binding row.
//
// It mirrors the wire semantics proven by OPERATOR-66
// (operator, internal/fabric/fabric.go, judged PASS): a spawned agent must be
// BORN TAGGED — its dispatch identity has to reach the fabric binding table
// BEFORE the child process starts, not be guessed afterwards. This package
// ports the wire, not the operator's dispatch policy:
//
//   - `X-Fabric-Version: 1` on every request;
//   - `x-api-key` resolved from the environment variable NAMED by the
//     config (APIKeyEnv), never inlined and never logged;
//   - DuckBrain /api/fabric/v1 verb family; declare-then-write of the
//     declared table `fabric_binding`;
//   - flat {error, code} envelope; 400/403/409/422 are DETERMINISTIC
//     refusals and are never retried; 503 and SERIALIZER_LOCKED are retried
//     a bounded number of times, then degrade;
//   - no global state, no init(), no network at import time: all wiring
//     (base URL, key env var name, timeout) arrives through explicit Config
//     values passed by the caller.
package fabric

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Wire constants fixed by the committed protocol design.
const (
	// Version is the one protocol major this client speaks.
	Version = "1"

	// APIPrefix is the fabric verb family prefix.
	APIPrefix = "/api/fabric/v1"

	// BindingTable is the declared table holding child-session binding rows.
	BindingTable = "fabric_binding"

	// DefaultNamespace is the storage namespace the binding table lives in.
	DefaultNamespace = "fabric"

	// DefaultAPIKeyEnv names the environment variable holding the fabric key.
	DefaultAPIKeyEnv = "DUCKBRAIN_FABRIC_API_KEY"

	// DefaultProfile is the fabric profile a coding child runs under.
	DefaultProfile = "coding"

	// DefaultPlatform tags the producer of a dispatched identity.
	DefaultPlatform = "crier"

	// DefaultTimeout bounds one wire attempt.
	DefaultTimeout = 5 * time.Second

	// DefaultMaxAttempts is the total number of attempts per verb.
	DefaultMaxAttempts = 3

	// TagsEnv is the environment variable a tagged child is born with:
	// `MEMORY_FABRIC_TAGS=<k=v;k=v>` (sorted keys, semicolon-separated).
	TagsEnv = "MEMORY_FABRIC_TAGS"
)

// Backoff bounds for retryable failures (SERIALIZER_LOCKED / 503).
// Deliberately deterministic: the caller is a dispatch harness, and a test
// that cannot predict the retry timing is not a test.
const (
	backoffBase = 50 * time.Millisecond
	backoffCap  = 400 * time.Millisecond
)

// RetryableCodes are the envelope codes a retry can plausibly clear.
var RetryableCodes = []string{"SERIALIZER_LOCKED", "SUBSCRIBER_LIMIT"}

// refusedStatuses are deterministic refusals: retrying cannot change the answer.
var refusedStatuses = map[int]bool{400: true, 403: true, 409: true, 422: true}

var (
	namespacePattern = regexp.MustCompile(`^[a-z0-9_-]+$`)
	sessionIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@#+=,-]{0,199}$`)
	bindingColumns   = []Column{
		{"session_id", "varchar"},
		{"profile", "varchar"},
		{"platform", "varchar"},
		{"chat_id", "varchar"},
		{"thread_id", "varchar"},
		{"project", "varchar"},
		{"task_id", "varchar"},
		{"mode", "varchar"},
		{"grade", "varchar"},
		{"last_receipt_turn", "bigint"},
		{"last_activity_at", "timestamp"},
	}
)

// Config is one spawn hook's fabric wiring. All fields are explicit values
// supplied by the caller — the package has no global env coupling, no
// config-file lookup, no init(). A Config with a blank BaseURL is DISABLED:
// absent fabric settings never change dispatch behavior.
type Config struct {
	// BaseURL is the fabric HTTP surface (DuckBrain). Blank means disabled.
	BaseURL string
	// APIKeyEnv names the environment variable holding the x-api-key value.
	// It is a NAME, not a key: the value is resolved from the environment at
	// client construction and never inlined or logged.
	APIKeyEnv string
	// Namespace is the storage namespace of the binding table.
	Namespace string
	// Profile is the fabric profile a coding child runs under.
	Profile string
	// Platform tags the producer of the identity. Blank falls back to
	// DefaultPlatform (the relaying process family, not the daemon name).
	Platform string
	// Timeout bounds one wire attempt.
	Timeout time.Duration
	// MaxAttempts is the bounded retry count per verb.
	MaxAttempts int
}

// Enabled reports whether a spawn under this config should tag at all.
func (c Config) Enabled() bool { return strings.TrimSpace(c.BaseURL) != "" }

// withDefaults fills the protocol defaults without inventing any identity
// value: every defaulted field is a wire constant, not a guess.
func (c Config) withDefaults() Config {
	c.BaseURL = strings.TrimSpace(c.BaseURL)
	if c.APIKeyEnv == "" {
		c.APIKeyEnv = DefaultAPIKeyEnv
	}
	if c.Namespace == "" {
		c.Namespace = DefaultNamespace
	}
	if c.Profile == "" {
		c.Profile = DefaultProfile
	}
	if c.Timeout <= 0 {
		c.Timeout = DefaultTimeout
	}
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = DefaultMaxAttempts
	}
	return c
}

// Identity is the dispatch identity of one child session. Every field is
// RESOLVED by the delivery that spawns the child; none is inferred from the
// filesystem — cwd and workspace are not identity.
type Identity struct {
	// SessionID is the child session key and the binding row's primary key.
	SessionID string
	// Project is the resolved project id (the fabric `project` tag). Required.
	Project string
	// TaskID is the dispatch task id (the fabric `task_id` tag). Required.
	TaskID string
	// Mode is the dispatch mode tag (e.g. "live").
	Mode string
	// Platform tags the producer of the identity. Blank falls back to
	// DefaultPlatform.
	Platform string
	// Tags are extra tags the delivery wants on the child (sorted into the
	// MEMORY_FABRIC_TAGS value). They are advisory, never identity.
	Tags map[string]string
}

// Citation is the receipt-side evidence of one tagging attempt. A nil
// BindingID with a non-empty Degraded means the spawn proceeded UNTAGGED and
// says why — the honest half of the degrade law (visible, not hidden).
type Citation struct {
	SessionID string `json:"session_id,omitempty"`
	Project   string `json:"project,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	Mode      string `json:"mode,omitempty"`
	BindingID string `json:"binding_id,omitempty"`
	Outcome   string `json:"outcome,omitempty"`
	Degraded  string `json:"degraded,omitempty"`
}

// Tagged reports whether a binding row was actually written.
func (c *Citation) Tagged() bool { return c != nil && c.BindingID != "" }

// IdentityError is a fail-closed identity refusal: the spawn has no resolvable
// identity, so it must not start. It carries the field that was blank.
type IdentityError struct {
	Field   string
	Message string
}

func (e *IdentityError) Error() string {
	return fmt.Sprintf("fabric identity unresolved: %s (%s)", e.Field, e.Message)
}

// Refused is a DETERMINISTIC wire refusal (400/403/409/422). It is never retried.
type Refused struct {
	Verb   string
	Status int
	Code   string
	Reason string
}

func (e *Refused) Error() string {
	return fmt.Sprintf("%s refused by fabric: status %d code %s: %s", e.Verb, e.Status, e.Code, e.Reason)
}

// WireUnavailable is the degrade class: the fabric could not be used and the
// answer is unknown (network error, timeout, unretryable 5xx on a write,
// malformed body).
type WireUnavailable struct {
	Verb   string
	Reason string
	Status int
	Code   string
}

func (e *WireUnavailable) Error() string {
	return fmt.Sprintf("%s unavailable: %s", e.Verb, e.Reason)
}

// Column is one declared-table column (substrate vocabulary).
type Column struct {
	Name string `json:"name"`
	Type string `json:"type"`
}

// Deps are the injectable seams: no package-level globals, no hidden clock,
// no hidden sleep.
type Deps struct {
	// Env resolves the api_key_env variable. Defaults to os.Getenv.
	Env func(string) string
	// Clock is the time source for last_activity_at. Defaults to time.Now.
	Clock func() time.Time
	// Sleep is the retry wait. Defaults to time.Sleep.
	Sleep func(time.Duration)
	// Transport is the HTTP transport. Defaults to a private client (never
	// http.DefaultClient, whose connection pool is process-wide state).
	Transport http.RoundTripper
}

// Client speaks the fabric wire for one configuration. Its declare-once
// bookkeeping makes it per-dispatch state; a fresh Client per spawn is
// expected and cheap.
type Client struct {
	config  Config
	key     string
	baseURL string
	http    *http.Client
	clock   func() time.Time
	sleep   func(time.Duration)

	mu       sync.Mutex
	declared bool
}

// New builds a client. A disabled (blank-BaseURL) config IS an error here —
// the caller decides disabled-vs-enabled with Config.Enabled before
// constructing. A BaseURL that is set but unusable, or an api_key_env that
// names no present value, is also an error: a spawn that believes it tags
// children while it cannot is worse than one that degrades loudly.
func New(cfg Config, deps Deps) (*Client, error) {
	if !cfg.Enabled() {
		return nil, errors.New("fabric: config is disabled (blank base URL)")
	}
	cfg = cfg.withDefaults()

	u, err := url.Parse(cfg.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, fmt.Errorf("fabric: base_url %q is not an absolute http(s) URL", cfg.BaseURL)
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return nil, fmt.Errorf("fabric: base_url %q must not carry a query or fragment", cfg.BaseURL)
	}
	if !namespacePattern.MatchString(cfg.Namespace) {
		return nil, fmt.Errorf("fabric: namespace %q must match %s", cfg.Namespace, namespacePattern)
	}

	env := deps.Env
	if env == nil {
		env = func(string) string { return "" }
	}
	clock := deps.Clock
	if clock == nil {
		clock = time.Now
	}
	sleep := deps.Sleep
	if sleep == nil {
		sleep = time.Sleep
	}

	key := strings.TrimSpace(env(cfg.APIKeyEnv))
	if key == "" {
		return nil, fmt.Errorf("fabric: api_key_env %q is not set; the fabric key is resolved from the environment, never inlined", cfg.APIKeyEnv)
	}

	return &Client{
		config:  cfg,
		key:     key,
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		http: &http.Client{
			Timeout:   cfg.Timeout,
			Transport: deps.Transport,
		},
		clock: clock,
		sleep: sleep,
	}, nil
}

// Config returns the effective configuration (defaults applied).
func (c *Client) Config() Config { return c.config }

// ValidateIdentity is the fail-closed precondition: every identity field the
// binding row needs as a tag must be present and shape-legal. Nothing here
// consults the filesystem — cwd is not identity.
func ValidateIdentity(id Identity) error {
	if strings.TrimSpace(id.Project) == "" {
		return &IdentityError{Field: "project", Message: "blank project: cwd and agent_workspace are never inferred"}
	}
	if strings.TrimSpace(id.TaskID) == "" {
		return &IdentityError{Field: "task_id", Message: "blank task id: the dispatch identity is incomplete"}
	}
	if id.SessionID == "" {
		return &IdentityError{Field: "session_id", Message: "blank session id: the binding row has no primary key"}
	}
	if !sessionIDPattern.MatchString(id.SessionID) {
		return &IdentityError{Field: "session_id", Message: fmt.Sprintf("%q does not match the fabric session id pattern", id.SessionID)}
	}
	return nil
}

// Tag is the spawn hook's single call: declare the binding table once, write
// the binding row, answer with a citation. It returns an error ONLY for an
// unresolved identity (the caller must refuse the spawn). Every wire failure
// degrades: the caller proceeds untagged, the returned citation explains, and
// no identity is fabricated — the degraded reason is data, not a log line.
func (c *Client) Tag(ctx context.Context, id Identity) (*Citation, error) {
	if c == nil {
		return nil, nil
	}
	if err := ValidateIdentity(id); err != nil {
		return nil, err
	}

	cit := &Citation{
		SessionID: id.SessionID,
		Project:   id.Project,
		TaskID:    id.TaskID,
		Mode:      id.Mode,
	}
	outcome, err := c.WriteBinding(ctx, id)
	if err != nil {
		cit.Degraded = err.Error()
		return cit, nil
	}
	cit.BindingID = id.SessionID
	cit.Outcome = outcome
	return cit, nil
}

// WriteBinding upserts the child-session binding row and returns the server's
// outcome wording ("inserted"/"updated" — or "written" when the verb
// succeeded but the answer was shapeless).
func (c *Client) WriteBinding(ctx context.Context, id Identity) (string, error) {
	if err := c.ensureDeclaration(ctx); err != nil {
		return "", err
	}

	row := map[string]any{
		"session_id":        id.SessionID,
		"profile":           c.config.Profile,
		"platform":          platformOf(id.Platform),
		"project":           id.Project,
		"task_id":           id.TaskID,
		"mode":              id.Mode,
		"grade":             "unknown",
		"last_receipt_turn": "0",
		"last_activity_at":  c.clock().UTC().Format(time.RFC3339),
	}

	path := "/api/ns/" + c.config.Namespace + "/tables/" + BindingTable + "/" + url.PathEscape(id.SessionID)
	body, err := c.call(ctx, "binding.write", http.MethodPut, path, row, "binding:"+id.SessionID)
	if err != nil {
		return "", err
	}
	if s, ok := body["outcome"].(string); ok && s != "" {
		return s, nil
	}
	if inserted, ok := body["inserted"].(bool); ok {
		if inserted {
			return "inserted", nil
		}
		return "updated", nil
	}
	return "written", nil
}

// ensureDeclaration declares the fabric_binding table once per client. The
// fabric read path deliberately does not declare (an absent table is an
// honest "unbound"), so the WRITER has to — with the protocol's own column
// list, never a re-invented one.
func (c *Client) ensureDeclaration(ctx context.Context) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.declared {
		return nil
	}
	body := map[string]any{
		"columns": bindingColumns,
		"primary": "session_id",
	}
	path := "/api/ns/" + c.config.Namespace + "/tables/" + BindingTable + "/declare"
	if _, err := c.call(ctx, "binding.declare", http.MethodPost, path, body, ""); err != nil {
		return err
	}
	c.declared = true
	return nil
}

// platformOf tags who produced the identity: the relaying process family,
// never a daemon name. A blank platform falls back to DefaultPlatform.
func platformOf(platform string) string {
	if v := strings.TrimSpace(platform); v != "" {
		return v
	}
	return DefaultPlatform
}

// call performs one verb with the bounded retry/degrade classification.
func (c *Client) call(ctx context.Context, verb, method, path string, payload any, idempotencyKey string) (map[string]any, error) {
	var rawBody []byte
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return nil, &WireUnavailable{Verb: verb, Reason: "encode request: " + err.Error()}
		}
		rawBody = encoded
	}

	var last error
	for attempt := 1; attempt <= c.config.MaxAttempts; attempt++ {
		result, retry, err := c.attempt(ctx, verb, method, path, rawBody, idempotencyKey)
		if err == nil {
			return result, nil
		}
		last = err
		if !retry || attempt == c.config.MaxAttempts {
			break
		}
		wait := backoffBase << (attempt - 1)
		if wait > backoffCap {
			wait = backoffCap
		}
		c.sleep(wait)
	}
	return nil, last
}

// attempt runs one wire attempt and classifies the answer.
func (c *Client) attempt(ctx context.Context, verb, method, path string, payload []byte, idempotencyKey string) (map[string]any, bool, error) {
	var reader io.Reader
	if payload != nil {
		reader = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return nil, false, &WireUnavailable{Verb: verb, Reason: "build request: " + err.Error()}
	}
	req.Header.Set("X-Fabric-Version", Version)
	req.Header.Set("x-api-key", c.key)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, true, &WireUnavailable{Verb: verb, Reason: redact(err)}
	}
	defer func() { _ = resp.Body.Close() }()

	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if readErr != nil {
		return nil, true, &WireUnavailable{Verb: verb, Reason: "read body: " + readErr.Error()}
	}
	decoded, decodeOK := decodeObject(raw)
	code, reason := envelope(decoded)

	status := resp.StatusCode
	if status >= 200 && status < 300 {
		if !decodeOK {
			return nil, true, &WireUnavailable{Verb: verb, Reason: fmt.Sprintf("status %d with a non-object body", status)}
		}
		return decoded, false, nil
	}

	if status == http.StatusServiceUnavailable || RetryableCode(code) {
		return nil, true, &WireUnavailable{Verb: verb, Reason: fmt.Sprintf("status %d code %s: %s", status, code, reason), Status: status, Code: code}
	}
	if refusedStatuses[status] {
		return nil, false, &Refused{Verb: verb, Status: status, Code: code, Reason: reason}
	}
	return nil, false, &WireUnavailable{Verb: verb, Reason: fmt.Sprintf("status %d code %s: %s", status, code, reason), Status: status, Code: code}
}

// RetryableCode reports whether an envelope code is on the retry list.
func RetryableCode(code string) bool {
	for _, known := range RetryableCodes {
		if code == known {
			return true
		}
	}
	return false
}

// decodeObject accepts only a JSON object; anything else is "unknown answer".
func decodeObject(raw []byte) (map[string]any, bool) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var out map[string]any
	if err := dec.Decode(&out); err != nil || out == nil {
		return nil, false
	}
	return out, true
}

// envelope pulls the protocol's flat {error, code} pair out of a body.
func envelope(body map[string]any) (code, reason string) {
	if body == nil {
		return "", ""
	}
	if v, ok := body["code"].(string); ok {
		code = v
	}
	switch v := body["error"].(type) {
	case string:
		reason = v
	case map[string]any:
		if msg, ok := v["message"].(string); ok {
			reason = msg
		}
		if c, ok := v["code"].(string); ok && code == "" {
			code = c
		}
	}
	if v, ok := body["reason"].(string); ok && reason == "" {
		reason = v
	}
	if reason == "" {
		reason = "no error detail in the body"
	}
	return code, reason
}

// redact keeps the key out of any error text that reaches a receipt. The
// header value never appears in Go's wire error text, but the budget is still
// capped so a chatty middleware cannot grow the degraded reason without
// bound. The api key itself is never included in any error string.
func redact(err error) string {
	msg := err.Error()
	if len(msg) > 240 {
		msg = msg[:240]
	}
	return msg
}

// TagsValue renders the child's born tags as the documented `k=v;k=value`,
// keys sorted so the same identity always produces the same string. The
// identity fields are always present; Mode is added by the delivery that
// resolved it; extra tags are advisory and never override the identity keys.
func TagsValue(id Identity) string {
	tags := map[string]string{
		"project": id.Project,
		"task":    id.TaskID,
		"session": id.SessionID,
	}
	if id.Mode != "" {
		tags["mode"] = id.Mode
	}
	for k, v := range id.Tags {
		if _, reserved := tags[k]; !reserved && strings.TrimSpace(k) != "" {
			tags[k] = v
		}
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+tags[k])
	}
	return strings.Join(parts, ";")
}
