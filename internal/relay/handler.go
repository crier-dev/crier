package relay

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"

	"github.com/crier-dev/crier/internal/httperr"
	"github.com/crier-dev/crier/internal/metrics"
	"github.com/crier-dev/crier/internal/middleware"
	"github.com/crier-dev/crier/internal/namespace"
	"github.com/crier-dev/crier/internal/ratelimit"
	"github.com/crier-dev/crier/internal/tracing"
	"go.opentelemetry.io/otel/attribute"
)

// relayEventsTotal counts accepted relay publishes (DF-CRIER-142): one Inc
// per publish the handler accepts (202), rejections are not deliveries.
var relayEventsTotal = metrics.Default.NewCounter("crier_relay_events_total",
	"Relay events accepted and fanned out to subscribers (POST /relay/publish accepts).")

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// Default: allow all origins. Override with SetWSCheckOrigin.
	CheckOrigin: func(r *http.Request) bool { return true },
}

// pongWait bounds how long a relay subscriber may stay silent (QA-CRIER-35):
// the silence clock is started at subscribe and reset by every pong the read
// pump processes, while a liveness watchdog forces the read pump out when the
// clock runs out. A half-open subscriber — laptop asleep, NAT entry dropped, no
// TCP FIN ever sent — otherwise never unblocks ReadMessage, and its
// subscription, goroutine and 64-slot event buffer leak forever.
//
// The watchdog, not a kernel read deadline, owns the bound (QA-CRIER-43). A
// read deadline that expires while the read pump is descheduled permanently
// poisons a gorilla connection: the pongs sitting in the socket buffer can
// never be read afterwards, so a peer that answered every ping was reaped
// under host load. A watchdog can grant one short grace window and let the
// resumed pump drain those pongs before it forces the timeout.
// Default 60s, mirroring the mesh keepalive cadence (30s ping, deadline = 2×).
// SetPongWait scales both for tests.
const defaultPongWait = 60 * time.Second

// SetPongWait overrides the relay's subscriber silence bound. A zero or
// negative value restores the default, so a bad config can never disable the
// bound outright.
func (r *Relay) SetPongWait(d time.Duration) {
	if d <= 0 {
		d = defaultPongWait
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pongWait = d
}

// PongWait reports the current subscriber silence bound.
func (r *Relay) PongWait() time.Duration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if r.pongWait <= 0 {
		return defaultPongWait
	}
	return r.pongWait
}

// SetWSCheckOrigin replaces the WebSocket upgrader's CheckOrigin for relay subscriptions.
func SetWSCheckOrigin(fn func(r *http.Request) bool) {
	upgrader.CheckOrigin = fn
}

// publishRequest is the JSON body for POST /relay/publish.
type publishRequest struct {
	Topic string          `json:"topic"`
	Event json.RawMessage `json:"event"`
	// Namespace names the realm this publish belongs to (CR-FEAT-029).
	// It is NOT read from the body: the realm must be known before the body is
	// decoded so the rate limiter can apply the realm's own cap, so it is sent
	// in the X-Crier-Namespace header. A body member is refused explicitly
	// below rather than silently ignored — the DF-CRIER-180 doctrine that a
	// value the server does not honor must be an error, never a no-op.
	Namespace string `json:"namespace,omitempty"`
}

// topicsResponse is the JSON body for GET /relay/topics.
type topicsResponse struct {
	Topics []TopicInfo `json:"topics"`
}

// resolveRelayNamespace settles the realm a relay request acts in — from the
// X-Crier-Namespace header, and (for subscribe) the `namespace` query
// parameter — and enforces that realm's auth posture. Returns the canonical
// name, or writes the refusal and returns false.
//
// An undeclared name is refused (400 UNKNOWN_NAMESPACE) — never mapped back to
// the default realm, which would silently route a caller's events somewhere it
// did not name. When both spellings are present they must agree: the realm is
// never chosen by precedence between two disagreeing sources.
func (r *Relay) resolveRelayNamespace(w http.ResponseWriter, req *http.Request) (string, bool) {
	header := strings.TrimSpace(req.Header.Get(namespace.HeaderNamespace))
	query := strings.TrimSpace(req.URL.Query().Get("namespace"))
	if header != "" && query != "" && namespace.Canonical(header) != namespace.Canonical(query) {
		httperr.WriteJSONError(w, http.StatusBadRequest, "namespace disagrees between the X-Crier-Namespace header and the namespace query parameter")
		return "", false
	}
	declared := header
	if declared == "" {
		declared = query
	}
	// A declared realm this server does not serve is refused outright; the
	// default realm (nothing declared) is checked for its own auth posture
	// because an operator can declare policy for it.
	if declared != "" {
		if _, ok := r.namespaces.Lookup(declared); !ok {
			httperr.WriteJSONError(w, http.StatusBadRequest, "UNKNOWN_NAMESPACE")
			return "", false
		}
	}
	if err := r.namespaces.CheckAuth(declared, req.Header.Get(namespace.HeaderNamespaceToken)); err != nil {
		httperr.WriteJSONError(w, http.StatusUnauthorized, "NAMESPACE_UNAUTHORIZED")
		return "", false
	}
	return namespace.Canonical(declared), true
}

// HandlePublish accepts {"topic": "...", "event": {...}} and fans out to subscribers.
// Returns 202 on success, 401 when X-Agent-ID is missing (rate limiting enabled),
// 429 when rate limited.
//
// Every outcome is logged with the request's correlation id (DF-CRIER-141):
// an accepted publish at info (topic, envelope id, sender, request id), a
// rejection at warn with the reason. The event body is never logged.
func (r *Relay) HandlePublish(w http.ResponseWriter, req *http.Request) {
	rid := middleware.RequestIDFromContext(req.Context())
	agentID := req.Header.Get("X-Agent-ID")

	// Realm scope (CR-FEAT-029): settled from the header BEFORE the body is
	// read, so the rate limiter below can apply THIS realm's cap and the
	// per-realm counter key. An unconfigured deployment declares nothing, so
	// this resolves to the default realm and changes nothing.
	nsName, nsOK := r.resolveRelayNamespace(w, req)
	if !nsOK {
		return
	}

	// Rate limiting: check before parsing body to avoid wasted work.
	if r.RateLimiter != nil {
		if agentID == "" {
			slog.Warn("relay: publish rejected", "reason", "missing X-Agent-ID header",
				"request_id", rid)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "X-Agent-ID header required for rate-limited publish"})
			return
		}
		if !r.CheckRateLimitIn(nsName, agentID) {
			// The refusal carries the backoff instruction (CR-FEAT-035): a
			// 429 without Retry-After tells the caller nothing it did not
			// already know, and a client that has to guess either retries
			// immediately (wasting both sides' work) or backs off far more
			// than it needed to. The body is unchanged, and the wait is the
			// REALM-SCOPED one (CR-FEAT-029): the same counter key and the
			// same cap the refusal above used, so a realm whose own limit
			// refused the publish is told when THAT budget frees.
			retryAfterS := ratelimit.HeaderSeconds(r.RateLimitRetryAfterIn(nsName, agentID))
			slog.Warn("relay: publish rejected", "reason", "rate limit exceeded",
				"sender", agentID, "namespace", namespace.Display(nsName), "retry_after_s", retryAfterS, "request_id", rid)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterS))
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "rate limit exceeded"})
			return
		}
	}

	// The rejection bodies are JSON: net/http's Error helper would hard-code
	// "text/plain; charset=utf-8" over any Content-Type set here, which is
	// exactly what these four sites used to answer (DF-CRIER-212).
	r.mu.RLock()
	authorizer := r.publishAuthorizer
	r.mu.RUnlock()
	// Preserve the exact wire bytes for the existing opt-in body signature check.
	// TeeReader captures decoder read-ahead as well; MultiReader restores the
	// consumed prefix plus the remaining body without re-encoding the JSON.
	var consumed bytes.Buffer
	var input io.Reader = req.Body
	if authorizer != nil {
		input = io.TeeReader(req.Body, &consumed)
	}
	var body publishRequest
	if err := json.NewDecoder(input).Decode(&body); err != nil {
		slog.Warn("relay: publish rejected", "reason", "invalid json",
			"sender", agentID, "request_id", rid)
		httperr.WriteJSONError(w, http.StatusBadRequest, "invalid json")
		return
	}
	// The realm is a header (and, for subscribe, a query parameter) — never a
	// body member, because the rate limiter above must know the realm before
	// the body is read. A body member is refused rather than ignored so a
	// caller cannot believe it scoped a publish it did not scope.
	if body.Namespace != "" {
		slog.Warn("relay: publish rejected", "reason", "namespace in body",
			"sender", agentID, "request_id", rid)
		httperr.WriteJSONError(w, http.StatusBadRequest, "namespace must be sent in the X-Crier-Namespace header, not in the body")
		return
	}
	if body.Topic == "" {
		slog.Warn("relay: publish rejected", "reason", "topic is required",
			"sender", agentID, "request_id", rid)
		httperr.WriteJSONError(w, http.StatusBadRequest, "topic is required")
		return
	}
	if len(body.Event) == 0 {
		slog.Warn("relay: publish rejected", "reason", "event is required",
			"topic", body.Topic, "sender", agentID, "request_id", rid)
		httperr.WriteJSONError(w, http.StatusBadRequest, "event is required")
		return
	}

	// Validate before write-through: an invalid topic must never create evidence.
	if err := validateTopic(body.Topic); err != nil {
		httperr.WriteJSONError(w, http.StatusBadRequest, err.Error())
		return
	}
	verified := false
	ctx, span := tracing.Start(req.Context(), "relay.publish", attribute.String("crier.topic", body.Topic))
	defer span.End()
	req = req.WithContext(ctx)
	if authorizer != nil {
		original := req.Body
		req.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(consumed.Bytes()), original), original}
		var allowed bool
		verified, allowed = authorizer(w, req, body.Topic)
		if !allowed {
			return
		}
	}
	r.mu.RLock()
	observer := r.publishObserver
	r.mu.RUnlock()
	if observer != nil {
		if err := observer(nsName, agentID, body.Topic, body.Event, verified); err != nil {
			slog.Error("relay: publish observation failed", "topic", body.Topic,
				"sender", agentID, "request_id", rid, "error", err)
			httperr.WriteJSONError(w, http.StatusInternalServerError, "publish evidence could not be retained")
			return
		}
	}
	if err := r.PublishIn(nsName, body.Topic, body.Event); err != nil {
		slog.Warn("relay: publish rejected", "reason", err.Error(),
			"topic", body.Topic, "sender", agentID, "request_id", rid)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	slog.Info("relay: publish accepted",
		"topic", body.Topic,
		"namespace", namespace.Display(nsName),
		"message_id", eventID(body.Event),
		"sender", agentID,
		"bytes", len(body.Event),
		"request_id", rid,
	)
	relayEventsTotal.Inc()
	w.WriteHeader(http.StatusAccepted)
}

// eventID extracts a best-effort envelope id from a published event body: the
// conventional "message_id" or "id" field when the event is a JSON object,
// empty otherwise. Publish itself carries no id on the wire, so the log line
// reports whichever identifier the event already advertises.
func eventID(event json.RawMessage) string {
	if len(event) == 0 {
		return ""
	}
	var probe struct {
		MessageID string `json:"message_id"`
		ID        string `json:"id"`
	}
	if err := json.Unmarshal(event, &probe); err != nil {
		return ""
	}
	if probe.MessageID != "" {
		return probe.MessageID
	}
	return probe.ID
}

// HandleSubscribe upgrades to WebSocket and streams events for the path topic.
// The path accepts a literal topic name or a wildcard subscription pattern
// ("*" = exactly one segment, ">" = one or more trailing segments in final
// position). The pattern is validated before the upgrade, so an invalid
// subscription is refused with HTTP 400 and never holds a socket.
//
// Each event is written as one text frame carrying the topic envelope produced
// by Relay.Publish — {"topic":"<literal published topic>","event":<event>} — so
// a wildcard subscriber knows which topic matched. The frame bytes are written
// verbatim; the event is never re-encoded here.
//
// The subscribe/unsubscribe lifecycle is logged (DF-CRIER-141): connect at
// info, disconnect at debug, both carrying the topic pattern, the subscriber's
// X-Agent-ID when the client sent one, and the request id.
func (r *Relay) HandleSubscribe(w http.ResponseWriter, req *http.Request) {
	topic := mux.Vars(req)["topic"]
	rid := middleware.RequestIDFromContext(req.Context())
	subscriber := req.Header.Get("X-Agent-ID")
	// The rejection body is JSON, so it is written with httperr rather than
	// net/http's Error helper, which would label it
	// "text/plain; charset=utf-8" (DF-CRIER-212).
	pattern, err := parseSubscriptionPattern(topic)
	if err != nil {
		slog.Warn("relay: subscribe rejected", "reason", "invalid topic",
			"topic", topic, "agent_id", subscriber, "request_id", rid)
		httperr.WriteJSONError(w, http.StatusBadRequest, "invalid topic")
		return
	}
	if !websocket.IsWebSocketUpgrade(req) {
		httperr.WriteJSON(w, http.StatusBadRequest, map[string]string{
			"error": "websocket upgrade required",
		})
		return
	}

	// Realm scope (CR-FEAT-029): a subscriber declares its realm with the
	// X-Crier-Namespace header or the `namespace` query parameter (the
	// parameter exists because a browser WebSocket cannot set headers). Both
	// are validated BEFORE the upgrade, so a rejected subscription never holds
	// a socket.
	nsName, nsOK := r.resolveRelayNamespace(w, req)
	if !nsOK {
		return
	}
	ctx, span := tracing.Start(req.Context(), "relay.subscribe", attribute.String("crier.topic", topic))
	defer span.End()
	req = req.WithContext(ctx)

	conn, err := upgrader.Upgrade(w, req, nil)
	if err != nil {
		// Upgrade already wrote an error response when possible.
		slog.Debug("relay: subscribe upgrade failed", "topic", topic,
			"agent_id", subscriber, "error", err, "request_id", rid)
		return
	}
	defer conn.Close()

	events, unsub := r.subscribePattern(nsName, topic, pattern)
	defer func() {
		unsub()
		slog.Debug("relay: subscriber disconnected", "topic", topic,
			"agent_id", subscriber, "request_id", rid)
	}()

	slog.Info("relay: subscriber connected", "topic", topic,
		"namespace", namespace.Display(nsName),
		"agent_id", subscriber, "request_id", rid)

	// Liveness bound (QA-CRIER-35): the read pump blocks with NO kernel read
	// deadline, so a pong that arrives while the pump is descheduled is still
	// readable the moment it runs. The ping pump below owns a separate silence
	// clock (reset inside the pong handler), grants one short grace window to a
	// connection that has already answered, and only then forces the read pump
	// out. Without a bound a half-open subscriber (goroutine + 64-slot event
	// channel) would stay in r.subs forever and subscriber counts would drift.
	// Mirrors the mesh socket's bounded-read posture (internal/mesh
	// auth/keepalive): a peer that says nothing is eventually refused, not
	// parked forever.
	pongWait := r.PongWait()
	pingPeriod := pongWait / 2
	subscribedAt := time.Now()
	liveness := newKeepaliveCounters(subscribedAt)
	conn.SetPongHandler(func(string) error {
		// Record the pong and its arrival in the reaper's clock domain. The
		// pong handler must not arm a kernel deadline: a gorilla read timeout
		// is permanent, so the pump would never get to read the next pong.
		liveness.observePong(time.Now())
		return nil
	})

	// Detect client disconnect via read pump.
	//
	// The pump is also the reaper: whatever ends it is the reason this
	// subscription is unregistered, so the reason and the liveness counters in
	// force are recorded (QA-CRIER-43). A subscriber that vanished while
	// answering every ping then has an explanation on the record instead of a
	// bare count moving to zero.
	done := make(chan struct{})
	go func() {
		defer close(done)
		var cause error
		defer func() {
			rec := KeepaliveReap{
				Topic:     topic,
				AgentID:   subscriber,
				Namespace: namespace.Display(nsName),
				Reason:    classifyReapReason(cause),
				Detail:    reapDetail(cause),
				PongWait:  pongWait,
				PingsSent: liveness.pingsSent.Load(),
				PongsSeen: liveness.pongsSeen.Load(),
				Lifetime:  time.Since(subscribedAt),
				At:        time.Now(),
			}
			r.recordReap(rec)
			// A silence reap on a peer that had been receiving pings is the
			// shape only a descheduled read pump produces, so it is logged at
			// warn with the counters; a peer that simply hung up is routine at
			// debug. Either way the reason is on the record — never swallowed.
			level := slog.LevelDebug
			if rec.Reason == ReapSilence && rec.PingsSent > 0 {
				level = slog.LevelWarn
			}
			slog.Log(context.Background(), level, "relay: subscriber reaped",
				"reason", string(rec.Reason), "topic", topic,
				"agent_id", subscriber, "detail", rec.Detail,
				"pong_wait", rec.PongWait, "pings_sent", rec.PingsSent,
				"pongs_seen", rec.PongsSeen, "lived", rec.Lifetime,
				"request_id", rid)
		}()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				cause = err
				return
			}
		}
	}()

	// Ping pump and silence watchdog (QA-CRIER-35, QA-CRIER-43): one ping per
	// pingPeriod on its own goroutine — it must not share the read pump's loop,
	// or the ticker would only be consulted between reads and a silent client
	// would never be pinged at all. The same tick drives the silence bound in
	// the reaper's clock domain rather than through a kernel read deadline: a
	// descheduled read pump resumes normally and drains pongs that arrived
	// while it was away, and only then can the watchdog force the timeout.
	// WriteControl is the one write gorilla documents as safe to call
	// concurrently with the event frames written below.
	//
	// The watchdog grants exactly one extra pingPeriod to a connection that
	// has already ponged, so host scheduling jitter cannot reap a peer that is
	// answering; a connection that has never ponged gets no grace and is
	// reaped at the first silence deadline (TestSubscribeSilentSubscriberReaped).
	// A peer that pongs once and then stops still spends its one grace and is
	// reaped on the next tick.
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		var grace silenceGrace
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := conn.WriteControl(websocket.PingMessage, nil,
					time.Now().Add(10*time.Second)); err != nil {
					forceReadTimeout(conn)
					return
				}
				liveness.pingsSent.Add(1)
				pongs := liveness.pongsSeen.Load()
				if grace.shouldReap(pongs, liveness.silentFor(time.Now()), pongWait) {
					forceReadTimeout(conn)
					return
				}
			}
		}
	}()

	for {
		select {
		case <-done:
			return
		case frame, ok := <-events:
			if !ok {
				return
			}
			// The frame already names the published topic and carries the event:
			// it goes on the wire exactly as Publish built it.
			if err := conn.WriteMessage(websocket.TextMessage, frame); err != nil {
				return
			}
		}
	}
}

// HandleTopics returns active topics with subscriber counts.
func (r *Relay) HandleTopics(w http.ResponseWriter, req *http.Request) {
	topics := r.Topics()
	if topics == nil {
		topics = []TopicInfo{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(topicsResponse{Topics: topics})
}
