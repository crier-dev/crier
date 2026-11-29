package session

// QA-CRIER-072 — automated pin for the append-log corruption restart behavior
// QA-CRIER-071 verified manually (docs/qa/chaos-corruption-restart-verification-2026-11-29.md).
//
// Both referenced append-log surfaces are seeded against a scratch root with a
// torn final line and a malformed complete line, and each read is held to the
// stores' documented policy (jsonl_store.go Import comment, §6.3 rule 5;
// groups.go readAll, "a corrupt line is a finding, not a silent skip"):
//
//   - the first read REFUSES with a corruption error that NAMES the file and
//     the line (ErrInvalidRecord / "group store: corrupt line N") — a torn
//     tail is refused too, never healed;
//   - no record is silently dropped: the read returns an error instead of a
//     truncated transcript/roster;
//   - the API layer maps the refusal to 500 STORE_ERROR with the same file+line
//     detail, while the rest of the process keeps serving (the corrupt surface
//     does not poison a healthy sibling).
//
// Every assertion here is load-bearing against the silent-skip regression: if
// either store starts skipping corrupt lines, the error assertions fail.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/crier-dev/crier/internal/registry"
)

// corruptLineCount reports the 1-based number of lines a scanner sees in a
// seeded-then-corrupted log: a torn tail (no trailing newline) is still one
// line, which is exactly why the stores must refuse it.
func corruptLineCount(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	n := strings.Count(string(raw), "\n")
	if len(raw) > 0 && !strings.HasSuffix(string(raw), "\n") {
		n++ // the torn final line
	}
	return n
}

// seedSessionLog opens a JSONL store under root and records one session with
// one message through the store's own write path, so the corrupt append below
// lands on an otherwise-valid log.
func seedSessionLog(t *testing.T, root, id string) *JSONLStore {
	t.Helper()
	store, err := NewJSONLStore(root)
	require.NoError(t, err)
	ctx := context.Background()
	sess := &Session{ID: id, Kind: KindChannel, CreatedAt: at(0), CreatedBy: AuthorRef{Agent: "atlas"}}
	require.NoError(t, store.CreateSession(ctx, sess, 1))
	msg := &Message{ID: "m1", SessionID: id, ThreadID: "m1", Kind: MessagePlain,
		Author: AuthorRef{Agent: "atlas"}, Payload: json.RawMessage(`{"text":"hi"}`),
		Audience: Audience{Rule: AudienceSession}, Seq: 2, CreatedAt: at(1)}
	require.NoError(t, store.PostMessage(ctx, msg))
	return store
}

// TestSessionLog_CorruptLineIsRefused is cases A+B of QA-CRIER-071: a torn
// final line and a malformed complete line on the per-session log are both
// refused loudly on the first read, naming file and line.
func TestSessionLog_CorruptLineIsRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string // appended bytes, exactly as a crash/operator would leave them
		wantErr string // the parse error the detail must quote
	}{
		// Case A: half a record, NO trailing newline — the crash-mid-append shape.
		{"torn_final_line", `{"v":1,"type":"session.messa`, "unexpected end of JSON input"},
		// Case B: a complete write that is not a record at all.
		{"malformed_complete_line", "not json at all\n", "invalid character 'o' in literal null (expecting 'u')"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const id = "qa072-sess"
			store := seedSessionLog(t, root, id)
			p, err := store.path(id)
			require.NoError(t, err)
			require.NoError(t, osWriteFile(p, tc.payload, true))
			lineNo := corruptLineCount(t, p)

			// The FIRST read reaches the corrupt bytes and refuses: a
			// corruption error naming the file AND the line, never a
			// truncated transcript and never a nil error.
			_, err = store.Records(context.Background(), id)
			require.Error(t, err, "a corrupt line must never be silently skipped")
			require.ErrorIs(t, err, ErrInvalidRecord)
			require.Contains(t, err.Error(), p, "the refusal names the file")
			require.Contains(t, err.Error(), "line "+strconv.Itoa(lineNo), "the refusal names the line")
			require.Contains(t, err.Error(), tc.wantErr, "the refusal quotes the parse error")
			// No record is dropped: the read failed whole, it did not return
			// the healthy prefix alongside a quiet skip.
			recs, rerr := store.Records(context.Background(), id)
			require.Nil(t, recs)
			require.Error(t, rerr)
		})
	}
}

// TestGroupLog_CorruptLineIsRefused is cases C+D of QA-CRIER-071: a torn final
// line and a malformed complete line on the named-group roster log are both
// refused loudly on the first read.
func TestGroupLog_CorruptLineIsRefused(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		payload string
		wantErr string
	}{
		// Case C: half a group snapshot, NO trailing newline.
		{"torn_final_line", `{"v":1,"group":{"name":"ha`, "unexpected end of JSON input"},
		// Case D: valid JSON, but not a group record.
		{"malformed_complete_line", "\"just a bare string\"\n", "cannot unmarshal string into Go value of type session.groupLine"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s, err := NewJSONLGroupStore(dir)
			require.NoError(t, err)
			ctx := context.Background()
			require.NoError(t, s.Create(ctx, &Group{Name: "infra", Members: []string{"atlas"},
				CreatedAt: at(0), CreatedBy: "kara", UpdatedAt: at(0)}))
			p := s.path()
			require.NoError(t, osWriteFile(p, tc.payload, true))
			lineNo := corruptLineCount(t, p)

			// The FIRST read refuses with the corruption vocabulary the
			// handler's 500 detail carries: "group store: corrupt line N".
			_, err = s.List(ctx)
			require.Error(t, err, "a corrupt roster line must never be silently skipped")
			require.Contains(t, err.Error(), "group store: corrupt line "+strconv.Itoa(lineNo))
			require.Contains(t, err.Error(), tc.wantErr)
			require.False(t, errors.Is(err, ErrGroupNotFound), "corruption is not a not-found")
			// No roster line is dropped: Get fails whole too, it does not
			// answer the healthy prefix.
			_, gerr := s.Get(ctx, "infra")
			require.Error(t, gerr)
			require.Contains(t, gerr.Error(), "group store: corrupt line "+strconv.Itoa(lineNo))
		})
	}
}

// corruptGroupHarness is newGroupHarness with the group store injected, so the
// harness can drive the real API surface over a pre-corrupted roster log.
func corruptGroupHarness(t *testing.T, groups GroupStore) *apiHarness {
	t.Helper()
	reg := registryForAgents(t, "atlas", "nimbus")
	h := NewHTTPHandler(newJSONLSessionStore(t), HTTPOptions{
		Deliverer: registry.NewSessionDeliverer(registry.NewHandler(reg)), Agents: reg, Groups: groups,
	})
	r := newMuxWithGroupRoutes(h)
	return &apiHarness{srv: newTestServer(t, r), reg: reg}
}

// TestGroupAPI_CorruptLogIs500StoreError pins the API layer's mapping (cases
// C+D through the wire): GET /groups and GET /groups/{name} both answer 500
// STORE_ERROR quoting the corrupt line.
func TestGroupAPI_CorruptLogIs500StoreError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		payload string
	}{
		{"torn_final_line", `{"v":1,"group":{"name":"ha`},
		{"malformed_complete_line", "\"just a bare string\"\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s, err := NewJSONLGroupStore(dir)
			require.NoError(t, err)
			ctx := context.Background()
			require.NoError(t, s.Create(ctx, &Group{Name: "infra", Members: []string{"atlas"},
				CreatedAt: at(0), CreatedBy: "kara", UpdatedAt: at(0)}))
			require.NoError(t, osWriteFile(s.path(), tc.payload, true))

			h := corruptGroupHarness(t, s)
			var body map[string]string
			code := h.do(t, http.MethodGet, "/groups", nil, &body, nil)
			require.Equal(t, http.StatusInternalServerError, code)
			require.Equal(t, "STORE_ERROR", body["error"])
			require.Contains(t, body["detail"], "group store: corrupt line 2")

			// The named read maps through the same vocabulary.
			var named map[string]string
			code = h.do(t, http.MethodGet, "/groups/infra", nil, &named, nil)
			require.Equal(t, http.StatusInternalServerError, code)
			require.Equal(t, "STORE_ERROR", named["error"])
			require.Contains(t, named["detail"], "group store: corrupt line 2")
		})
	}
}

// TestSessionAPI_CorruptLogIs500StoreError pins cases A+B through the wire:
// the transcript GET answers 500 STORE_ERROR quoting file and line, a healthy
// sibling session keeps serving 200, and the POST on the corrupted session
// refuses too (the log is unreadable, so the send path cannot compute a seq).
func TestSessionAPI_CorruptLogIs500StoreError(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		payload string
		wantErr string
	}{
		{"torn_final_line", `{"v":1,"type":"session.messa`, "unexpected end of JSON input"},
		{"malformed_complete_line", "not json at all\n", "invalid character 'o' in literal null (expecting 'u')"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			const bad, good = "qa072-bad", "qa072-good"
			store := seedSessionLog(t, root, bad)
			ctx := context.Background()
			goodSess := &Session{ID: good, Kind: KindChannel, CreatedAt: at(0), CreatedBy: AuthorRef{Agent: "atlas"}}
			require.NoError(t, store.CreateSession(ctx, goodSess, 1))
			p, perr := store.path(bad)
			require.NoError(t, perr)
			require.NoError(t, osWriteFile(p, tc.payload, true))
			lineNo := corruptLineCount(t, p)

			h := newAPIHarness(t, store)
			var body map[string]string
			code := h.do(t, http.MethodGet, "/sessions/"+bad+"/messages", nil, &body, nil)
			require.Equal(t, http.StatusInternalServerError, code)
			require.Equal(t, "STORE_ERROR", body["error"])
			require.Contains(t, body["detail"], p, "the detail names the file")
			require.Contains(t, body["detail"], "line "+strconv.Itoa(lineNo), "the detail names the line")
			require.Contains(t, body["detail"], tc.wantErr)

			// The write path refuses too: NextSeq cannot read the log.
			var sendErr map[string]string
			code = h.do(t, http.MethodPost, "/sessions/"+bad+"/messages",
				postMessageRequest{Payload: json.RawMessage(`{"text":"late"}`), Sender: "atlas"}, &sendErr, nil)
			require.Equal(t, http.StatusInternalServerError, code)
			require.Equal(t, "STORE_ERROR", sendErr["error"])

			// A healthy sibling session still serves 200 — the corrupt log
			// never poisons the process (QA-CRIER-071's /health-alive arm).
			var tr transcriptResponse
			require.Equal(t, http.StatusOK, h.do(t, http.MethodGet, "/sessions/"+good+"/messages", nil, &tr, nil))
			require.Equal(t, 0, tr.Count)
		})
	}
}
