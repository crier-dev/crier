package mcp

// Spec/tool coverage guard for the crier-mcp surface (INT-MUSTER-006).
//
// DESIGN DECISION (ratified by the foreman, tick 398): the spec operations with
// no bridge tool are DELIBERATE EXCLUSIONS, not drift. crier-mcp is the CURATED
// agent-messaging surface — registry + inboxes + mesh peers, plus the composite
// bridge verbs (send_message / get_messages / ask_agent / mesh_request) that own
// the transport detail a harness should not see. Raw relay topics, federation
// peers, server operational endpoints (/health, /version, /status) and the
// agent-owned self-configuration PATCH are REST-only by that decision; the
// exclusion set below is where that decision is written down and enforced, and
// the one-line justification per entry is the reason a future reader needs.
//
// The relationship is MANY-TO-MANY, not one tool per operation: 23 tools
// exercise 17 covered spec operations, 48 operations are explicitly excluded,
// and several tools share an operation (deliver_message and send_message both
// deliver to the durable inbox; retrieve_inbox and get_messages both retrieve it;
// get_messages and ack_messages both ack it; courier_unread_summary and
// courier_unread_list both read one member's unread state). This guard
// therefore checks the ACCOUNTING in all four drift directions rather than
// equality of names.
//
// STRICT EQUALITY (every tool name == an operationId) was the premise the first
// attempt at this row started from, and it was measured RED at HEAD — the tool
// vocabulary and the REST vocabulary do not overlap by design. It was rejected:
// renaming 13 tools, or adding 8 operationIds to the spec, is new runtime
// behavior out of this row's scope. What replaces it is the accountability
// below: a tool cannot be added, removed or renamed, and a spec operation cannot
// be added, renamed or removed, without this table being updated in the same
// commit — and every exclusion carries its reason.

import (
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/crier-dev/crier/internal/registry"
	"gopkg.in/yaml.v3"
)

// toolCoverage maps each MCP tool name to the docs/openapi.yaml operationId(s)
// its handler actually exercises, verified against the bridge code path — via
// the store abstraction for registry/inbox tools (RemoteStore maps it to the
// matching REST call) and via an explicit HTTP/WebSocket client for the mesh
// ones. A tool with no entry here is drift: assertion (a) names it.
//
// mesh_request is the one entry mapped by TRANSPORT rather than a one-to-one
// REST call, and that is recorded deliberately: the tool does not itself call
// GET /mesh/connect/{agentID} — it carries application-level REQUEST/RESPONSE
// frames (target/method/path/body) over the peer WebSocket connection the bridge
// opens on CRIER_MESH_URL, and the server route that operation describes is
// exactly the one being dialed (cmd/server/main.go registers
// /mesh/connect/{agentID}; the bridge dials its configured URL verbatim). The
// spec documents that operation only as the 101 upgrade, so this is the closest
// honest mapping; excluding it instead would claim the live mesh lane has no MCP
// surface at all, which is false. What is NOT claimed here is that the tool
// exposes the raw connect handshake.
var toolCoverage = map[string][]string{
	"register_agent":   {"registryRegisterAgent"},
	"list_agents":      {"registryListAgents"},
	"get_agent":        {"registryGetAgent"},
	"unregister_agent": {"registryUnregisterAgent"},
	"deliver_message":  {"inboxDeliver"},
	"send_message":     {"inboxDeliver"},
	// The brief for this row mapped ask_agent to inboxDeliver+inboxRetrieve;
	// the code disagrees and the code wins: handleAskAgent delivers the
	// question, polls its own inbox (store.Retrieve) AND acks every batch it
	// reads before matching the reply (messaging.go, best-effort Ack). Three
	// operations, not two.
	"ask_agent":      {"inboxDeliver", "inboxRetrieve", "inboxAck"},
	"retrieve_inbox": {"inboxRetrieve"},
	"get_messages":   {"inboxRetrieve", "inboxAck"},
	"ack_messages":   {"inboxAck"},
	"inbox_stats":    {"inboxStats"},
	"mesh_peers":     {"meshListPeers"},
	"mesh_request":   {"meshConnect"},
	// CR-CHAT-033 — the dagger control tools. Each one addresses exactly one
	// of crier's own /dagger operations (the dagger surface the SERVER calls
	// is not part of this spec), so the mapping is one tool to one
	// operationId rather than the shared-operation shape above.
	"create_run": {"daggerCreateRun"},
	"run_status": {"daggerRunStatus"},
	"cancel_run": {"daggerCancelRun"},
	"resume_run": {"daggerResumeRun"},
	"rewind_run": {"daggerRewindRun"},
	"run_skill":  {"daggerRunSkill"},
	// CRIER-MCP-NUDGE — the nudge surface. Both tools read the same
	// member-scoped unread state the REST read routes serve; the summary adds
	// the agent-inbox queue depth (the same number inboxStats answers), and
	// the list is the bounded body form of unreadMessages.
	"courier_unread_summary": {"inboxStats", "unreadMessages"},
	"courier_unread_list":    {"unreadMessages"},
	// No REST counterpart at all: classified in toolsWithNoSpecOperation
	// below, with the reason the empty mapping is correct.
	"harness_list":  {},
	"harness_probe": {},
}

// toolsWithNoSpecOperation is the ALTERNATIVE classification for a tool that has
// no REST counterpart at all, with the reason. Assertion (e) requires every
// toolCoverage entry that maps to nothing to appear here, so an empty mapping
// is a recorded decision rather than an unclassified hole.
//
// These are the harness tools carried over from CRIER-HARNESS §4.4: they
// introspect adapters that live in the bridge's own process (harness.Registry
// over the configured binaries), so there is no crier REST operation for them
// to exercise. The harness surface is deliberately read-only: delivery is an
// ingress action, and no tool here can start a turn.
var toolsWithNoSpecOperation = map[string]string{
	"harness_list":  "CRIER-HARNESS §4.4 read-only adapter census: probes the adapters registered in THIS process (binaries + flags), which no crier REST route serves; it never delivers and never starts a session.",
	"harness_probe": "CRIER-HARNESS §4.4 read-only adapter probe: same process-local surface as harness_list, one adapter at a time; no delivery verb exists by design.",
}

// excludedOperations is the ratified exclusion set: every spec operation crier-mcp
// deliberately does NOT expose as a tool, with the reason. Assertion (d) requires
// an operation to appear either as a toolCoverage value or here, so a NEW spec
// operation fails this guard until someone classifies it — which is the point.
//
// Each justification is grounded in the repo (the operation's own summary/tag
// description in docs/openapi.yaml, or the bridge's own comments), never invented.
var excludedOperations = map[string]string{
	"harnessConsumerCensus": "GET /harness/consumer-census — repository-owned operator/configuration census; crier-mcp exposes delivery and session tools, not administrative harness registry inspection.",
	"setSessionState":       "POST /sessions/{id}/state (DF-CRIER-446): internal/session lifecycle; RemoteStore has no session calls, so no MCP bridge tool can execute this operation.",
	"listPrincipals":        "DF-CRIER-315 permissions-management read: same operator admin gate as mintPrincipal; bridge holds the message token, not an admin credential.",
	"listBindings":          "DF-CRIER-315 permissions-management read: same operator admin gate as mintPrincipal; bridge holds the message token, not an admin credential.",
	"listGrants":            "DF-CRIER-315 permissions-management read: same operator admin gate as mintPrincipal; bridge holds the message token, not an admin credential.",
	"getAgentClass":         "DF-CRIER-315 permissions-management read: same operator admin gate as mintPrincipal; bridge holds the message token, not an admin credential.",
	"trustCreateAnchor":     "Verifier-local signing-trust REST surface; no remote TrustStore or MCP management verb (DF-CRIER-362).",
	"trustListAnchors":      "Verifier-local signing-trust REST surface; no remote TrustStore or MCP management verb (DF-CRIER-362).",
	"trustCreateDelegation": "Verifier-local signing-trust REST surface; no remote TrustStore or MCP management verb (DF-CRIER-362).",
	"trustListDelegations":  "Verifier-local signing-trust REST surface; no remote TrustStore or MCP management verb (DF-CRIER-362).",
	"trustVerifyChain":      "Verifier-local signing-trust REST surface; no remote TrustStore or MCP management verb (DF-CRIER-362).",

	// CR-CHAT-007 phase 1 — the permission MANAGEMENT surfaces. Every write is
	// gated on the deployment's CR_PERMISSIONS_ADMIN_TOKEN (a second,
	// constant-time-checked secret distinct from CR_AUTH_TOKEN) precisely
	// because these verbs decide who may reach whom; an MCP bridge identity
	// holding the shared message token must never be able to mint principals,
	// bindings or grants. Operator-only; reclassify if the bridge ever grows
	// an admin-credential surface.
	"mintPrincipal":             "POST /principals — \"Mint a principal\" (CR-CHAT-007): admin-token-gated; a bridge identity holds the message token, not the admin token, so a tool would always be refused 403 MANAGEMENT_FORBIDDEN.",
	"createBinding":             "POST /bindings — \"Record a binding\" (CR-CHAT-007): admin-token-gated; same rationale as mintPrincipal.",
	"createGrant":               "POST /grants — \"Create a grant\" (CR-CHAT-007): admin-token-gated; same rationale as mintPrincipal.",
	"revokeGrant":               "POST /grants/{grantid}/revoke — \"Tombstone a grant\" (CR-CHAT-007): admin-token-gated; same rationale as mintPrincipal.",
	"tagVocabulary":             "GET /tags — the reader-facing tag vocabulary (CRIER-TAGS §2.3). Its counts are PERMISSION-SCOPED to the sessions the calling identity may read, and the MCP bridge holds one shared message token, so a tool would answer a different question than the route does. The agent-facing category summary is CRIER-MCP-NUDGE's `courier_unread_summary`, which reclassifies this entry when it lands.",
	"ingressPushMessage":        "POST /ingress/messages — \"Push a message to a session, a new session, or an agent inbox\" (CRIER-INGRESS-1, CRIER-INGRESS §2). An ingress push is an OPERATOR/CALLER action that can CREATE a session and join members on the caller's behalf, and its three destinations are chosen by a `mode` the bridge does not hold: the bridge's transport addresses one agent's inbox by agent id (RemoteStore.Deliver) and has no session call at all, so a tool could only ever exercise the already-mapped inboxDeliver path while claiming the other two. Excluded rather than mapped: a bridge tool would either be a second inbox-delivery spelling or a session-creating verb served by internal/session state RemoteStore does not extend. Reclassify when the bridge grows session support AND an operator credential that may create rooms.",
	"markRead":                  "POST /sessions/{id}/reads — records a member's OWN read receipt (CRIER-READS §2). The bridge holds one shared message token and no member identity, so a tool would mark read on behalf of nobody in particular; marking on behalf of another member needs session.read_state.write_all, which a shared bridge identity does not hold.",
	"readState":                 "GET /sessions/{id}/reads — who has read what (CRIER-READS §3.1). Rows are permission-scoped per caller (a caller without session.read_state.all sees only its own row); a bridge tool would answer a question about the CALLER, which it does not know. The agent-facing unread count is CRIER-MCP-NUDGE's courier_unread_summary, which reclassifies this entry when it lands.",
	"unreadMessages":            "GET /sessions/{id}/reads/unread — one member's unread list (CRIER-READS §3.1). Same caller-identity reason as readState: the route answers per member identity, and the MCP bridge has none; CRIER-MCP-NUDGE adds the bounded agent-facing form (courier_unread_list).",
	"healthCheck":               "GET /health — server liveness probe (spec tag \"health\": \"Server liveness, build identity and effective runtime posture\"); an operator/load-balancer surface, not an agent-messaging verb.",
	"buildVersion":              "GET /version — \"Build identity of the running server\" (same identity `crier -version` prints and the startup log carries); an operator/CLI concern, not an agent-messaging verb.",
	"runtimeStatus":             "GET /status — \"Effective runtime posture (auth, guard, registry backend, build identity)\"; operator-only and deliberately NOT auth-exempt, so it is not something a bridge identity should fetch on a tool call.",
	"relayPublish":              "POST /relay/publish — \"Publish an event to a topic\": fire-and-forget topic fan-out (a publish to an empty topic is dropped by design), addressed to subscribers rather than to an agent's durable inbox.",
	"relaySubscribe":            "GET /relay/subscribe/{topic} — \"Subscribe to a topic or wildcard pattern via WebSocket\": a streaming client surface; the bridge already owns its WebSocket transport and exposes the content lane through the inbox tools.",
	"relayListTopics":           "GET /relay/topics — \"List active topics\" with subscriber counts; relay operational census, not an agent-messaging verb.",
	"fedListPeers":              "GET /fed/peers — \"List federation peers (local relay first, then linked relays with their agents)\" (CR-FEAT-006); cross-relay topology for operators, and each link is fetched live from that relay's own GET /agents.",
	"federationCreatePeer":      "POST /fed/peers — \"Pin a federation peer instance (operator only)\" (DF-CRIER-363): operator-credential-gated peer lifecycle, and the record lives in the server's fsync'd peer store; a bridge identity holds the message token, not the operator credential, so a tool would always be refused 403 FED_OPERATOR_REQUIRED. Same rationale as federationPatchPeer.",
	"federationPatchPeer":       "PATCH /fed/peers/{id} — \"Update a pinned federation peer's state, direction or label (operator only)\" (DF-CRIER-363): operator-credential-gated peer lifecycle, and the record lives in the server's fsync'd peer store; a bridge identity holds the message token, not the operator credential, so a tool would always be refused 403 FED_OPERATOR_REQUIRED.",
	"federationHandshakeStart":  "POST /fed/handshake/start — \"Open a mutual instance handshake\" (DF-CRIER-363): instance-identity key proof against an operator-pinned peer, operator-gated, with process-local single-use challenges; it authenticates RELAYS, not agents, so it is not an agent-messaging verb for the bridge.",
	"federationHandshakeFinish": "POST /fed/handshake/finish — \"Close a mutual instance handshake and link the peer\" (DF-CRIER-363): consumes the pending challenge the server itself minted, so the bridge's RemoteStore (no challenge state) could not execute it; operator-gated instance identity, not an agent-messaging verb.",
	"a2aAgentCard":              "GET /.well-known/agent-card.json — \"Serve one agent's A2A Agent Card (discovery)\" (INT-A2A-002): an A2A protocol surface, gated behind CR_A2A_ENABLED AND a per-agent opt-in, whose body is the A2A AgentCard projection rather than a crier message. crier-mcp is a crier-native MCP bridge — it addresses agents by crier id and knows nothing of A2A discovery, so a tool would be a second protocol's discovery surface inside a crier bridge. Excluded rather than mapped; reclassify if the bridge ever speaks A2A.",
	"a2aJSONRPC":                "POST /a2a — \"A2A JSON-RPC 2.0 binding\" (INT-A2A-003/004/005): a second protocol's single POST endpoint (JSON-RPC dispatch over SendMessage/the task lifecycle/push config), gated behind CR_A2A_ENABLED AND a per-agent opt-in. The bridge's own tools exercise crier's delivery path directly (inboxDeliver and friends), which is what these A2A methods translate INTO — a bridge tool here would duplicate that path behind a foreign envelope. Excluded; reclassify if the bridge ever speaks A2A.",
	"registryUpdateAgent":       "PATCH /agents/{id} — \"Partially update an agent's registration (self-configuration directive, spec §7)\", requiring the per-agent ed25519 signature headers; the crier-mcp bridge has no tool for it yet, so it is uncovered — not an agent-messaging verb; reclassify when the bridge grows a tool for it.",
	// CR-CHAT-034 — the delivery-wait surface. The deliver-and-wait verb
	// BLOCKS an HTTP request for up to 120 s and the wait state is held in
	// the server's own registry; the bridge's stdio tool call has no
	// long-poll budget of its own and RemoteStore exposes no wait lookup, so
	// a client-side imitation (deliver, then poll /dagger/waits/{key}) would
	// be a second, undocumented delivery path — the exact thing the wait's
	// journaled idempotency exists to prevent. Excluded, not mapped:
	// reclassify when the bridge grows a long-poll transport.
	"daggerDeliverAndWait": "POST /dagger/wait — \"Deliver to an agent and wait, bounded\" (CR-CHAT-034): the call parks up to timeout_seconds until the agent acks or replies, and its idempotency is journaled server-side; a stdio tool call cannot hold the budget and a client-side deliver+poll imitation would bypass the journal. Reclassify when the bridge grows a long-poll transport.",
	"daggerResolveWait":    "POST /dagger/waits/{key}/resolve — \"Record a reply on a wait\" (CR-CHAT-034): the replying AGENT's endpoint over the server's own wait registry; the bridge's RemoteStore exposes no wait surface, so a tool would have nothing to call. Reclassify with the wait tools.",
	"daggerWaitStatus":     "GET /dagger/waits/{key} — \"Read a wait's state without joining it\" (CR-CHAT-034): reads the server's in-process wait registry, which the bridge's transport does not expose. Reclassify with the wait tools.",

	// CR-FEAT-025 — the ownership surfaces. Both are operator/holder verbs on a
	// specific inbox, and neither is reachable through the bridge's store today:
	// crier-mcp runs on a RemoteStore, which implements neither the Transferrer
	// nor the DeadLetterStore capability (the relay's OWN handler is what answers
	// them), so a tool would have nothing to call. That is why they are
	// EXCLUDED rather than mapped — and why the exclusion names the missing
	// capability instead of merely saying \"no tool yet\": reclassify these when
	// RemoteStore grows the capability and the bridge grows the tool.
	"inboxTransfer":    "POST /agents/{id}/inbox/transfer — \"Transfer (reassign) messages from one inbox to another\": an operator rebalance of a stuck lease, signed by the current HOLDER whose inbox is being drained; RemoteStore does not implement Transferrer, so no bridge tool could execute it.",
	"inboxDeadLetters": "GET /agents/{id}/inbox/dead-letters — \"List messages that expired unacknowledged in this inbox\": a forensics/retrieval surface for the agent whose consumer stopped consuming (and for an operator holding the relay token); RemoteStore does not implement DeadLetterStore, so no bridge tool could execute it.",
	// CR-FEAT-026 — capability-routed delivery. Excluded because the SELECTION
	// is the relay's, not the bridge's, and the bridge cannot reproduce it: the
	// round-robin cursor and the derived-liveness ranking live in the relay
	// process (registry/capability.go), so a client-side imitation (list the
	// holders, pick one, deliver by id) would be a different, non-documented
	// rotation rather than this operation. The bridge's deliver tools address
	// one agent id by construction (RemoteStore.Deliver(id, entry)).
	"capabilityDeliver": "POST /capabilities/{capability}/inbox — \"Deliver a message to a capability (round-robin over its live holders)\": the holder choice is made BY THE RELAY (per-capability cursor + derived liveness), a stateful rule the bridge cannot reproduce from list_agents without inventing a second, undocumented rotation; reclassify when the bridge grows a tool that delegates the selection to the server rather than imitating it.",
	// CR-FEAT-029 — the realm/posture surface. Same shape as runtimeStatus:
	// operator-facing policy reporting, and unreachable from the bridge's
	// transport, so a tool would have nothing to call.
	"listNamespaces": "GET /namespaces — \"List the namespace (realm) policies this server enforces\" (CR-FEAT-029, specs/NAMESPACES.md), with a live per-realm agent census: an operator posture surface like GET /status, not an agent-messaging verb — and the bridge runs on a RemoteStore, which exposes no realm call, so a tool could not execute it. Reclassify if the bridge ever grows one.",
	// CR-CHAT-019 — the session API. Excluded because the bridge runs on a
	// RemoteStore, which the session surface does not extend: there is no
	// session call on the bridge's transport (the session store lives in
	// internal/session, served by cmd/server's HTTP routes), so a tool would
	// have nothing to call. Reclassify as a group when the bridge or
	// RemoteStore grows session support.
	"kanbanCreateCard":        "POST /kanban/v2/cards — \"Create a card on an authorized Hermes kanban board (opt-in bridge)\" (specs/CRIER-HERMES-REMOTE-HTTP-V2.md): the operation demands a fresh BODY-BOUND registered-agent signature (X-Agent-ID/X-Agent-Ts/X-Agent-Sig/X-Agent-Body-SHA256 over the exact bytes) plus an operator policy grant and a compliant crier-kanban-http/2 destination, and the MCP bridge holds only the message bearer token and cannot produce body-bound agent proofs, while card creation spawns real destination work — so it stays an authenticated server-side surface with no MCP tool. Reclassify only if the bridge grows agent-signing support.",
	"listSessions":            "GET /sessions — \"List chat sessions (a view over the session objects)\" (CR-CHAT-019): the session API is served by internal/session, which the crier-mcp bridge's RemoteStore does not extend, so no bridge tool could execute it. Reclassify when the bridge grows session support.",
	"createSession":           "POST /sessions — \"Create a chat session (room)\" (CR-CHAT-019): same transport gap as listSessions — RemoteStore exposes no session call. Reclassify when the bridge grows session support.",
	"readSessionTranscript":   "GET /sessions/{id}/messages — \"Read the ordered cross-agent transcript of a session\" (CR-CHAT-019): the bridge's per-agent inbox tools read one agent's durable inbox; the cross-agent transcript is served by internal/session, which RemoteStore does not extend. Reclassify when the bridge grows session support.",
	"postSessionMessage":      "POST /sessions/{id}/messages — \"Send a message into a session (fan-out to its participants)\" (CR-CHAT-019): the fan-out resolves the membership and issues one durable-inbox delivery per participant; RemoteStore exposes no session call, so a bridge tool could not reproduce the route (a client-side loop would be a different, undocumented path). Reclassify when the bridge grows session support.",
	"listSessionParticipants": "GET /sessions/{id}/participants — \"List a session's participants\" (CR-CHAT-019): membership of a session lives in internal/session, which RemoteStore does not extend. Reclassify when the bridge grows session support.",
	"addSessionParticipant":   "POST /sessions/{id}/participants — \"Add a participant to a session\" (CR-CHAT-019): same transport gap as listSessionParticipants. Reclassify when the bridge grows session support.",
	"compileSessionMessages":  "POST /sessions/{id}/compile — \"Compile (merge) messages into ONE cited context bundle\" (CR-CHAT-028): the merge resolves sources across sessions and fans the result out through the session membership, all of it served by internal/session, which the crier-mcp bridge's RemoteStore does not extend, so no bridge tool could execute it. Reclassify when the bridge grows session support.",
	"expandCompiledMessage":   "GET /sessions/{id}/messages/{mid}/expand — \"Resolve a compiled message's citations back to their originals\" (CR-CHAT-028): the resolution reads a compiled message out of a session transcript and re-resolves each part against its source session, again internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	// CR-CHAT-017 — the thread navigability surface. All four reads live in
	// internal/session (thread tree, timeline, summary, search) which
	// RemoteStore does not expose, so the bridge has no tool for them.
	"readThreadWithDepth": "GET /sessions/{id}/threads/{thread_id} — \"Read a thread with depth collapse\" (CR-CHAT-017): the thread tree is internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"readThreadTimeline":  "GET /sessions/{id}/threads/{thread_id}/timeline — \"Read a thread's branch timeline\" (CR-CHAT-017): same transport gap as readThreadWithDepth. Reclassify when the bridge grows session support.",
	"readThreadSummary":   "GET /sessions/{id}/threads/{thread_id}/summary — \"Read a thread's generated summary\" (CR-CHAT-017): same transport gap as readThreadWithDepth. Reclassify when the bridge grows session support.",
	// CR-CHAT-029 — the location-addressed fetch reads internal/session
	// transcript state (st.ThreadMessages + authorizeReadAs) that RemoteStore
	// does not expose, exactly like its CR-CHAT-017 siblings.
	"readThreadMessagesByLocation": "GET /sessions/{id}/threads/{thread_id}/messages — \"Fetch the messages of a location\" (CR-CHAT-029): same transport gap as readThreadWithDepth — the location fetch runs over internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	// CR-CHAT-030 — the task lifecycle surface. All three writes live in
	// internal/session (task authority checks + transcript records) which
	// RemoteStore does not expose, so the bridge has no tool for them.
	"createSessionTask":     "POST /sessions/{id}/tasks — \"Create a TASK addressed to explicit targets\" (CR-CHAT-030): task creation runs the §6.11 authority check and appends to a session transcript, internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"claimSessionTask":      "POST /sessions/{id}/tasks/{task_id}/claim — \"Claim a task\" (CR-CHAT-030): same transport gap as createSessionTask. Reclassify when the bridge grows session support.",
	"completeSessionTask":   "POST /sessions/{id}/tasks/{task_id}/complete — \"Complete a task\" (CR-CHAT-030): same transport gap as createSessionTask. Reclassify when the bridge grows session support.",
	"searchSessionMessages": "GET /sessions/{id}/search — \"Search a session's transcript (hits carry their location)\" (CR-CHAT-017): the transcript search runs over internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"readSessionOutput":     "GET /sessions/{id}/output — \"Read a session's output in trace or summary mode (dual output)\" (CR-CHAT-031): both modes delegate to the session surface's transcript read path, which RemoteStore does not extend — the trace mode re-serves the same transcript this set already excludes via readSessionTranscript. Reclassify when the bridge grows session support.",
	// CR-CHAT-016 — the late-join context-share surface. Both routes read and
	// write internal/session share state (chat_context_shares) that RemoteStore
	// does not expose, so the bridge has no tool for them yet.
	"getMemberContext": "GET /sessions/{id}/participants/{member_type}/{member_id}/context — \"What a member was given when it joined\" (CR-CHAT-016, §4.6 D10): the joiner's materialized context view, read from internal/session share state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"setMemberContext": "PUT /sessions/{id}/participants/{member_type}/{member_id}/context — \"Change a member's context share\" (CR-CHAT-016, §4.6 rule 3): appends a session.member.context event in internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	// CR-CHAT-021 — the audit + permission READ surface. Same transport gap:
	// the trail, the matrix and the role badges are internal/session reads
	// (and, for the grant overlay, permissions-log reads) that RemoteStore
	// does not expose, so the bridge has no tool for them.
	"getSessionAudit":       "GET /sessions/{id}/audit — \"The session+principal audit trail (a CLOSED event vocabulary)\" (CR-CHAT-021): rendered from internal/session record/view state (plus the permissions log overlay) RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"getSessionPermissions": "GET /sessions/{id}/permissions — \"The permission matrix for a session\" (CR-CHAT-021): derived from internal/session membership plus the permissions-log grant overlay RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"getSessionRoles":       "GET /sessions/{id}/roles — \"The per-principal role badges\" (CR-CHAT-021): the roles recorded on internal/session membership events RemoteStore does not expose. Reclassify when the bridge grows session support.",
	// CR-CHAT-013 — the named-group surface. Same transport gap as the session
	// operations: the roster store lives in internal/session (served by
	// cmd/server's HTTP routes), and the crier-mcp bridge's RemoteStore does
	// not extend it, so a tool would have nothing to call. Reclassify when the
	// bridge grows group support.
	"createGroup":        "POST /groups — \"Create a named agent group (a curated roster addressable as @team:x)\" (CR-CHAT-013): the roster store is internal/session state RemoteStore does not extend, so no bridge tool could execute it. Reclassify when the bridge grows group support.",
	"listGroups":         "GET /groups — \"List the named groups of the request's realm\" (CR-CHAT-013): same transport gap as createGroup. Reclassify when the bridge grows group support.",
	"getGroup":           "GET /groups/{name} — \"Read one named group's CURRENT roster\" (CR-CHAT-013): same transport gap as createGroup. Reclassify when the bridge grows group support.",
	"updateGroupMembers": "PATCH /groups/{name}/members — \"Add and/or remove members (one edit event over the current roster)\" (CR-CHAT-013): same transport gap as createGroup. Reclassify when the bridge grows group support.",
	// DF-CRIER-304 — the task READ surface. Same transport gap as its
	// CR-CHAT-030 write siblings: the current state is reduced from the
	// session transcript (internal/session), which RemoteStore does not
	// expose, so the bridge has no tool for them.
	"listSessionTasks": "GET /sessions/{id}/tasks — \"List a session's tasks at their CURRENT state\" (DF-CRIER-304): the task read reduces the session transcript, internal/session state RemoteStore does not expose. Reclassify when the bridge grows session support.",
	"getSessionTask":   "GET /sessions/{id}/tasks/{task_id} — \"Read ONE task's current state\" (DF-CRIER-304): same transport gap as listSessionTasks. Reclassify when the bridge grows session support.",
	// DF-CRIER-299 — the agent-classing switch, the fifth route on the
	// CR-CHAT-007 admin gate. The record it writes ARMS a delivery ACL for one
	// agent (§3.1 / §6.4 rule 2 of specs/CHAT-PERMISSIONS.md), so a bridge
	// identity holding the shared MESSAGE token must never be able to aim it —
	// HandleSetAgentClass refuses that token with 403 MANAGEMENT_FORBIDDEN by
	// construction. Operator-only, same rationale as the four above; reclassify
	// if the bridge ever grows an admin-credential surface.
	"setAgentClass": "POST /agents/{agentid}/class — \"Class an agent\" (DF-CRIER-299): admin-token-gated; a bridge identity holds the message token, not the admin token, so a tool would always be refused 403 MANAGEMENT_FORBIDDEN.",

	// DF-CRIER-302 — the id-in-path spelling of registration. Deliberately
	// EXCLUDED rather than mapped: it is the SAME verb the register_agent tool
	// already exercises through registryRegisterAgent (POST /agents), which is
	// where the bridge's RemoteStore registers. The bridge addresses agents by
	// id in a tool ARGUMENT, never in a route, so mapping this one as well
	// would claim the bridge has two registration paths when it has exactly
	// one — and the two spellings are one handler server-side, so a second
	// mapping would add no coverage. Reclassify if the bridge ever derives its
	// registration URL from the agent id.
	"registryRegisterAgentByID": "POST /agents/{id} — \"Register an agent (id in the path)\" (DF-CRIER-302): the same registration registryRegisterAgent already covers, spelled with the id in the path for a caller that has it there; the bridge's RemoteStore registers at POST /agents and addresses agents by tool argument, not by route. Reclassify if the bridge ever builds its registration URL from the agent id.",

	// CR-FEAT-030 — the OPT-IN detection and containment surface. Excluded as
	// a GROUP, for two independent reasons that both still hold: the bridge's
	// RemoteStore exposes no detection call (the delivery log, the alert
	// buffer, the planted canaries and the quarantine set all live in the relay
	// process's own detector), so a tool would have nothing to call; and these
	// are operator surfaces a shared message credential must not reach — the
	// canary tokens are planted secrets, and the kill-switch is the most
	// powerful call on the bus. Reclassify as a group if the bridge ever grows
	// a detector surface AND an operator credential.
	"deliveryLogGet":    "GET /delivery-log — \"Read a page of the signed delivery log (opt-in)\": the log lives in the relay process's detector (internal/detect), which RemoteStore does not expose, and it names every sender and target on the bus — an operator forensics surface, not an agent-messaging verb. Reclassify when the bridge grows a detector surface.",
	"deliveryLogVerify": "GET /delivery-log/verify — \"Re-verify the delivery log file, chain and signatures (opt-in)\": a fresh read of the log FILE and its ed25519 chain, held by the relay's own detector; the bridge has no log handle, so a tool could not execute it. Reclassify when the bridge grows a detector surface.",
	"alertsGet":         "GET /alerts — \"List the alert signals that have tripped (opt-in)\": the alert buffer and the per-sender baselines live in the relay process (internal/detect), which RemoteStore does not expose. Reclassify when the bridge grows a detector surface.",
	"canariesGet":       "GET /canaries — \"Read the planted canary tokens (opt-in)\": the tokens are PLANTED SECRETS, served readable only so an operator can plant them; a bridge identity holding the shared message token must not be able to read them. Operator-only, same rationale as the trust surface above.",
	"killSwitchPost":    "POST /agents/{id}/kill-switch — \"Contain one agent in a single call — the kill-switch (opt-in)\": the most powerful call on the bus (webhook pause + lease revoke + quarantine + unregister in one request); a bridge identity holding the shared message token must never be able to aim it. Operator-only; reclassify if the bridge ever grows an operator-credential surface.",
}

// specRef is one spec operation's REST coordinates, for actionable messages.
type specRef struct {
	method string
	path   string
}

// readSpecOperations parses docs/openapi.yaml and returns operationId → REST
// coordinates. A path operation with no operationId is itself a failure: the
// guard cannot classify what the spec does not name.
func readSpecOperations(t *testing.T) map[string]specRef {
	t.Helper()
	raw, err := os.ReadFile("../../docs/openapi.yaml")
	if err != nil {
		t.Fatalf("read spec: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			OperationID string `yaml:"operationId"`
		} `yaml:"paths"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse spec: %v", err)
	}

	ops := map[string]specRef{}
	for path, item := range doc.Paths {
		for method, op := range item {
			switch method {
			case "get", "post", "put", "delete", "patch":
			default:
				continue // path-level parameters, servers, summary, …
			}
			if op.OperationID == "" {
				t.Errorf("%s %s: operation has no operationId — the coverage guard cannot classify an unnamed operation", strings.ToUpper(method), path)
				continue
			}
			ops[op.OperationID] = specRef{method: strings.ToUpper(method), path: path}
		}
	}
	if len(ops) == 0 {
		t.Fatal("parsed 0 operations from docs/openapi.yaml — refusing a vacuous pass")
	}
	return ops
}

// TestMCPToolDriftGate is the §7.9 acceptance name for this gate: the four
// tools this row added appear in BOTH the advertised inventory and the
// drift-pinned coverage table (TestSpecToolDrift above proves the accounting is
// complete; this leg names what the row is accountable for).
func TestMCPToolDriftGate(t *testing.T) {
	advertised := map[string]bool{}
	for _, def := range New(registry.NewMemoryStore()).toolDefinitions() {
		advertised[def.Name] = true
	}
	for _, name := range []string{"courier_unread_summary", "courier_unread_list", "harness_list", "harness_probe"} {
		if !advertised[name] {
			t.Errorf("%q is not advertised by tools/list", name)
		}
		if _, ok := toolCoverage[name]; !ok {
			t.Errorf("%q has no toolCoverage classification", name)
		}
	}
}

// TestSpecToolDrift holds the crier-mcp tool surface and docs/openapi.yaml
// accountable to each other in all five drift directions:
//
//	(a) a tool advertised by toolDefinitions() with no toolCoverage entry
//	(b) a toolCoverage entry naming a tool the server does not advertise
//	(c) a toolCoverage value naming an operationId the spec no longer has
//	(d) a spec operation neither covered by some tool nor explicitly excluded
//	(e) a toolCoverage entry that maps to NO operationId without a recorded
//	    reason in toolsWithNoSpecOperation (and a reason naming a ghost tool)
func TestSpecToolDrift(t *testing.T) {
	ops := readSpecOperations(t)

	tools := map[string]bool{}
	for _, def := range New(registry.NewMemoryStore()).toolDefinitions() {
		tools[def.Name] = true
	}

	covered := map[string]bool{}
	for _, ids := range toolCoverage {
		for _, id := range ids {
			covered[id] = true
		}
	}

	var untrackedTools, ghostTools, staleRefs, unclassified, unexplainedTools []string

	// (a) every advertised tool is accounted for by the table.
	for name := range tools {
		if _, ok := toolCoverage[name]; !ok {
			untrackedTools = append(untrackedTools, name)
		}
	}
	// (b) every table entry names a tool that is actually advertised.
	for name := range toolCoverage {
		if !tools[name] {
			ghostTools = append(ghostTools, name)
		}
	}
	// (c) every operationId the table references still exists in the spec.
	for name, ids := range toolCoverage {
		for _, id := range ids {
			if _, ok := ops[id]; !ok {
				staleRefs = append(staleRefs, name+" -> "+id)
			}
		}
	}
	// (d) every spec operation is classified: covered by a tool, or excluded
	// with a reason.
	for id := range ops {
		if covered[id] {
			continue
		}
		if _, ok := excludedOperations[id]; !ok {
			unclassified = append(unclassified, id+" ("+ops[id].method+" "+ops[id].path+")")
		}
	}
	// (e) a tool that maps to no operation must say why in
	// toolsWithNoSpecOperation, and that table must not name a tool that is
	// gone or one that actually covers operations.
	for name, ids := range toolCoverage {
		if len(ids) > 0 {
			continue
		}
		if _, ok := toolsWithNoSpecOperation[name]; !ok {
			unexplainedTools = append(unexplainedTools, name+" (empty toolCoverage, no toolsWithNoSpecOperation reason)")
		}
	}
	for name := range toolsWithNoSpecOperation {
		ids, ok := toolCoverage[name]
		if !ok {
			unexplainedTools = append(unexplainedTools, name+" (reason recorded for a tool with no toolCoverage entry)")
			continue
		}
		if len(ids) > 0 {
			unexplainedTools = append(unexplainedTools, name+" (claims no spec operation but toolCoverage maps it)")
		}
	}

	sort.Strings(untrackedTools)
	sort.Strings(ghostTools)
	sort.Strings(staleRefs)
	sort.Strings(unclassified)
	sort.Strings(unexplainedTools)

	if len(untrackedTools) > 0 {
		t.Errorf("crier-mcp advertises tool(s) with no toolCoverage entry: [%s] — map each to the spec operationId(s) it exercises", strings.Join(untrackedTools, " "))
	}
	if len(ghostTools) > 0 {
		t.Errorf("toolCoverage names tool(s) crier-mcp does not advertise: [%s] — the tool was removed or renamed; update the table", strings.Join(ghostTools, " "))
	}
	if len(staleRefs) > 0 {
		t.Errorf("toolCoverage references operationId(s) absent from docs/openapi.yaml: [%s] — the operation was renamed or removed; update the table", strings.Join(staleRefs, " "))
	}
	if len(unclassified) > 0 {
		t.Errorf("docs/openapi.yaml operation(s) neither covered by a tool nor in excludedOperations: [%s] — classify each (add a toolCoverage value, or an excludedOperations entry with its reason)", strings.Join(unclassified, " "))
	}
	if len(unexplainedTools) > 0 {
		t.Errorf("tool(s) with an unrecorded coverage gap: [%s] — an empty toolCoverage entry needs a toolsWithNoSpecOperation reason, and that reason must not outlive the tool", strings.Join(unexplainedTools, " "))
	}
}
