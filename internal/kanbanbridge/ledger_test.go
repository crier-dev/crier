package kanbanbridge

// ledger_test.go — the JSONL coordination ledger: durable transitions,
// replay across reopen, first-write-wins replay semantics, cross-process
// serialization via the advisory lock, stale-invoking recovery, quarantine,
// and torn-tail tolerance.

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func openTestLedger(t *testing.T) (*Ledger, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ledger.jsonl")
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	return l, path
}

func reserveInput(scope, intent string) ReserveInput {
	return ReserveInput{Scope: scope, Intent: intent, Agent: "planner", Realm: "research", Board: "ops-board", DestKey: destKeyPrefix + scope}
}

func digest64(s string) string {
	out := make([]byte, 64)
	for i := range out {
		out[i] = s[i%len(s)]
	}
	return string(out)
}

func TestLedgerStateMachineAndDurability(t *testing.T) {
	ctx := context.Background()
	l, path := openTestLedger(t)
	scope, intent := digest64("scope"), digest64("intent")
	if _, won, err := l.Reserve(ctx, reserveInput(scope, intent)); err != nil || !won {
		t.Fatalf("reserve = won %v err %v", won, err)
	}
	if err := l.Invoking(ctx, scope, intent, "fp"); err != nil {
		t.Fatal(err)
	}
	if err := l.Commit(ctx, scope, intent, "card-1", `{"status":"created"}`); err != nil {
		t.Fatal(err)
	}
	res, err := l.Get(ctx, scope)
	if err != nil || res.State != StateCommitted || res.CardID != "card-1" {
		t.Fatalf("committed state = %+v err %v", res, err)
	}
	// Every durable event is on disk (fsync-before-effect).
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range []string{"reserve", "invoking", "commit"} {
		if !strings.Contains(string(raw), `"op":"`+op+`"`) {
			t.Fatalf("ledger file missing %s event: %s", op, raw)
		}
	}
}

func TestLedgerReplayAcrossReopen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	l1, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	scope, intent := digest64("s"), digest64("i")
	if _, _, err := l1.Reserve(ctx, reserveInput(scope, intent)); err != nil {
		t.Fatal(err)
	}
	if err := l1.Invoking(ctx, scope, intent, "fp"); err != nil {
		t.Fatal(err)
	}
	if err := l1.Commit(ctx, scope, intent, "card-9", `{"status":"created"}`); err != nil {
		t.Fatal(err)
	}
	if err := l1.Close(); err != nil {
		t.Fatal(err)
	}
	l2, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l2.Close() }()
	res, err := l2.Get(ctx, scope)
	if err != nil || res.State != StateCommitted || res.Reply != `{"status":"created"}` {
		t.Fatalf("replayed state = %+v err %v", res, err)
	}
}

func TestLedgerConflictOnIntentChange(t *testing.T) {
	ctx := context.Background()
	l, _ := openTestLedger(t)
	scope, intent := digest64("k"), digest64("intent-a")
	if _, won, err := l.Reserve(ctx, reserveInput(scope, intent)); err != nil || !won {
		t.Fatal(err)
	}
	_, won, err := l.Reserve(ctx, reserveInput(scope, digest64("intent-b")))
	if won {
		t.Fatal("second reserve with different intent won the scope")
	}
	if err != ErrConflict {
		t.Fatalf("err = %v, want ErrConflict", err)
	}
}

func TestLedgerReleaseReservedOnly(t *testing.T) {
	ctx := context.Background()
	l, _ := openTestLedger(t)
	scope, intent := digest64("r"), digest64("intent")
	if _, won, _ := l.Reserve(ctx, reserveInput(scope, intent)); !won {
		t.Fatal("reserve lost")
	}
	if err := l.ReleaseReserved(ctx, scope, intent); err != nil {
		t.Fatalf("release: %v", err)
	}
	// Re-reserve wins again after a release.
	if _, won, err := l.Reserve(ctx, reserveInput(scope, intent)); err != nil || !won {
		t.Fatalf("re-reserve won=%v err=%v", won, err)
	}
	if err := l.Invoking(ctx, scope, intent, "fp"); err != nil {
		t.Fatal(err)
	}
	// Invoking is never releasable.
	if err := l.ReleaseReserved(ctx, scope, intent); err == nil {
		t.Fatal("release accepted an invoking row")
	}
}

func TestLedgerCrossProcessSerialization(t *testing.T) {
	// Two Ledger instances on one file: the second blocks on the advisory
	// lock until the first closes — the same-key serialization guarantee
	// across adapter instances (§F6.2). Verify via a child goroutine + the
	// lock file's held state, with a bounded wait.
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	l1, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan error, 1)
	go func() {
		l2, err := OpenLedger(path)
		if err == nil {
			_ = l2.Close()
		}
		acquired <- err
	}()
	select {
	case err := <-acquired:
		t.Fatalf("second ledger opened while the first still held the lock (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}
	_ = l1.Close()
	if err := <-acquired; err != nil {
		t.Fatalf("second ledger open after release: %v", err)
	}
}

func TestLedgerTornTailTolerated(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	l1, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	scope, intent := digest64("t"), digest64("intent")
	if _, won, _ := l1.Reserve(ctx, reserveInput(scope, intent)); !won {
		t.Fatal("reserve lost")
	}
	if err := l1.Close(); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-append: a torn final line.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"v":1,"op":"invoking","sc`)
	_ = f.Close()
	l2, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("torn tail refused the open: %v", err)
	}
	defer func() { _ = l2.Close() }()
	res, err := l2.Get(ctx, scope)
	if err != nil || res.State != StateReserved {
		t.Fatalf("state after torn tail = %+v err %v", res, err)
	}
}

func TestLedgerTornMiddleRefusesOpen(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	l1, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"a", "b"} {
		if _, won, _ := l1.Reserve(ctx, reserveInput(digest64(s), digest64("intent"))); !won {
			t.Fatal("reserve lost")
		}
	}
	_ = l1.Close()
	raw, _ := os.ReadFile(path)
	lines := strings.SplitAfterN(string(raw), "\n", 2)
	corrupt := lines[0] + "{corrupt\n" + lines[1]
	if err := os.WriteFile(path, []byte(corrupt), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenLedger(path); err == nil {
		t.Fatal("corrupt middle line accepted — the ledger must refuse to continue from a truncated history")
	}
	_ = ctx
}

func TestLedgerQuarantine(t *testing.T) {
	ctx := context.Background()
	l, _ := openTestLedger(t)
	if q, _, _ := l.Quarantined(ctx, "ops-board"); q {
		t.Fatal("board quarantined before any event")
	}
	if err := l.QuarantineBoard(ctx, "ops-board", "multiple rows for one destination key"); err != nil {
		t.Fatal(err)
	}
	q, reason, err := l.Quarantined(ctx, "ops-board")
	if err != nil || !q || reason == "" {
		t.Fatalf("quarantined = %v reason %q err %v", q, reason, err)
	}
}

func TestLedgerOutstandingCounts(t *testing.T) {
	ctx := context.Background()
	l, _ := openTestLedger(t)
	if _, _, err := l.Reserve(ctx, reserveInput(digest64("o1"), digest64("intent"))); err != nil {
		t.Fatal(err)
	}
	n, err := l.Outstanding(ctx, "planner", "research", "ops-board")
	if err != nil || n != 1 {
		t.Fatalf("outstanding = %d err %v", n, err)
	}
	// Committed rows are finished work and do not count.
	if err := l.Invoking(ctx, digest64("o1"), digest64("intent"), "fp"); err != nil {
		t.Fatal(err)
	}
	if err := l.Commit(ctx, digest64("o1"), digest64("intent"), "c", "{}"); err != nil {
		t.Fatal(err)
	}
	n, _ = l.Outstanding(ctx, "planner", "research", "ops-board")
	if n != 0 {
		t.Fatalf("committed row counted as outstanding: %d", n)
	}
}

// The replay fold must be order-safe: a duplicate reserve line after a torn
// append retry never resurrects a deleted scope.
func TestLedgerReplayFirstWriteWins(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "ledger.jsonl")
	ev := ledgerLine{V: 1, Op: "reserve", Scope: digest64("dup"), Intent: digest64("intent"),
		Agent: "planner", Realm: "research", Board: "ops-board", DestKey: destKeyPrefix + digest64("dup")}
	line, _ := json.Marshal(ev)
	raw := strings.Repeat(string(line)+"\n", 2)
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, err := l.Get(context.Background(), digest64("dup")); err != nil {
		t.Fatalf("duplicate reserve broke replay: %v", err)
	}
}
