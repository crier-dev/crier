package registry

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/crier-dev/crier/internal/trust"
)

// Per-agent request signing headers.
const (
	HeaderAgentID  = "X-Agent-ID"
	HeaderAgentTS  = "X-Agent-Ts"
	HeaderAgentSig = "X-Agent-Sig"

	// HeaderAgentBodySHA256 opts a request into BODY BINDING (CR-CHAT-027). A
	// client that wants the per-agent signature to cover the request body
	// sends the lowercase hex sha256 of that exact body here and signs the
	// 4-line transcript built by agentSigPayload. The header is OPTIONAL: when
	// it is ABSENT the request verifies over the original 3-line transcript,
	// byte-for-byte as before, so no existing caller changes behaviour. It is
	// omitted for a request with no body (GET/DELETE) — see RemoteStore
	// signRequest — but a caller MAY bind an empty body by sending the sha256
	// of the empty string.
	HeaderAgentBodySHA256 = "X-Agent-Body-SHA256"
	HeaderServiceAudience = "X-Crier-Audience"
)

// sigWindow is the maximum allowed skew between the client timestamp and
// server time. Bounded replay protection: a captured request is only valid
// for sigWindow seconds.
const sigWindow = 30 * time.Second

// Only returned after a fresh, body-bound proof verifies against the trust leaf.
// This internal classification never promotes the caller or exposes key material.
var errTrustRegistryKeyMismatch = errors.New("trust proof registry key mismatch")

// Named outcomes of a body-binding failure (CR-CHAT-027). They are distinct
// from "signature verification failed" because they name a different client
// mistake: the caller opted into body binding, so the body it signed and the
// body it delivered are not the same bytes — nothing is wrong with its key.
const (
	// agentSigBodyDigestEmptyError: the header is present but carries no
	// digest — a signing step that produced nothing. Named rather than
	// treated as "absent" so a client that MEANT to bind its body is told
	// the binding did not happen instead of silently falling back to the
	// request-only transcript (same reasoning as DF-CRIER-236's empty
	// X-Agent-Sig).
	agentSigBodyDigestEmptyError = "X-Agent-Body-SHA256 is present but empty — a client opting into body binding must send the lowercase hex sha256 of the request body it signed"

	// agentSigBodyDigestMismatchError: the headline gap this closes. The
	// digest the caller claims (or the body the caller signed) does not match
	// the delivered bytes, so a body swapped between signing and delivery is
	// refused instead of authorized by the still-valid request signature.
	agentSigBodyDigestMismatchError = "body digest mismatch: X-Agent-Body-SHA256 does not match sha256 of the delivered request body (the signed body differs from the delivered body)"

	// agentSigBodyUnreadableError: the body could not be read to compute its
	// digest, so the binding cannot be checked; fail closed.
	agentSigBodyUnreadableError = "X-Agent-Body-SHA256: the request body could not be read to compute its digest"
)

// agentSigPayload builds the canonical transcript the per-agent signature
// covers. With bodyDigest empty it is the ORIGINAL 3-line form
//
//	<METHOD>\n<path>\n<unix-seconds>
//
// byte-for-byte, so every pre-CR-CHAT-027 caller verifies unchanged. With a
// non-empty bodyDigest (the lowercase hex sha256 of the request body) a 4th
// line names the digest:
//
//	<METHOD>\n<path>\n<unix-seconds>\nsha256:<hex>
//
// Client and server build the transcript through this ONE function so the
// wire contract cannot drift between them.
func agentSigPayload(method, path, ts, bodyDigest string) []byte {
	if bodyDigest == "" {
		return []byte(method + "\n" + path + "\n" + ts)
	}
	return []byte(method + "\n" + path + "\n" + ts + "\nsha256:" + bodyDigest)
}

// sha256Hex returns the lowercase hex encoding of sha256(b) — the digest form
// both the transcript and X-Agent-Body-SHA256 use.
func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// agentSigError wraps an authorization failure with the HTTP status to return.
type agentSigError struct {
	status  int
	message string
	// Optional structured evidence for the read-only trust adapter. Existing
	// authorization HTTP statuses/messages remain unchanged.
	proofBasis           string
	timestampSkewSeconds *float64
}

func (e *agentSigError) Error() string { return e.message }

// authorizeAgent verifies that the caller proves possession of the private
// key corresponding to the target agent's registered ed25519 public key.
//
// Signed payload: "<METHOD>\n<path>\n<unix-seconds>" where path is the raw
// URL path (query string excluded). Headers:
//
//	X-Agent-ID:  the agent claiming to act
//	X-Agent-Ts:  unix timestamp (seconds), must be within ±30s of server time
//	X-Agent-Sig: hex-encoded ed25519 signature over the payload
//
// OPT-IN BODY BINDING (CR-CHAT-027): a caller that sends
// X-Agent-Body-SHA256 (the lowercase hex sha256 of the raw request body) must
// sign the extended transcript "<METHOD>\n<path>\n<unix-seconds>\nsha256:<hex>"
// (agentSigPayload). The server recomputes sha256 of the delivered body and
// refuses the request unless (a) it matches the header and (b) the signature
// verifies over the transcript that includes that digest — so a body swapped
// between the signed request and its delivery is rejected with a NAMED outcome
// instead of being authorized by the still-valid request signature. When the
// header is ABSENT the verification is the original 3-line form, unchanged.
//
// The caller's X-Agent-ID must match the target agent in the URL — an agent
// can only read/ack/delete its own inbox. Callers that lack a registered key
// (or present a mismatched key) are rejected with 401/403.
//
// The header check distinguishes three separate client mistakes instead of
// collapsing them into one message (DF-CRIER-236): a header that is ABSENT
// ("missing agent signature headers"), an X-Agent-Sig that is PRESENT but
// empty or whitespace-only — the signature of a signing helper that produced
// no output (openssl pkeyutl -sign -rawin needs a seekable payload supplied
// with -in <file>; a piped or redirected payload fails and yields zero bytes,
// and the helper's discarded stderr hid it) — and an X-Agent-Sig that is
// present but malformed (not hex, or hex of the wrong length). All three fail
// closed with 401; only the message differs, so a caller debugs the real
// cause instead of the headers.
//
// It writes the error response and returns a non-nil error when unauthorized.
func (h *Handler) authorizeAgent(w http.ResponseWriter, r *http.Request, targetID string) error {
	return h.verifyAgentSignature(w, r, targetID, false)
}

// verifyAgentSignature binds proof to a registered key ID. The self-only wrapper
// supplies the URL target; service delivery supplies the sender and mandates body
// binding. Neither caller can disable freshness, key ownership, or verification.
func (h *Handler) verifyAgentSignature(w http.ResponseWriter, r *http.Request, targetID string, requireBody bool) error {
	return h.verifyAgentSignatureForKey(w, r, targetID, requireBody, nil)
}

// verifyAgentSignatureForKey additionally binds a trust possession check to the
// chain's leaf. Compare the SAME registry snapshot with the leaf; a matching key plus
// valid signature is required for success. A mismatch is classified only after
// the signature verifies against the leaf. Existing signing surfaces pass nil
// and retain their contract.
func (h *Handler) verifyAgentSignatureForKey(w http.ResponseWriter, r *http.Request, targetID string, requireBody bool, expectedKey ed25519.PublicKey) error {
	return h.verifyAgentSignatureSnapshot(w, r, targetID, requireBody, expectedKey, nil)
}

// VerifiedAgent identifies the exact registry snapshot used for a body-bound proof.
// It does not guarantee that the registration or any grant remains valid later.
type VerifiedAgent struct {
	ID        string
	Namespace string
	PublicKey []byte
}

// VerifyBodyBoundAgent requires a fresh signature over the exact request body,
// independent of the deployment's optional signature setting. The caller must
// bound the body before invoking it and must separately authorize the action.
func (h *Handler) VerifyBodyBoundAgent(w http.ResponseWriter, r *http.Request) (VerifiedAgent, error) {
	var result VerifiedAgent
	err := h.verifyAgentSignatureSnapshot(w, r, r.Header.Get(HeaderAgentID), true, nil, &result)
	return result, err
}

func (h *Handler) verifyAgentSignatureSnapshot(w http.ResponseWriter, r *http.Request, targetID string, requireBody bool, expectedKey ed25519.PublicKey, verified *VerifiedAgent) error {
	callerID := r.Header.Get(HeaderAgentID)
	tsRaw := r.Header.Get(HeaderAgentTS)
	sigRaw := r.Header.Get(HeaderAgentSig)

	checkHeaders := func() error {
		if callerID == "" || tsRaw == "" {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMissing,
				"missing agent signature headers (X-Agent-ID, X-Agent-Ts, X-Agent-Sig)")
		}

		// X-Agent-ID and X-Agent-Ts are here, so a blank X-Agent-Sig is not a
		// missing header — it is a signing step that produced no output. Name it,
		// and name the cause, because the empty string is what a non-seekable
		// payload looks like from the client side (DF-CRIER-236).
		if strings.TrimSpace(sigRaw) == "" {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMissing,
				"X-Agent-Sig is present but empty — the client's signing step produced no output. "+
					"openssl pkeyutl -sign -rawin needs OpenSSL >= 3 AND a seekable payload passed with -in <file>: "+
					"a piped or redirected payload fails with \"unable to determine file size for oneshot operation\" "+
					"and yields a zero-byte signature.")
		}

		return nil
	}
	// Ordinary signing keeps its historical refusal order. For trust proofs,
	// resolve an identified agent first so a keyless unsigned caller is named
	// as unverifiable, not accused of a bad signature. Reuse this ONE snapshot.
	if expectedKey == nil || callerID == "" {
		if err := checkHeaders(); err != nil {
			return err
		}
	}

	// Resolve the target agent first. An unknown target returns 404 — no
	// existence leak regardless of who is calling.
	agent, err := h.store.Get(targetID)
	if err != nil {
		if errors.Is(err, ErrAgentNotFound) {
			if requireBody {
				return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisNoRegistryKey, "service sender has no registered public key")
			}
			return h.agentProofFail(w, http.StatusNotFound, trust.TrustBasisNoRegistryKey, "agent not found")
		}
		writeStoreError(w, err)
		return &agentSigError{status: http.StatusInternalServerError, message: "store error", proofBasis: trust.TrustBasisRegistryUnavailable}
	}

	if callerID != targetID {
		return h.agentProofFail(w, http.StatusForbidden, trust.TrustBasisMalformed,
			fmt.Sprintf("agent %q may only access its own resources (target %q)", callerID, targetID))
	}

	if expectedKey != nil {
		if len(agent.PublicKey) != ed25519.PublicKeySize {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisNoRegistryKey,
				"agent has no registered public key (registered without a key; signature verification is impossible)")
		}
		if err := checkHeaders(); err != nil {
			return err
		}
	}

	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMalformed, "X-Agent-Ts must be a unix timestamp in seconds")
	}
	skew := time.Since(time.Unix(ts, 0))
	if skew > sigWindow || skew < -sigWindow {
		failure := h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisStaleTimestamp,
			fmt.Sprintf("request timestamp outside allowed window (±%s)", sigWindow))
		skewSeconds := skew.Seconds()
		failure.timestampSkewSeconds = &skewSeconds
		return failure
	}

	rawKey := ed25519.PublicKey(agent.PublicKey)
	if len(rawKey) != ed25519.PublicKeySize {
		// Fail closed (DF-CRIER-192): a stored key that is not a valid
		// 32-byte ed25519 key — in practice a keyless agent, registered
		// while signature enforcement was off — can never satisfy
		// signature verification. That is an authorization failure of
		// this request (401, naming the real reason), not a server
		// error: it must never 500, and never 200.
		return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisNoRegistryKey,
			"agent has no registered public key (registered without a key; signature verification is impossible)")
	}

	sig, err := hex.DecodeString(sigRaw)
	if err != nil || len(sig) != ed25519.SignatureSize {
		// Two different client bugs, two different messages (DF-CRIER-236):
		// rubbish that is not hex at all, and hex of the wrong length. The
		// reject decision is unchanged — only the message is specific.
		if !isHexSignature(sigRaw) {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMalformed,
				fmt.Sprintf("X-Agent-Sig is malformed: %q is not hex "+
					"(expected the hex encoding of a 64-byte ed25519 signature)", sigRaw))
		}
		return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMalformed,
			fmt.Sprintf("X-Agent-Sig is malformed: expected 128 hex chars "+
				"(64-byte ed25519 signature), got %d character(s) (%q)", len(sigRaw), sigRaw))
	}

	if requireBody && r.Header.Get(HeaderAgentBodySHA256) == "" {
		return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisBodyUnbound, "service delivery requires X-Agent-Body-SHA256")
	}
	payload := agentSigPayload(r.Method, r.URL.Path, tsRaw, "")
	if vals := r.Header.Values(HeaderAgentBodySHA256); len(vals) > 0 {
		// OPT-IN body binding (CR-CHAT-027). The header is present, so the
		// caller claims the signature covers a body digest: compute it from
		// the DELIVERED bytes and require the claim to match before verifying
		// the signature over the extended transcript.
		claimed := strings.ToLower(strings.TrimSpace(strings.Join(vals, ",")))
		if claimed == "" {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisBodyUnbound, agentSigBodyDigestEmptyError)
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisMalformed, agentSigBodyUnreadableError)
		}
		// Restore the body: authorization runs BEFORE the handler's own read
		// (ack/transfer/patch decode from r.Body), so consuming it here would
		// turn a correctly signed request into an empty-body one.
		r.Body = io.NopCloser(bytes.NewReader(body))
		actual := sha256Hex(body)
		if claimed != actual || (requireBody && (len(vals) != 1 || vals[0] != actual)) {
			return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisBodyMismatch, agentSigBodyDigestMismatchError)
		}
		payload = agentSigPayload(r.Method, r.URL.Path, tsRaw, actual)
		if audience := r.Header.Get(HeaderServiceAudience); audience != "" {
			payload = append(payload, []byte("\naudience:"+audience)...)
		}
	}
	verificationKey := rawKey
	if expectedKey != nil {
		verificationKey = expectedKey
	}
	if len(verificationKey) != ed25519.PublicKeySize || !ed25519.Verify(verificationKey, payload, sig) {
		return h.agentProofFail(w, http.StatusUnauthorized, trust.TrustBasisInvalidSignature, "signature verification failed")
	}
	if expectedKey != nil && !bytes.Equal(rawKey, expectedKey) {
		// A valid leaf proof is not sufficient for promotion: the SAME registry
		// snapshot must still match. Only classify mismatch after verifying the
		// leaf proof, so a wrong-key signature cannot masquerade as rotation.
		return errors.Join(errTrustRegistryKeyMismatch,
			h.agentSigFail(w, http.StatusUnauthorized, "registered key does not match trust leaf"))
	}

	if verified != nil {
		*verified = VerifiedAgent{ID: agent.ID, Namespace: agent.Namespace, PublicKey: append([]byte(nil), rawKey...)}
	}
	return nil
}

func (h *Handler) agentSigFail(w http.ResponseWriter, status int, message string) error {
	return h.agentProofFail(w, status, "", message)
}

// Keep public authorization refusals byte-compatible; the trust adapter consumes
// only the typed basis/skew, never parses or forwards these diagnostic bodies.
func (h *Handler) agentProofFail(w http.ResponseWriter, status int, basis, message string) *agentSigError {
	writeJSON(w, status, map[string]string{"error": message})
	return &agentSigError{status: status, message: message, proofBasis: basis}
}

// isHexSignature reports whether s is non-empty and made only of hexadecimal
// digits. It exists so authorizeAgent can tell "the client sent something that
// is not hex at all" (isHexSignature false) apart from "the client sent hex of
// the wrong length" — two different client bugs that used to share one
// message. Uppercase hex is accepted, matching encoding/hex.
func isHexSignature(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= '0' && c <= '9', c >= 'a' && c <= 'f', c >= 'A' && c <= 'F':
		default:
			return false
		}
	}
	return true
}

// AuthorizePublisher verifies any supplied signing headers, even when enforcement
// is off. requireSignature selects the publish scope requiring proof; its caller
// supplies the deployment policy. A missing proof outside that scope must not
// be reported as verified. Refusals are written by the existing signature helper.
func (h *Handler) AuthorizePublisher(w http.ResponseWriter, r *http.Request, requireSignature bool) (verified, allowed bool) {
	hasProof := false
	for _, header := range []string{HeaderAgentSig, HeaderAgentTS, HeaderAgentBodySHA256} {
		hasProof = hasProof || len(r.Header.Values(header)) > 0
	}
	if !requireSignature && !hasProof {
		return false, true
	}
	if err := h.authorizeAgent(w, r, r.Header.Get(HeaderAgentID)); err != nil {
		return false, false
	}
	return true, true
}

// requireAgent writes the authorization error if per-agent signing is enabled
// and the request is not properly signed for targetID.
func (h *Handler) requireAgent(w http.ResponseWriter, r *http.Request, targetID string) bool {
	if !h.requireAgentSig {
		return true
	}
	return h.authorizeAgent(w, r, targetID) == nil
}
