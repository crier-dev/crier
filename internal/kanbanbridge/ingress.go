package kanbanbridge

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/crier-dev/crier/internal/httperr"
	"github.com/crier-dev/crier/internal/middleware"
	"github.com/crier-dev/crier/internal/ratelimit"
	"github.com/crier-dev/crier/internal/registry"
)

// Stable refusal codes (specs/CRIER-HERMES-REMOTE-HTTP-V2.md §7.1; the v1
// reply vocabulary is retained unchanged).
const (
	CodeInvalidRequest     = "KANBAN_INVALID_REQUEST"
	CodeUnsupportedVersion = "KANBAN_UNSUPPORTED_VERSION"
	CodeUnauthenticated    = "KANBAN_UNAUTHENTICATED"
	CodeNotAuthorized      = "KANBAN_NOT_AUTHORIZED"
	CodeKeyConflict        = "KANBAN_KEY_CONFLICT"
	CodeInProgress         = "KANBAN_IN_PROGRESS"
	CodeRateLimited        = "KANBAN_RATE_LIMITED"
	CodeUnavailable        = "KANBAN_UNAVAILABLE"
	CodeUnknownOutcome     = "KANBAN_UNKNOWN_OUTCOME"
)

// ReplyVersion is the wire version of both success and structured failure
// replies.
const ReplyVersion = "crier.kanban.create.reply.v2"

// destKeyPrefix scopes the destination key to this adapter and protocol
// version; the full key is "<prefix><scope digest>" (§F1.2: the destination
// key is derived from the full scope digest, never the caller key alone).
const destKeyPrefix = "crier2-"

// BridgeConfig carries the validated boot-time collaborators. Nothing here is
// derived from request data.
type BridgeConfig struct {
	Policy *Policy
	Ledger *Ledger
	Client *Client
	Audit  Auditor
	// MaxConcurrency bounds in-flight invocations globally (1..8).
	MaxConcurrency int
	Timeout        time.Duration
}

// Bridge serves POST /kanban/v2/cards. It authenticates the Crier agent
// server-side (body-bound proof against the registry), authorizes only an
// explicit administrator grant from trusted principal + source realm to an
// explicit board + tenant, and executes the destination create through the
// ledger-guarded state machine over the crier-kanban-http/2 protocol. A
// stock destination is refused at boot (§2.4, §6; parent ruling 2026-12-25).
type Bridge struct {
	registry *registry.Handler
	store    registry.Store
	cfg      BridgeConfig
	caps     *Capabilities // verified once at boot; instance/epoch pinned for readback checks
	rate     *ratelimit.Window
	sem      chan struct{}
}

func NewBridge(cfg BridgeConfig, registryHandler *registry.Handler, store registry.Store) (*Bridge, error) {
	if cfg.Policy == nil || cfg.Ledger == nil || cfg.Client == nil || cfg.Audit == nil {
		return nil, errors.New("bridge collaborators required")
	}
	if cfg.MaxConcurrency < 1 || cfg.MaxConcurrency > 8 {
		cfg.MaxConcurrency = 2
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = cfg.Client.cfg.Timeout
	}
	// Destination gate: the capability probe is binding and the boot fails
	// closed when the destination is not a compliant crier-kanban-http/2
	// implementation (stock refused; missing/false capabilities refused).
	// No destination call or card effect can happen on a bridge whose boot
	// verification failed, because composition refuses to register the route.
	caps, err := cfg.Client.Capabilities(context.Background())
	if err != nil {
		return nil, fmt.Errorf("destination capability gate: %w", err)
	}
	return &Bridge{
		registry: registryHandler,
		store:    store,
		cfg:      cfg,
		caps:     caps,
		rate:     ratelimit.NewWindow(time.Minute),
		sem:      make(chan struct{}, cfg.MaxConcurrency),
	}, nil
}

func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

func logAuditFailure(err error) {
	slog.Error("kanbanbridge audit write failed", "error", err)
}

// InstanceID returns the pinned destination instance (operator evidence).
func (b *Bridge) InstanceID() string { return b.caps.InstanceID }

// ServeHTTP implements the ordered ingress: bound the body, verify the
// body-bound proof, parse strictly, match the verified identity, authorize the
// explicit grant, reserve durably, re-verify identity and grant under the
// reservation, record invoking before any external effect, invoke over
// crier-kanban-http/2, re-verify by authorized retained lookup, and only then
// commit or park. Every refusal is structured and audited. A transport
// acknowledgment is never represented as card creation: `created` follows an
// exact invariant-matching receipt+card readback only (§F2).
func (b *Bridge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		httperr.WriteJSONError(w, http.StatusMethodNotAllowed, "POST /kanban/v2/cards is the only method on this path")
		return
	}
	ctx := r.Context()
	reqID := middleware.RequestIDFromContext(r.Context())
	if reqID == "" {
		reqID = fallbackRequestID()
	}
	select {
	case b.sem <- struct{}{}:
		defer func() { <-b.sem }()
	case <-ctx.Done():
		return
	}

	// 1. Bound the entire request before anything reads it.
	if r.ContentLength > maxRequest {
		b.refuse(w, r, reqID, nil, CodeInvalidRequest, http.StatusBadRequest)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequest)

	// 2. Server-side identity: mandatory body-bound proof. The verifier's own
	// error body is discarded; the refusal contract below is uniform.
	rec := &recorder{}
	va, verr := b.registry.VerifyBodyBoundAgent(rec, r)
	if verr != nil {
		b.refuse(w, r, reqID, nil, CodeUnauthenticated, http.StatusUnauthorized)
		return
	}

	// 3. Read the restored body and parse it strictly.
	raw, err := io.ReadAll(r.Body)
	if err != nil || len(raw) > maxRequest {
		b.refuse(w, r, reqID, nil, CodeInvalidRequest, http.StatusBadRequest)
		return
	}
	req, perr := Parse(raw)
	if perr != nil {
		code := CodeInvalidRequest
		if strings.Contains(perr.Error(), "unsupported version") {
			code = CodeUnsupportedVersion
		}
		b.refuse(w, r, reqID, nil, code, http.StatusBadRequest)
		return
	}

	// 4. The claimed identity must be the verified identity, in the verified
	// realm ("default" is the wire spelling of the empty realm).
	realm := canonicalRealm(req.SourceNamespace)
	if req.Sender != va.ID {
		b.refuse(w, r, reqID, &refusalContext{agent: va.ID, realm: va.Namespace}, CodeUnauthenticated, http.StatusUnauthorized)
		return
	}
	if realm != va.Namespace {
		b.refuse(w, r, reqID, &refusalContext{agent: va.ID, realm: va.Namespace}, CodeNotAuthorized, http.StatusForbidden)
		return
	}
	creq := req
	creq.SourceNamespace = realm
	rc := &refusalContext{agent: va.ID, realm: realm, req: &creq}

	// 5. Explicit administrator grant: exact tuple, assignee, mode, ceiling.
	grant := b.cfg.Policy.GrantFor(va.ID, realm, creq.Destination.Board, creq.Destination.Tenant)
	if grant == nil {
		b.refuse(w, r, reqID, rc, CodeNotAuthorized, http.StatusForbidden)
		return
	}
	if err := Authorize(Identity{Agent: va.ID, Realm: realm, BodyBound: true}, creq, []Grant{*grant}); err != nil {
		b.refuse(w, r, reqID, rc, CodeNotAuthorized, http.StatusForbidden)
		return
	}

	// 6. Quotas: per-grant rate and outstanding bounds (0 = unlimited).
	if grant.Quota.PerMinute > 0 && !b.rate.Allow(va.ID+"\x00"+realm+"\x00"+creq.Destination.Board+"\x00"+creq.Destination.Tenant, grant.Quota.PerMinute, time.Minute) {
		b.refuse(w, r, reqID, rc, CodeRateLimited, http.StatusTooManyRequests)
		return
	}
	if grant.Quota.MaxOutstanding > 0 {
		n, err := b.cfg.Ledger.Outstanding(ctx, va.ID, realm, creq.Destination.Board)
		if err != nil {
			b.refuse(w, r, reqID, rc, CodeUnavailable, http.StatusServiceUnavailable)
			return
		}
		if n >= grant.Quota.MaxOutstanding {
			b.refuse(w, r, reqID, rc, CodeRateLimited, http.StatusTooManyRequests)
			return
		}
	}

	// 7. Board quarantine.
	if q, _, err := b.cfg.Ledger.Quarantined(ctx, creq.Destination.Board); err != nil || q {
		b.refuse(w, r, reqID, rc, CodeUnavailable, http.StatusServiceUnavailable)
		return
	}

	// 8. Reserve durably before anything else.
	id := Identity{Agent: va.ID, Realm: realm, BodyBound: true}
	scope := ScopeDigest(id, creq)
	intent := IntentDigest(creq)
	destKey := destKeyPrefix + scope
	res, won, err := b.cfg.Ledger.Reserve(ctx, ReserveInput{Scope: scope, Intent: intent, Agent: va.ID, Realm: realm, Board: creq.Destination.Board, DestKey: destKey})
	if err != nil {
		if errors.Is(err, ErrConflict) {
			b.refuse(w, r, reqID, rc, CodeKeyConflict, http.StatusConflict)
			return
		}
		b.refuse(w, r, reqID, rc, CodeUnavailable, http.StatusServiceUnavailable)
		return
	}
	if !won {
		b.replyExisting(w, r, reqID, rc, res)
		return
	}

	// 9. Under the reservation, immediately before the create: re-verify the
	// registry snapshot and the grant (revocation, re-registration, outage).
	agent, gerr := b.store.Get(va.ID)
	if gerr != nil {
		b.releaseAndRefuse(ctx, w, r, reqID, rc, scope, intent, gerr, CodeUnauthenticated, http.StatusUnauthorized)
		return
	}
	if agent.Namespace != va.Namespace || !bytes.Equal([]byte(agent.PublicKey), va.PublicKey) {
		b.releaseAndRefuse(ctx, w, r, reqID, rc, scope, intent, errors.New("registry snapshot changed"), CodeUnauthenticated, http.StatusUnauthorized)
		return
	}
	if b.cfg.Policy.GrantFor(va.ID, realm, creq.Destination.Board, creq.Destination.Tenant) == nil {
		b.releaseAndRefuse(ctx, w, r, reqID, rc, scope, intent, errors.New("grant revoked"), CodeNotAuthorized, http.StatusForbidden)
		return
	}

	// 10. Build the transmitted intent. The destination protocol requires a
	// positive bounded budget even when goal mode is off (§6): a null wire
	// budget maps to the grant's operator-configured ceiling. The mapping is
	// deterministic, so a replay derives the same digest, and a grant change
	// that moves the ceiling surfaces as a destination INTENT_CONFLICT —
	// an uncertain outcome, never a silent second card.
	turns := grant.MaxGoalTurns
	goalMode := creq.Goal != nil && *creq.Goal
	if goalMode && creq.GoalMaxTurns != nil {
		turns = *creq.GoalMaxTurns
	}
	iargs := InvokeArgs{
		Board:           creq.Destination.Board,
		Tenant:          creq.Destination.Tenant,
		DestKey:         destKey,
		SourcePrincipal: va.ID,
		SourceRealm:     realm,
		CorrelationID:   creq.CorrelationID,
		Title:           creq.Title,
		Body:            creq.Body,
		Assignee:        creq.Assignee,
		GoalMode:        goalMode,
		GoalMaxTurns:    turns,
		Timeout:         b.cfg.Timeout,
	}
	sha, serr := ComputeIntentSHA256(iargs)
	if serr != nil {
		b.releaseAndRefuse(ctx, w, r, reqID, rc, scope, intent, serr, CodeUnavailable, http.StatusServiceUnavailable)
		return
	}
	iargs.IntentSHA256 = sha

	// 11. Record invoking durably BEFORE the external call.
	if err := b.cfg.Ledger.Invoking(ctx, scope, intent, AttemptFingerprint(iargs)); err != nil {
		b.releaseAndRefuse(ctx, w, r, reqID, rc, scope, intent, err, CodeUnavailable, http.StatusServiceUnavailable)
		return
	}

	// 12. Audit the allow and fsync it BEFORE the side effect; failure parks
	// the attempt as unknown and fails the request closed.
	allowErr := b.cfg.Audit.Record(AuditEvent{
		RequestID: reqID, Decision: "allow", Code: CodeInProgress,
		Agent: va.ID, Realm: realm, Board: creq.Destination.Board, Tenant: creq.Destination.Tenant,
		PolicyRevision: b.cfg.Policy.Revision, KeyDigest: AuditDigest("key", creq.Key),
		CorrelationDigest: AuditDigest("correlation", creq.CorrelationID), ScopeDigest: scope,
		State: StateInvoking, Detail: "destination crier-kanban-http/2 instance " + b.caps.InstanceID + " (capabilities verified at boot)",
	})
	if allowErr != nil {
		_ = b.cfg.Ledger.MarkUnknown(ctx, scope, intent, "audit durability failure before invocation")
		b.auditRefuse(reqID, va.ID, realm, creq, CodeUnavailable, "audit write failed before invocation")
		b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "card creation is unavailable", &creq)
		return
	}

	// 13. Invoke and reconcile by authorized retained lookup.
	receipt, ierr := b.cfg.Client.Create(ctx, b.caps, iargs)
	if ierr != nil {
		_ = b.cfg.Ledger.MarkUnknown(ctx, scope, intent, "invocation setup failed")
		b.auditOutcome(reqID, va.ID, realm, creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", &creq)
		return
	}
	b.finish(ctx, w, r, reqID, rc, finishState{
		scope: scope, intent: intent, destKey: destKey, receipt: receipt, iargs: iargs,
		pinnedInstanceID: b.caps.InstanceID, pinnedEpoch: b.caps.LedgerEpoch,
		creq: &creq, agent: va.ID, realm: realm,
	})
}

type finishState struct {
	scope, intent, destKey string
	receipt                Receipt
	iargs                  InvokeArgs
	pinnedInstanceID       string
	pinnedEpoch            string
	creq                   *Request
	agent, realm           string
}

// finish classifies the invocation receipt against an authorized retained
// lookup and drives the ledger to committed, refused, or unknown. Readback
// rows are never echoed: only the verified card id leaves the process. The
// POST transport result alone is never proof of creation (§F2.4).
func (b *Bridge) finish(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, rc *refusalContext, st finishState) {
	lookup, lerr := b.cfg.Client.Lookup(ctx, b.caps, st.iargs.Board, st.iargs.Tenant, st.destKey)
	if lerr != nil {
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, "readback lookup failed")
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", st.creq)
		return
	}

	switch st.receipt.Kind {
	case ReceiptRefused:
		// Provably zero side effect requires an authorized negative lookup:
		// no retained receipt (active card or tombstone) for the key. A 404
		// without the retained-lookup binding, or any positive answer, is
		// unknown — never a retry (§F7.1).
		if !lookup.Found {
			_ = b.cfg.Ledger.MarkRefused(ctx, st.scope, st.intent, st.receipt.Note)
			b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateRefused, CodeUnavailable, "")
			b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "the destination refused the create", st.creq)
			return
		}
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, "destination refused but a retained receipt exists for the key")
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", st.creq)
		return
	case ReceiptConflict:
		// The destination bound this key to a different intent while this
		// adapter believed the scope unclaimed. Terminal for automation.
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, "destination answered INTENT_CONFLICT")
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", st.creq)
		return
	case ReceiptUnknown:
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, st.receipt.Note)
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", st.creq)
		return
	}

	// Created or replayed: the receipt must now be confirmed by the
	// authorized retained lookup — receipt binding, intent digest, instance,
	// epoch and full card invariants (§F2).
	card, ok, why := verifyReceipt(lookup, st)
	if !ok {
		if why == quarantineReason {
			_ = b.cfg.Ledger.QuarantineBoard(ctx, st.iargs.Board, why)
		}
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, why)
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnavailable, why)
		b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "the destination is quarantined pending operator review", st.creq)
		return
	}
	reply := successReply(*st.creq, card.ID)
	rawReply, _ := jsonMarshal(reply)
	if err := b.cfg.Ledger.Commit(ctx, st.scope, st.intent, card.ID, rawReply); err != nil {
		_ = b.cfg.Ledger.MarkUnknown(ctx, st.scope, st.intent, "commit failed after verified readback")
		b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateUnknown, CodeUnknownOutcome, "")
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "the create attempt could not be classified; do not retry", st.creq)
		return
	}
	b.auditOutcome(reqID, st.agent, st.realm, *st.creq, StateCommitted, "", card.ID)
	httperr.WriteJSON(w, http.StatusCreated, reply)
}

const quarantineReason = "readback verification failed"

// verifyReceipt checks the retained lookup against the attempt: tombstones,
// intent digests, instance/epoch pins and full card invariants. It returns
// the verified card only when every invariant holds.
func verifyReceipt(lookup LookupResult, st finishState) (*destCard, bool, string) {
	if !lookup.Found {
		return nil, false, "no retained receipt for the invoked key"
	}
	if lookup.Tombstone {
		return nil, false, "retained receipt is a tombstone, not an active card"
	}
	rc := lookup.Receipt
	if rc.IntentSHA256 != st.iargs.IntentSHA256 {
		return nil, false, "retained receipt binds a different intent digest"
	}
	if rc.InstanceID != st.pinnedInstanceID || rc.LedgerEpoch != st.pinnedEpoch {
		// A post-restore epoch change fences every old attempt: the outcome
		// stays unknown and the board quarantines for operator review (§F7).
		return nil, false, "retained receipt instance or epoch disagrees with the pinned destination"
	}
	if rc.Card == nil || rc.Card.ID == "" {
		return nil, false, "retained receipt carries no card id"
	}
	if st.receipt.CardID != "" && rc.Card.ID != st.receipt.CardID {
		return nil, false, "reported card id disagrees with readback"
	}
	if !CardMatches(rc.Card, st.iargs) {
		return nil, false, "readback mismatch"
	}
	return rc.Card, true, ""
}

// CardMatches compares the full invariant set of the destination card against
// the transmitted intent — idempotency key, title, body, assignee, tenant,
// goal fields, workspace pin and completion contract — ignoring mutable
// dispatcher state (status/claim/timestamps), §F2.2.
func CardMatches(c *destCard, a InvokeArgs) bool {
	if c == nil {
		return false
	}
	if c.IdempotencyKey != a.DestKey || c.Title != a.Title || c.Body != a.Body ||
		c.Assignee != a.Assignee || c.Tenant != a.Tenant {
		return false
	}
	if c.GoalMode == nil || *c.GoalMode != a.GoalMode {
		return false
	}
	if c.GoalMaxTurns == nil || *c.GoalMaxTurns != a.GoalMaxTurns {
		return false
	}
	if c.WorkspaceKind != "scratch" {
		return false
	}
	if c.CompletionContract == nil || *c.CompletionContract != "local-only" {
		return false
	}
	return true
}

// replyExisting answers a request whose scope already carries a reservation.
func (b *Bridge) replyExisting(w http.ResponseWriter, r *http.Request, reqID string, rc *refusalContext, res Reservation) {
	creq := rc.request()
	switch res.State {
	case StateCommitted:
		b.auditOutcome(reqID, rc.agent, rc.realm, creq, StateCommitted, "", res.CardID)
		var reply successReplyShape
		if jsonUnmarshal([]byte(res.Reply), &reply) == nil {
			httperr.WriteJSON(w, http.StatusCreated, reply)
			return
		}
		// Stored reply unreadable: never re-execute; fail closed.
		b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "stored reply unavailable", &creq)
	case StateReserved, StateInvoking:
		b.auditRefuse(reqID, rc.agent, rc.realm, creq, CodeInProgress, "")
		b.writeRefusal(w, CodeInProgress, http.StatusConflict, "an identical request is already in progress", &creq)
	case StateUnknown:
		b.auditRefuse(reqID, rc.agent, rc.realm, creq, CodeUnknownOutcome, res.OutcomeNote)
		b.writeRefusal(w, CodeUnknownOutcome, http.StatusServiceUnavailable, "a prior attempt is unresolved; do not retry", &creq)
	case StateRefused:
		b.auditRefuse(reqID, rc.agent, rc.realm, creq, CodeUnavailable, res.OutcomeNote)
		b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "a prior attempt was refused by the destination", &creq)
	default:
		b.auditRefuse(reqID, rc.agent, rc.realm, creq, CodeUnavailable, "unknown reservation state")
		b.writeRefusal(w, CodeUnavailable, http.StatusServiceUnavailable, "card creation is unavailable", &creq)
	}
}

// releaseAndRefuse removes a provably side-effect-free reservation (invoking
// was never recorded) and answers with the given refusal.
func (b *Bridge) releaseAndRefuse(ctx context.Context, w http.ResponseWriter, r *http.Request, reqID string, rc *refusalContext, scope, intent string, cause error, code string, status int) {
	_ = b.cfg.Ledger.ReleaseReserved(ctx, scope, intent)
	b.auditRefuse(reqID, rc.agent, rc.realm, rc.request(), code, safeDetail(cause))
	b.writeRefusal(w, code, status, refusalMessage(code), rc.req)
}

func (b *Bridge) refuse(w http.ResponseWriter, r *http.Request, reqID string, rc *refusalContext, code string, status int) {
	agent, realm := "", ""
	var creq Request
	var echo *Request
	if rc != nil {
		agent, realm = rc.agent, rc.realm
		creq = rc.request()
		echo = rc.req
	}
	b.auditRefuse(reqID, agent, realm, creq, code, "")
	b.writeRefusal(w, code, status, refusalMessage(code), echo)
}

type refusalContext struct {
	agent, realm string
	req          *Request
}

// request returns the parsed request when available; pre-parse refusals have
// nothing to echo and must not dereference nil.
func (rc *refusalContext) request() Request {
	if rc == nil || rc.req == nil {
		return Request{}
	}
	return *rc.req
}

func (b *Bridge) auditRefuse(reqID, agent, realm string, creq Request, code, detail string) {
	b.audit(AuditEvent{
		RequestID: reqID, Decision: "refuse", Code: code,
		Agent: agent, Realm: realm, Board: creq.Destination.Board, Tenant: creq.Destination.Tenant,
		PolicyRevision: b.policyRevision(), KeyDigest: auditKeyDigest(creq),
		CorrelationDigest: auditCorrelationDigest(creq), Detail: boundedDetail(detail, 200),
	})
}

func (b *Bridge) auditOutcome(reqID, agent, realm string, creq Request, state, code, cardID string) {
	b.audit(AuditEvent{
		RequestID: reqID, Decision: "outcome", Code: code,
		Agent: agent, Realm: realm, Board: creq.Destination.Board, Tenant: creq.Destination.Tenant,
		PolicyRevision: b.policyRevision(), KeyDigest: auditKeyDigest(creq),
		CorrelationDigest: auditCorrelationDigest(creq), State: state, CardID: cardID,
	})
}

func (b *Bridge) audit(e AuditEvent) {
	if err := b.cfg.Audit.Record(e); err != nil {
		// Refusal/outcome audit failures are observability failures: they must
		// not change the response (the allow path is separately fail-closed).
		logAuditFailure(err)
	}
}

func (b *Bridge) policyRevision() int {
	if b.cfg.Policy == nil {
		return 0
	}
	return b.cfg.Policy.Revision
}

func auditKeyDigest(creq Request) string {
	if creq.Key == "" {
		return ""
	}
	return AuditDigest("key", creq.Key)
}

func auditCorrelationDigest(creq Request) string {
	if creq.CorrelationID == "" {
		return ""
	}
	return AuditDigest("correlation", creq.CorrelationID)
}

// canonicalRealm maps the wire spelling of the default realm to its canonical
// empty value. Everything internal compares canonical values.
func canonicalRealm(sourceNamespace string) string {
	if sourceNamespace == "default" {
		return ""
	}
	return sourceNamespace
}

type successReplyShape struct {
	Version       string      `json:"version"`
	CorrelationID string      `json:"correlation_id"`
	Key           string      `json:"key"`
	Status        string      `json:"status"`
	Destination   Destination `json:"destination"`
	CardID        string      `json:"card_id"`
}

type refusalShape struct {
	Version       string `json:"version"`
	Status        string `json:"status"` // rejected | in_progress | unknown
	Code          string `json:"code"`
	Message       string `json:"message"`
	Key           string `json:"key,omitempty"`
	CorrelationID string `json:"correlation_id,omitempty"`
}

func successReply(creq Request, cardID string) successReplyShape {
	return successReplyShape{
		Version: ReplyVersion, CorrelationID: creq.CorrelationID, Key: creq.Key,
		Status: "created", Destination: creq.Destination, CardID: cardID,
	}
}

func refusalMessage(code string) string {
	switch code {
	case CodeInvalidRequest:
		return "the request did not satisfy the wire contract"
	case CodeUnsupportedVersion:
		return "the requested protocol version is not supported"
	case CodeUnauthenticated:
		return "the request lacks a valid body-bound identity proof"
	case CodeNotAuthorized:
		return "no administrator grant authorizes this request"
	case CodeKeyConflict:
		return "this key was already used with different content"
	case CodeInProgress:
		return "card creation is already in progress for this key"
	case CodeRateLimited:
		return "the request exceeded its configured quota"
	case CodeUnavailable:
		return "card creation is unavailable"
	case CodeUnknownOutcome:
		return "the create attempt could not be classified; do not retry"
	}
	return "the request was refused"
}

// writeRefusal emits the structured failure. key/correlation are echoed only
// after strict validation proved them safe (bounded grammar, no attacker
// bytes); malformed or unauthenticated requests omit them.
func (b *Bridge) writeRefusal(w http.ResponseWriter, code string, status int, message string, creq *Request) {
	body := refusalShape{Version: ReplyVersion, Status: refusalStatus(code), Code: code, Message: message}
	if creq != nil {
		body.Key = creq.Key
		body.CorrelationID = creq.CorrelationID
	}
	httperr.WriteJSON(w, status, body)
}

func refusalStatus(code string) string {
	switch code {
	case CodeInProgress:
		return "in_progress"
	case CodeUnknownOutcome:
		return "unknown"
	}
	return "rejected"
}

func safeDetail(err error) string {
	if err == nil {
		return ""
	}
	return boundedDetail(err.Error(), 200)
}

func fallbackRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("kb-%d", time.Now().UnixNano())
	}
	return "kb-" + hex.EncodeToString(b[:])
}

// recorder buffers a collaborator's response writes so the ingress can discard
// them and emit its own uniform refusal.
type recorder struct {
	header http.Header
	status int
	buf    bytes.Buffer
}

func (r *recorder) Header() http.Header {
	if r.header == nil {
		r.header = make(http.Header)
	}
	return r.header
}

func (r *recorder) Write(p []byte) (int, error) { return r.buf.Write(p) }
func (r *recorder) WriteHeader(status int)      { r.status = status }
