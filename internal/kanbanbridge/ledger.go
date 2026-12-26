package kanbanbridge

// ledger.go — the v2 coordination ledger (specs/CRIER-HERMES-REMOTE-HTTP-V2.md
// §1.3, §F6). Medium decision: a JSONL append log aligned with Crier's
// canonical durable append-log pattern (internal/ingress/idempotency_jsonl.go),
// with fsync-before-effect and a cross-process advisory lock; the SQLite
// dependency of the v1 branch is dropped from the bridge footprint (§7.7).
//
// The ledger retains reservations permanently. It is COORDINATION STATE ONLY
// and never evidence of destination state: all confirmation and reconciliation
// flows go through the authorized remote HTTP readback (§F2, §F7).
//
// State machine:
//
//	reserved --Invoking--> invoking --Commit--> committed
//	                       invoking --MarkUnknown--> unknown
//	                       invoking --MarkRefused--> refused
//
// reserved rows carry no external side effect, so ReleaseReserved may remove
// one after a definitive pre-invocation refusal. invoking rows are never
// returned to reserved and never re-invoked automatically: an uncertain
// outcome parks as unknown until a human decides. All transitions are
// compare-and-set on the current state and intent.
//
// Concurrency: one exclusive advisory lock (flock) is acquired on
// `<path>.lock` for the life of the ledger, so every adapter instance sharing
// the file serializes its ledger transitions against every other (the
// same-key replay/conflict guarantee, §F6.2). In-process transitions are
// additionally guarded by a mutex. Each transition is appended and fsynced
// BEFORE it becomes visible in memory, so a crash can never leave the process
// believing a durable transition happened when it did not.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Reservation states.
const (
	StateReserved  = "reserved"
	StateInvoking  = "invoking"
	StateCommitted = "committed"
	StateUnknown   = "unknown"
	StateRefused   = "refused"
)

// staleInvokingAge bounds how long an invoking row owned by a dead adapter
// instance blocks its scope before recovery parks it as unknown. An
// invocation is hard-bounded by the client timeout (max 120s), so ten
// minutes leaves a wide margin while never racing a live sibling instance.
const staleInvokingAge = 10 * time.Minute

type Reservation struct {
	Intent             string
	State              string
	CardID             string
	Reply              string
	AttemptOwner       string
	AttemptStartedAt   int64
	AttemptFingerprint string
	OutcomeNote        string
}

var ErrConflict = errors.New("idempotency key conflict")

// ledgerRow is the folded in-memory state of one scope.
type ledgerRow struct {
	Intent             string
	State              string
	CardID             string
	Reply              string
	Agent              string
	Realm              string
	Board              string
	DestKey            string
	AttemptOwner       string
	AttemptStartedAt   int64
	AttemptFingerprint string
	OutcomeNote        string
}

type quarantineRow struct {
	Reason string
	Since  int64
}

// ledgerLine is one durable event. Flat and versioned so a future field can
// be added without rewriting old lines. Replay folds the events in order.
type ledgerLine struct {
	V                  int    `json:"v"`
	Op                 string `json:"op"` // reserve|invoking|commit|unknown|refused|release|park_stale|quarantine
	Scope              string `json:"scope,omitempty"`
	Intent             string `json:"intent,omitempty"`
	Agent              string `json:"agent,omitempty"`
	Realm              string `json:"realm,omitempty"`
	Board              string `json:"board,omitempty"`
	DestKey            string `json:"dest_key,omitempty"`
	CardID             string `json:"card_id,omitempty"`
	Reply              string `json:"reply,omitempty"`
	AttemptOwner       string `json:"attempt_owner,omitempty"`
	AttemptStartedAt   int64  `json:"attempt_started_at,omitempty"`
	AttemptFingerprint string `json:"attempt_fingerprint,omitempty"`
	OutcomeNote        string `json:"outcome_note,omitempty"`
	Reason             string `json:"reason,omitempty"`
	Since              int64  `json:"since,omitempty"`
	TS                 string `json:"ts"`
}

// Ledger is the durable coordination store for one adapter deployment.
type Ledger struct {
	mu       sync.Mutex
	path     string
	f        *os.File
	lockFile *os.File
	rows     map[string]*ledgerRow
	boards   map[string]*quarantineRow
	owner    string
}

// OpenLedger opens (creating if needed) the JSONL ledger at an absolute path
// and replays it into memory. Ledger files created by pre-release code are
// not migrated: delete and recreate them. The caller must protect the file
// from deletion, rollback, unauthorized writers and restoration independently
// of the destination.
func OpenLedger(path string) (*Ledger, error) {
	if path == "" || path[0] != '/' || path == ":memory:" {
		return nil, errors.New("absolute persistent ledger path required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("ledger dir: %w", err)
	}
	lockPath := path + ".lock"
	lockFile, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("ledger lock: %w", err)
	}
	if err := lockLedgerFile(lockFile); err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("ledger lock: %w", err)
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		_ = lockFile.Close()
		return nil, fmt.Errorf("ledger open: %w", err)
	}
	l := &Ledger{
		path:     path,
		f:        f,
		lockFile: lockFile,
		rows:     map[string]*ledgerRow{},
		boards:   map[string]*quarantineRow{},
		owner:    ownerToken(),
	}
	if err := l.replay(); err != nil {
		_ = f.Close()
		_ = lockFile.Close()
		return nil, err
	}
	// Open-time recovery: park invoking rows owned by stale instances as
	// unknown, durably, exactly as a live sibling would have to.
	now := time.Now()
	for scope, row := range l.rows {
		if row.State == StateInvoking && row.AttemptOwner != l.owner && staleAttempt(row.AttemptStartedAt) {
			if err := l.append(ledgerLine{V: 1, Op: "park_stale", Scope: scope, Intent: row.Intent,
				OutcomeNote: "invocation owner disappeared", TS: nowRFC3339()}); err != nil {
				return nil, fmt.Errorf("ledger stale recovery: %w", err)
			}
			row.State = StateUnknown
			row.OutcomeNote = "invocation owner disappeared"
		}
	}
	_ = now
	return l, nil
}

// replay folds the log into memory. A torn FINAL line is tolerated — the
// process that wrote it died mid-append and the fsync-before-effect rule
// means it never took effect — and is truncated so later appends do not
// build on corruption. A corrupt line followed by more lines is a hole in
// the middle: the ledger refuses to continue from a truncated history.
func (l *Ledger) replay() error {
	rf, err := os.Open(l.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("ledger read: %w", err)
	}
	defer func() { _ = rf.Close() }()
	sc := bufio.NewScanner(rf)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var torn []byte
	sawLineAfterTorn := false
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var ev ledgerLine
		if err := json.Unmarshal(line, &ev); err != nil {
			torn = append([]byte(nil), line...)
			sawLineAfterTorn = false
			continue
		}
		if torn != nil {
			sawLineAfterTorn = true
		}
		l.apply(ev)
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("ledger read: %w", err)
	}
	if torn != nil && sawLineAfterTorn {
		return fmt.Errorf("ledger %s: corrupt line before end of file; operator reconciliation required", l.path)
	}
	if torn != nil {
		// Torn final append: truncate it so the file ends at the last valid
		// event. Nothing folded from it, so no durable transition is lost.
		if f2, err := os.OpenFile(l.path, os.O_WRONLY, 0o600); err == nil {
			if sz, err := f2.Seek(0, io.SeekEnd); err == nil {
				_ = f2.Truncate(sz - int64(len(torn)) - 1)
			}
			_ = f2.Close()
		}
	}
	return nil
}

// apply folds one event into memory (replay) — never called on the write path.
func (l *Ledger) apply(ev ledgerLine) {
	switch ev.Op {
	case "reserve":
		if _, ok := l.rows[ev.Scope]; ok {
			return // duplicate after a torn-tail retry; first write won
		}
		l.rows[ev.Scope] = &ledgerRow{Intent: ev.Intent, State: StateReserved, Agent: ev.Agent,
			Realm: ev.Realm, Board: ev.Board, DestKey: ev.DestKey}
	case "invoking":
		if row := l.rows[ev.Scope]; row != nil && row.Intent == ev.Intent {
			row.State = StateInvoking
			row.AttemptOwner = ev.AttemptOwner
			row.AttemptStartedAt = ev.AttemptStartedAt
			row.AttemptFingerprint = ev.AttemptFingerprint
		}
	case "commit":
		if row := l.rows[ev.Scope]; row != nil && row.Intent == ev.Intent {
			row.State = StateCommitted
			row.CardID = ev.CardID
			row.Reply = ev.Reply
		}
	case "unknown":
		if row := l.rows[ev.Scope]; row != nil && row.Intent == ev.Intent {
			row.State = StateUnknown
			row.OutcomeNote = ev.OutcomeNote
		}
	case "refused":
		if row := l.rows[ev.Scope]; row != nil && row.Intent == ev.Intent {
			row.State = StateRefused
			row.OutcomeNote = ev.OutcomeNote
		}
	case "park_stale":
		if row := l.rows[ev.Scope]; row != nil {
			row.State = StateUnknown
			row.OutcomeNote = ev.OutcomeNote
		}
	case "release":
		delete(l.rows, ev.Scope)
	case "quarantine":
		l.boards[ev.Board] = &quarantineRow{Reason: ev.Reason, Since: ev.Since}
	}
}

// append durably records one event: write + fsync BEFORE the in-memory fold.
// The cross-process flock plus the process mutex make appends atomic.
func (l *Ledger) append(ev ledgerLine) error {
	ev.V = 1
	if ev.TS == "" {
		ev.TS = nowRFC3339()
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("ledger encode: %w", err)
	}
	line = append(line, '\n')
	if _, err := l.f.Write(line); err != nil {
		return fmt.Errorf("ledger append: %w", err)
	}
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("ledger fsync: %w", err)
	}
	l.apply(ev)
	return nil
}

func (l *Ledger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.f.Close()
	if lerr := unlockLedgerFile(l.lockFile); err == nil {
		err = lerr
	}
	if cerr := l.lockFile.Close(); err == nil {
		err = cerr
	}
	return err
}

// Path names the ledger file (for operators and tests).
func (l *Ledger) Path() string { return l.path }

// ownerToken is a secret-free fencing token distinguishing adapter process
// instances sharing one ledger file.
func ownerToken() string {
	host, _ := os.Hostname()
	return host + "|" + fmt.Sprint(os.Getpid()) + "|" + fmt.Sprint(time.Now().UnixNano())
}

func staleAttempt(startedAt int64) bool {
	return startedAt > 0 && startedAt < time.Now().Add(-staleInvokingAge).Unix()
}

// ReserveInput carries the verified facts a reservation is scoped to. They are
// filled from the authenticated snapshot and validated request, never from
// unverified envelope fields.
type ReserveInput struct {
	Scope   string
	Intent  string
	Agent   string
	Realm   string
	Board   string
	DestKey string
}

// Reserve atomically claims a scope. Existing reservations are returned but
// never re-owned: a reserved or invoking record after a crash requires
// reconciliation, and committed records are replayed, never re-executed. An
// invoking row owned by a stale instance is parked as unknown before it is
// reported, so a long-lived server still recovers dead siblings.
func (l *Ledger) Reserve(ctx context.Context, in ReserveInput) (Reservation, bool, error) {
	if len(in.Scope) != 64 || len(in.Intent) != 64 {
		return Reservation{}, false, errors.New("invalid digest")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, exists := l.rows[in.Scope]; !exists {
		if err := l.append(ledgerLine{V: 1, Op: "reserve", Scope: in.Scope, Intent: in.Intent,
			Agent: in.Agent, Realm: in.Realm, Board: in.Board, DestKey: in.DestKey}); err != nil {
			return Reservation{}, false, err
		}
		won := true
		r, err := l.getLocked(ctx, in.Scope)
		return r, won, err
	}
	r, err := l.getLocked(ctx, in.Scope)
	if err != nil {
		return Reservation{}, false, err
	}
	if r.Intent != in.Intent {
		return r, false, ErrConflict
	}
	if r.State == StateInvoking && r.AttemptOwner != l.owner && staleAttempt(r.AttemptStartedAt) {
		if err := l.append(ledgerLine{V: 1, Op: "park_stale", Scope: in.Scope, Intent: r.Intent,
			OutcomeNote: "invocation owner disappeared"}); err != nil {
			return Reservation{}, false, err
		}
		r, err = l.getLocked(ctx, in.Scope)
		if err != nil {
			return Reservation{}, false, err
		}
	}
	return r, false, nil
}

// ReleaseReserved removes a reservation that provably produced no external
// side effect (state reserved: Invoking was never committed). It is the cleanup
// path for a definitive refusal discovered after Reserve; invoking and later
// states are never released here.
func (l *Ledger) ReleaseReserved(ctx context.Context, scope, intent string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	row := l.rows[scope]
	if row == nil || row.Intent != intent || row.State != StateReserved {
		return fmt.Errorf("release refused")
	}
	if err := l.append(ledgerLine{V: 1, Op: "release", Scope: scope, Intent: intent}); err != nil {
		return err
	}
	return nil
}

// getLocked returns a scope's folded state. Callers hold l.mu.
func (l *Ledger) getLocked(_ context.Context, scope string) (Reservation, error) {
	row := l.rows[scope]
	if row == nil {
		return Reservation{}, fmt.Errorf("reservation missing")
	}
	return Reservation{
		Intent: row.Intent, State: row.State, CardID: row.CardID, Reply: row.Reply,
		AttemptOwner: row.AttemptOwner, AttemptStartedAt: row.AttemptStartedAt,
		AttemptFingerprint: row.AttemptFingerprint, OutcomeNote: row.OutcomeNote,
	}, nil
}

// Get returns a scope's folded state.
func (l *Ledger) Get(ctx context.Context, scope string) (Reservation, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.getLocked(ctx, scope)
}

// Invoking must be durably committed before starting any external side effect.
// No timeout or process restart can transition invoking back to reserved.
func (l *Ledger) Invoking(ctx context.Context, scope, intent, fingerprint string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	row := l.rows[scope]
	if row == nil || row.Intent != intent || row.State != StateReserved {
		return fmt.Errorf("reservation transition refused")
	}
	return l.append(ledgerLine{V: 1, Op: "invoking", Scope: scope, Intent: intent,
		AttemptOwner: l.owner, AttemptStartedAt: time.Now().Unix(), AttemptFingerprint: fingerprint})
}

// Commit is permitted only after the caller has independently verified an exact
// destination readback; it stores the reply that every replay of this scope
// must return. This method itself does not verify the card.
func (l *Ledger) Commit(ctx context.Context, scope, intent, cardID, reply string) error {
	if cardID == "" || reply == "" {
		return errors.New("card id and reply required")
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	row := l.rows[scope]
	if row == nil || row.Intent != intent || row.State != StateInvoking {
		return fmt.Errorf("reservation transition refused")
	}
	return l.append(ledgerLine{V: 1, Op: "commit", Scope: scope, Intent: intent, CardID: cardID, Reply: reply})
}

// MarkUnknown parks an uncertain invocation. It never authorizes a retry.
func (l *Ledger) MarkUnknown(ctx context.Context, scope, intent, note string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	row := l.rows[scope]
	if row == nil || row.Intent != intent || row.State != StateInvoking {
		return fmt.Errorf("reservation transition refused")
	}
	return l.append(ledgerLine{V: 1, Op: "unknown", Scope: scope, Intent: intent, OutcomeNote: note})
}

// MarkRefused records a provably zero-side-effect destination refusal (the
// destination answered a refusal AND the authorized lookup confirmed no
// receipt and no card for the key). It is terminal: a retry returns the
// stored refusal until a human re-arms it.
func (l *Ledger) MarkRefused(ctx context.Context, scope, intent, note string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	row := l.rows[scope]
	if row == nil || row.Intent != intent || row.State != StateInvoking {
		return fmt.Errorf("reservation transition refused")
	}
	return l.append(ledgerLine{V: 1, Op: "refused", Scope: scope, Intent: intent, OutcomeNote: note})
}

// Outstanding counts this target's unfinished reservations (reserved plus
// invoking) for the grant-level outstanding-work bound.
func (l *Ledger) Outstanding(ctx context.Context, agent, realm, board string) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, row := range l.rows {
		if row.Agent == agent && row.Realm == realm && row.Board == board &&
			(row.State == StateReserved || row.State == StateInvoking) {
			n++
		}
	}
	return n, nil
}

// QuarantineBoard marks a destination board as incident: uniqueness or intent
// verification failed there, and every write to it is refused until a human
// clears the quarantine record (by operator action on the ledger file).
func (l *Ledger) QuarantineBoard(ctx context.Context, board, reason string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.append(ledgerLine{V: 1, Op: "quarantine", Board: board, Reason: reason, Since: time.Now().Unix()})
}

// Quarantined reports a board's quarantine record.
func (l *Ledger) Quarantined(ctx context.Context, board string) (bool, string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if q := l.boards[board]; q != nil {
		return true, q.Reason, nil
	}
	return false, "", nil
}
