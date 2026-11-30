package harness

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/crier-dev/crier/internal/fabric"
)

// This file proves the three behaviour arms of the born-tagging spawn hook
// (CRIER-TAG-001) end to end against a hermetic httptest fabric and a REAL
// child process (the Go test binary re-exec helper pattern; no shell, no
// network beyond the loopback fake, no DuckBrain, no live DuckDB).

const childActionEnv = "CRIER_HARNESS_FABRIC_CHILD"

// TestMain dispatches the re-exec child actions. The child re-enters the
// test binary, sees its action marker, performs it and exits 0 — the parent
// test never recurses.
func TestMain(m *testing.M) {
	if action := os.Getenv(childActionEnv); action != "" {
		runChildAction(action)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// runChildAction is the child side: record its start instant and dump the
// env slice it was born with, then exit 0. A failure exits 1 so the parent's
// receipt shows a red child instead of a silent one.
func runChildAction(action string) {
	if action != "start-marker" {
		os.Exit(1)
	}
	marker := os.Getenv("CRIER_CHILD_MARKER")
	if marker == "" {
		os.Exit(1)
	}
	start := strconv.FormatInt(time.Now().UnixNano(), 10)
	if err := os.WriteFile(marker, []byte("child_started_ns="+start+"\n"), 0o644); err != nil {
		os.Exit(1)
	}
	if envOut := os.Getenv("CRIER_CHILD_ENVOUT"); envOut != "" {
		tag, ok := os.LookupEnv(fabric.TagsEnv)
		if !ok {
			tag = "UNSET"
		}
		body := "MEMORY_FABRIC_TAGS=" + tag + "\n" +
			"HAS_PATH=" + strconv.FormatBool(os.Getenv("PATH") != "") + "\n" +
			"BASE_SENTINEL=" + os.Getenv("CRIER_BASE_SENTINEL") + "\n"
		if err := os.WriteFile(envOut, []byte(body), 0o644); err != nil {
			os.Exit(1)
		}
	}
}

// childSpec builds the ExecSpec for a re-exec helper child that runs with
// whatever env the parent hands it (nil = inherit, exactly the semantics of
// a nil exec.Cmd.Env).
func childSpec(env []string) ExecSpec {
	return ExecSpec{
		Path: os.Args[0],
		Env:  env,
	}
}

// fakeFabricServer answers the declare and write verbs; the binding write
// handler records (through pointers, so the parent reads the values after the
// spawn) the wall-clock instant it was SERVED and whether the child's marker
// file already existed at that instant (an order proof that does not depend
// on clock reading).
func fakeFabricServer(t *testing.T) (served *int64, probe *markerProbe, reqLog *probeRequestLog, url string) {
	t.Helper()
	probe = &markerProbe{}
	stamp := int64(0)
	served = &stamp // the pointer is fixed before return; the handler writes the value
	requestLog := &probeRequestLog{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestLog.mu.Lock()
		requestLog.seen = append(requestLog.seen, r.Method+" "+r.URL.Path)
		requestLog.mu.Unlock()
		if !strings.HasSuffix(r.URL.Path, "/declare") &&
			strings.Contains(r.URL.Path, "/tables/"+fabric.BindingTable+"/") {
			stamp = time.Now().UnixNano()
			if marker := os.Getenv("CRIER_CHILD_MARKER"); marker != "" {
				if _, err := os.Stat(marker); err == nil {
					probe.childAlreadyStarted = true
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"outcome":"inserted"}`))
	}))
	t.Cleanup(srv.Close)
	return served, probe, requestLog, srv.URL
}

// markerProbe carries the "was the child already running when the binding
// write landed?" answer across the server boundary.
type markerProbe struct {
	childAlreadyStarted bool
}

// probeRequestLog records the requests the fake saw (diagnostics).
type probeRequestLog struct {
	mu   sync.Mutex
	seen []string
}

func enabledConfig(baseURL string) *fabric.Config {
	return &fabric.Config{
		BaseURL:     baseURL,
		APIKeyEnv:   "CRIER_FABRIC_TEST_KEY",
		Namespace:   "fabric",
		Timeout:     5 * time.Second,
		MaxAttempts: 2,
	}
}

func validScope(cfg *fabric.Config) *FabricScope {
	return &FabricScope{
		SessionID: "sess-spawn-001",
		Project:   "crier",
		TaskID:    "tag-001",
		Mode:      "live",
		Config:    cfg,
	}
}

func readHarnessFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

// --- (a) ordering: the binding write is SERVED before the child starts ----

func TestFabricBindingWriteCompletesBeforeChildStart(t *testing.T) {
	// The child touches the marker as its FIRST action; the fake fabric
	// records the instant the binding write was served. Same host clock, so
	// write < child-start is the exact ordering assertion.
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "child-started.marker")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", marker)
	t.Setenv("CRIER_FABRIC_TEST_KEY", "test-key")

	servedStamp, probe, reqLog, url := fakeFabricServer(t)

	spec := childSpec(nil)
	spec.Dir = tmp
	spec.Fabric = validScope(enabledConfig(url))
	res := RunCommand(context.Background(), spec, 30*time.Second)
	if res.ExitCode != 0 || res.StartError != "" {
		t.Fatalf("child did not run cleanly: %+v", res)
	}
	body := readHarnessFile(t, marker)
	childNs, err := strconv.ParseInt(
		strings.TrimPrefix(strings.TrimSpace(strings.Split(body, "\n")[0]), "child_started_ns="), 10, 64)
	if err != nil {
		t.Fatalf("parse child start: %v (marker %q)", err, body)
	}
	if servedStamp == nil {
		reqLog.mu.Lock()
		seen := append([]string{}, reqLog.seen...)
		reqLog.mu.Unlock()
		t.Fatalf("binding write never served; requests seen: %v; result: %+v stderr-tail=%q", seen, res, string(res.Stderr))
	}
	if *servedStamp >= childNs {
		t.Fatalf("ordering law violated: binding write served at %d, child already started at %d", *servedStamp, childNs)
	}
	if probe.childAlreadyStarted {
		t.Fatalf("ordering law violated: the child's marker file already existed when the binding write was served")
	}
	if got := res.FabricDegraded; got != "" {
		t.Fatalf("tagged spawn must not degrade: %q", got)
	}
}

// --- (b) the child is born with MEMORY_FABRIC_TAGS ------------------------

func TestFabricTagsOnChildEnvironment(t *testing.T) {
	tmp := t.TempDir()
	envOut := filepath.Join(tmp, "child-env.txt")
	t.Setenv("CRIER_FABRIC_TEST_KEY", "test-key")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", filepath.Join(tmp, "unused.marker"))
	t.Setenv("CRIER_CHILD_ENVOUT", envOut)

	_, _, _, url := fakeFabricServer(t)

	// The child inherits the parent env (nil spec.Env) — inheritance
	// semantics preserved, the tag appended on top.
	spec := childSpec(nil)
	spec.Dir = tmp
	spec.Fabric = &FabricScope{
		SessionID: "sess-spawn-002",
		Project:   "crier",
		TaskID:    "tag-002",
		Mode:      "live",
		Config:    enabledConfig(url),
	}
	res := RunCommand(context.Background(), spec, 30*time.Second)
	if res.ExitCode != 0 {
		t.Fatalf("child failed: %+v", res)
	}
	lines := map[string]string{}
	for _, line := range strings.Split(readHarnessFile(t, envOut), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok && k != "" {
			lines[k] = v
		}
	}
	want := "mode=live;project=crier;session=sess-spawn-002;task=tag-002"
	if lines["MEMORY_FABRIC_TAGS"] != want {
		t.Fatalf("child born with MEMORY_FABRIC_TAGS=%q, want %q", lines["MEMORY_FABRIC_TAGS"], want)
	}
	if lines["HAS_PATH"] != "true" {
		t.Fatalf("nil-spec.Env inheritance lost PATH: %v", lines)
	}
	if got := res.FabricDegraded; got != "" {
		t.Fatalf("tagged spawn must not degrade: %q", got)
	}
}

// --- (c) incomplete identity refuses: no child process starts ------------

func TestFabricIncompleteIdentityRefusesSpawn(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "must-not-be-written.marker")
	t.Setenv("CRIER_FABRIC_TEST_KEY", "test-key")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", marker)

	_, _, _, url := fakeFabricServer(t)

	for name, mutate := range map[string]func(*FabricScope){
		"blank task":    func(s *FabricScope) { s.TaskID = "" },
		"blank project": func(s *FabricScope) { s.Project = "" },
		"blank session": func(s *FabricScope) { s.SessionID = "" },
	} {
		t.Run(name, func(t *testing.T) {
			scope := validScope(enabledConfig(url))
			mutate(scope)
			spec := childSpec(nil)
			spec.Dir = tmp
			spec.Fabric = scope
			res := RunCommand(context.Background(), spec, 30*time.Second)
			if res.ExitCode != -1 {
				t.Fatalf("refused spawn must report ExitCode -1, got %d", res.ExitCode)
			}
			if !strings.Contains(res.StartError, "fabric spawn refused") ||
				!strings.Contains(res.StartError, "fabric identity unresolved") {
				t.Fatalf("refusal not named on the result: %q", res.StartError)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("a child process started for an incomplete identity")
			}
		})
	}

	// The refusal is also typed at the hook layer: errors.As through
	// ErrSpawnRefused to fabric.IdentityError, naming the blank field.
	scope := validScope(enabledConfig(url))
	scope.TaskID = "   "
	_, err := applyFabricScope(context.Background(), scope)
	if !errors.Is(err, ErrSpawnRefused) {
		t.Fatalf("hook error does not carry ErrSpawnRefused: %v", err)
	}
	var idErr *fabric.IdentityError
	if !errors.As(err, &idErr) || idErr.Field != "task_id" {
		t.Fatalf("refusal does not name the blank field: %v", err)
	}
}

// --- (d) unreachable fabric: child runs UNTAGGED, reason on the result ---

func TestFabricUnreachableDegradesUntagged(t *testing.T) {
	tmp := t.TempDir()
	envOut := filepath.Join(tmp, "child-env.txt")
	t.Setenv("CRIER_FABRIC_TEST_KEY", "test-key")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", filepath.Join(tmp, "ran.marker"))
	t.Setenv("CRIER_CHILD_ENVOUT", envOut)

	spec := childSpec(nil)
	spec.Dir = tmp
	// A closed loopback port: unreachable, bounded attempts, tiny timeout.
	spec.Fabric = &FabricScope{
		SessionID: "sess-spawn-003",
		Project:   "crier",
		TaskID:    "tag-003",
		Mode:      "live",
		Config: &fabric.Config{
			BaseURL:     "http://127.0.0.1:1",
			APIKeyEnv:   "CRIER_FABRIC_TEST_KEY",
			Timeout:     time.Second,
			MaxAttempts: 1,
		},
	}
	res := RunCommand(context.Background(), spec, 30*time.Second)
	if res.ExitCode != 0 {
		t.Fatalf("degraded spawn must still run the child, got %+v", res)
	}
	if res.FabricDegraded == "" || !strings.Contains(res.FabricDegraded, "unavailable") {
		t.Fatalf("degraded reason missing from the result: %+v", res)
	}
	if body := readHarnessFile(t, envOut); !strings.Contains(body, "MEMORY_FABRIC_TAGS=UNSET") {
		t.Fatalf("untagged child carries the tag env: %s", body)
	}
}

// --- (e) fabric disabled: behaviour unchanged from the baseline ----------

func TestFabricDisabledUnchangedBehaviour(t *testing.T) {
	tmp := t.TempDir()
	envOut := filepath.Join(tmp, "child-env.txt")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", filepath.Join(tmp, "ran.marker"))
	t.Setenv("CRIER_CHILD_ENVOUT", envOut)
	t.Setenv("CRIER_BASE_SENTINEL", "present")

	cases := map[string]*FabricScope{
		"nil scope":             nil,
		"disabled config (nil)": {SessionID: "s", Project: "p", TaskID: "t", Config: nil},
		"disabled config (blank)": {SessionID: "s", Project: "p", TaskID: "t",
			Config: &fabric.Config{BaseURL: "", APIKeyEnv: "CRIER_FABRIC_TEST_KEY", MaxAttempts: 3, Timeout: time.Second}},
	}
	for name, scope := range cases {
		t.Run(name, func(t *testing.T) {
			spec := childSpec(nil)
			spec.Dir = tmp
			spec.Fabric = scope
			res := RunCommand(context.Background(), spec, 30*time.Second)
			if res.ExitCode != 0 {
				t.Fatalf("child failed: %+v", res)
			}
			if res.FabricDegraded != "" {
				t.Fatalf("disabled config must not degrade: %q", res.FabricDegraded)
			}
			body := readHarnessFile(t, envOut)
			if !strings.Contains(body, "MEMORY_FABRIC_TAGS=UNSET") {
				t.Fatalf("baseline env must carry no tag variable: %s", body)
			}
			if !strings.Contains(body, "HAS_PATH=true") {
				t.Fatalf("env inheritance changed by the disabled hook: %s", body)
			}
		})
	}
}

// The hook is opt-in at the type level: a caller that never sets Fabric
// compiles against today's ExecSpec shape and behaves identically.
func TestFabricZeroValueScopeMeansUntagged(t *testing.T) {
	tmp := t.TempDir()
	marker := filepath.Join(tmp, "ran.marker")
	t.Setenv(childActionEnv, "start-marker")
	t.Setenv("CRIER_CHILD_MARKER", marker)

	spec := childSpec(nil)
	spec.Dir = tmp
	res := RunCommand(context.Background(), spec, 30*time.Second)
	if res.ExitCode != 0 || res.FabricDegraded != "" {
		t.Fatalf("plain spawn changed behaviour: %+v", res)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("child never ran: %v", err)
	}
}

// The wire contract between the hook and the fake stays visible in package
// scope: the write payload shape asserted once, here, so the harness test
// does not re-derive it.
func TestFabricWritePayloadFromHook(t *testing.T) {
	t.Setenv("CRIER_FABRIC_TEST_KEY", "test-key")
	var mu sync.Mutex
	var writeBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/tables/"+fabric.BindingTable+"/") &&
			!strings.HasSuffix(r.URL.Path, "/declare") {
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			writeBody = raw
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"outcome":"inserted"}`))
	}))
	t.Cleanup(srv.Close)

	if _, err := applyFabricScope(context.Background(), validScope(enabledConfig(srv.URL))); err != nil {
		t.Fatalf("hook: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(writeBody) == 0 {
		t.Fatalf("hook issued no binding write")
	}
	var row map[string]any
	if err := json.Unmarshal(writeBody, &row); err != nil {
		t.Fatalf("write body: %v", err)
	}
	if row["project"] != "crier" || row["task_id"] != "tag-001" || row["session_id"] != "sess-spawn-001" {
		t.Fatalf("unexpected identity in the binding row: %s", writeBody)
	}
}
