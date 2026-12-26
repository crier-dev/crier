// docsclaims_test.go — CR-GAP-055: the claim-executing docs gate.
//
// The OpenAPI spec has a drift gate (TestOpenAPIDocsSpec) and never drifts; prose
// docs have nothing executing them, so they drift. This file executes the prose
// claims declared in docs/claims.yaml: every anchor must still appear in its doc,
// every route claim is probed live, every default is compared against the imported
// production constant, and every count is re-measured from source. A doc edit that
// removes or rewrites a claimed line now FAILS the build instead of shipping.
//
// CR-GAP-062 adds the recipe-replay detector: a doc block opened by a
// <!-- doccheck --> marker must carry at least one "curl … # -> NNN" step, and
// every step is EXECUTED in order against the booted server with its claimed
// status asserted — a documented HTTP recipe can no longer drift unwatched.
//
// The detector is factored so it accepts a claim set + probe functions; the negative
// control (TestDocsClaimsDetectorNegativeControl) drives the SAME detector against a
// synthetic claim set on every CI run, proving the detector is alive.
//
// docs/*.md rewrites are later ticks (docs-sweep T2+); this tick lands the gate only.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/crier-dev/crier/config"
	"github.com/crier-dev/crier/internal/detect"
	"github.com/crier-dev/crier/internal/mcp"
	"github.com/crier-dev/crier/internal/mesh"
	"github.com/crier-dev/crier/internal/registry"

	"github.com/gorilla/websocket"
)

// docsClaimsProbeAgent is the identity the gate registers on the booted server and
// substitutes for every "{...}" placeholder when probing route paths live.
const docsClaimsProbeAgent = "docsclaims-probe"

// docsClaimsWebhookProbeAgent and docsClaimsTTLProbeAgent are the identities the
// CR-GAP-062 xfail probes drive (webhook default delivery mode, ttl_seconds).
// docsClaimsNeverExpiresProbeAgent is the identity the DF-CRIER-182 claim
// drives: a ttl_seconds=0 delivery whose RAW expires_at value is the
// measurement.
const (
	docsClaimsWebhookProbeAgent      = "docsclaims-webhook-probe"
	docsClaimsTTLProbeAgent          = "docsclaims-ttl-probe"
	docsClaimsNeverExpiresProbeAgent = "docsclaims-never-expires-probe"
	// docsClaimsTargetProbeAgent is the identity the DF-CRIER-175 claim drives:
	// a webhook-configured agent whose outbound POST must name it as the target.
	docsClaimsTargetProbeAgent = "docsclaims-target-probe"
	// docsClaimsSenderProbeAgent is the identity the DF-CRIER-11 claim drives:
	// a webhook-configured agent that receives a delivery naming an explicit
	// sender, so the probe can inspect the `crier.sender` JSON TOKEN TYPE of the
	// POST the booted server made.
	docsClaimsSenderProbeAgent = "docsclaims-sender-probe"
	// docsClaimsGhostProbeAgent is the identity the DF-CRIER-16 precedence claim
	// drives, and it is NEVER registered on the booted server: the agent-scoped
	// signing gate checks the signature trio's PRESENCE first, then whether the
	// agent EXISTS, then the timestamp window, then the signature — so this id
	// must reach the existence check and answer 404 "agent not found". Pointed
	// at a registered id (docsClaimsProbeAgent) the identical probe measures the
	// 401 arm instead.
	docsClaimsGhostProbeAgent = "docsclaims-ghost-probe"
	// docsClaimsWebhookStrictProbe is the identity the CR-GAP-065 webhook
	// strictness probes try to register with a MALFORMED webhook object.
	// Every attempt is refused with 400 and registers nothing, so the id
	// never exists and the probe is repeatable run after run.
	docsClaimsWebhookStrictProbe = "docsclaims-webhook-strict-probe"
	// docsClaimsUnheldCapability is the capability the CR-FEAT-026 probe dials
	// (STATUS-CAPABILITY-UNHELD-404). No agent the gate registers advertises it,
	// so the capability is genuinely unheld and the probe is repeatable run
	// after run — the booted registry holds only the probe identities below.
	docsClaimsUnheldCapability = "docsclaims-unheld-capability"
)

// ---------- claims file shape (mirrors docs/claims.yaml) ----------

type claimsFile struct {
	IgnorePaths []string   `yaml:"ignore_paths"`
	Claims      []docClaim `yaml:"claims"`
}

type docClaim struct {
	ID     string  `yaml:"id"`
	Kind   string  `yaml:"kind"`
	Doc    string  `yaml:"doc"`
	Quote  string  `yaml:"quote"`
	Expect any     `yaml:"expect"`
	XFail  *string `yaml:"xfail"`
}

// ---------- detector ----------

// probeSet is the detector's single seam: every fact it needs comes from these
// functions, so the same detector runs against the live server in TestDocsClaims and
// against stubs in the negative control.
type probeSet struct {
	readDoc      func(doc string) (string, error)   // current text of a doc (path relative to repo root)
	scanPaths    func(doc string) ([]string, error) // path-looking tokens in a doc
	probeRoute   func(path string) (int, error)     // live HTTP status for a route path
	probeStatus  func(claimID string) (int, error)  // live status for an id-keyed status claim
	probeDefault func(claimID string) (any, error)  // live production default for an id-keyed claim
	probeCount   func(claimID string) (any, error)  // value re-measured from source for an id-keyed claim
}

// claimResult is one failed claim check (or scanned path). Every message names the
// claim id, doc, quote, expected and observed.
type claimResult struct {
	claim docClaim
	kind  string
	msg   string
}

func (p probeSet) unknown(kind string) error {
	return fmt.Errorf("no %s probe configured for the claim set", kind)
}

// verifyAnchors: every claim's quote must still appear in its doc. This is what
// makes a doc edit fail the gate — even for xfail claims, whose anchor must hold.
func (p probeSet) verifyAnchors(set claimsFile) []claimResult {
	if p.readDoc == nil {
		return []claimResult{{kind: "anchor", msg: p.unknown("readDoc").Error()}}
	}
	var res []claimResult
	for _, c := range set.Claims {
		text, err := p.readDoc(c.Doc)
		if err != nil {
			res = append(res, claimResult{claim: c, kind: "anchor", msg: fmt.Sprintf(
				"claim %s: cannot read doc %s: %v", c.ID, c.Doc, err)})
			continue
		}
		if !strings.Contains(text, c.Quote) {
			res = append(res, claimResult{claim: c, kind: "anchor", msg: fmt.Sprintf(
				"claim %s: anchor missing: doc=%s quote=%q expected=%v observed=absent (the doc line carrying this claim was edited or removed)",
				c.ID, c.Doc, c.Quote, c.Expect)})
		}
	}
	return res
}

// pathTokenRE matches path-looking tokens. The preceding character is validated
// manually (RE2 has no lookbehind) to skip HTML closing tags, URLs, and
// "word/path" prose.
var pathTokenRE = regexp.MustCompile(`/[A-Za-z0-9{][A-Za-z0-9._~/{}\-]*`)

func isWordish(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9') ||
		b == '_' || b == ':' || b == '/' || b == '.' || b == '-' || b == '<'
}

// defaultScanPaths is the real doc scanner: deduped path-looking tokens, trailing
// punctuation stripped.
func defaultScanPaths(docText string) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range pathTokenRE.FindAllStringIndex(docText, -1) {
		if m[0] > 0 && isWordish(docText[m[0]-1]) {
			continue
		}
		tok := strings.TrimRight(docText[m[0]:m[1]], ".,);:!?'\"`*|")
		if tok == "/" || seen[tok] {
			continue
		}
		seen[tok] = true
		out = append(out, tok)
	}
	return out
}

// verifyRoutesAndScanned: (a) every kind=route claim probes non-404 live — per the
// gate rule, ONLY 404 is failure; 401/403/405/400/415 (and any other status) mean
// the route EXISTS; (b) kind=status claims run their id-keyed live probe; (c) every
// path-looking token a doc prints is either a live route, on ignore_paths, or a
// failure — nothing is silently skipped.
type routeProbeJob struct {
	path  string
	claim *docClaim
	doc   string
}

type routeProbeResult struct {
	status int
	err    error
}

// probeRoutes runs independent GET probes with a bounded worker pool. Results stay
// in input order so diagnostics are deterministic even though requests overlap.
func probeRoutes(probe func(string) (int, error), jobs []routeProbeJob) []routeProbeResult {
	results := make([]routeProbeResult, len(jobs))
	if len(jobs) == 0 {
		return results
	}
	// Claims and scanned paths often name the same route. Probe each unique path
	// once, then fan its result back out: this preserves every assertion while
	// avoiding duplicate concurrent hits on stateful GET handlers such as /metrics.
	unique := make([]string, 0, len(jobs))
	indices := make(map[string][]int, len(jobs))
	for i, job := range jobs {
		if _, ok := indices[job.path]; !ok {
			unique = append(unique, job.path)
		}
		indices[job.path] = append(indices[job.path], i)
	}
	probed := make([]routeProbeResult, len(unique))
	// /metrics renders mutable process-wide series while ordinary requests update
	// them. Keep that endpoint out of the worker batch; all other route probes are
	// independent GETs and remain bounded-concurrent.
	var parallelPaths []int
	var metricsPaths []int
	for i, path := range unique {
		if path == "/metrics" {
			metricsPaths = append(metricsPaths, i)
		} else {
			parallelPaths = append(parallelPaths, i)
		}
	}
	const workers = 8
	count := workers
	if len(parallelPaths) < count {
		count = len(parallelPaths)
	}
	var next atomic.Int32
	var wg sync.WaitGroup
	if count > 0 {
		wg.Add(count)
		for i := 0; i < count; i++ {
			go func() {
				defer wg.Done()
				for {
					position := int(next.Add(1)) - 1
					if position >= len(parallelPaths) {
						return
					}
					idx := parallelPaths[position]
					probed[idx].status, probed[idx].err = probe(unique[idx])
				}
			}()
		}
		wg.Wait()
	}
	for _, idx := range metricsPaths {
		probed[idx].status, probed[idx].err = probe(unique[idx])
	}
	for idx, path := range unique {
		for _, jobIndex := range indices[path] {
			results[jobIndex] = probed[idx]
		}
	}
	return results
}

func TestProbeRoutesPreservesOrderAndBoundedConcurrency(t *testing.T) {
	const total = 24
	jobs := make([]routeProbeJob, total)
	for i := range jobs {
		jobs[i] = routeProbeJob{path: fmt.Sprintf("/route/%02d", i)}
	}
	var active, maxActive atomic.Int32
	results := probeRoutes(func(path string) (int, error) {
		current := active.Add(1)
		for {
			previous := maxActive.Load()
			if current <= previous || maxActive.CompareAndSwap(previous, current) {
				break
			}
		}
		time.Sleep(time.Millisecond)
		active.Add(-1)
		return len(path), nil
	}, jobs)
	if got := len(results); got != total {
		t.Fatalf("probe result count = %d, want %d", got, total)
	}
	if got := maxActive.Load(); got < 2 || got > 8 {
		t.Fatalf("maximum concurrent probes = %d, want bounded concurrency in [2, 8]", got)
	}
	for i, result := range results {
		want := len(jobs[i].path)
		if result.err != nil || result.status != want {
			t.Fatalf("result[%d] = (%d, %v), want (%d, nil)", i, result.status, result.err, want)
		}
	}
}

func (p probeSet) verifyRoutesAndScanned(set claimsFile) []claimResult {
	var res []claimResult
	var routeJobs []routeProbeJob
	for i := range set.Claims {
		c := &set.Claims[i]
		switch c.Kind {
		case "route":
			path, ok := c.Expect.(string)
			if !ok {
				res = append(res, claimResult{claim: *c, kind: "route", msg: fmt.Sprintf(
					"claim %s: expect must be a path string, got %T (%v)", c.ID, c.Expect, c.Expect)})
				continue
			}
			routeJobs = append(routeJobs, routeProbeJob{path: path, claim: c})
		case "status":
			status, err := p.probeStatus(c.ID)
			if err != nil {
				res = append(res, claimResult{claim: *c, kind: "status", msg: fmt.Sprintf(
					"claim %s [status]: doc=%s quote=%q expected=%v observed=probe error: %v",
					c.ID, c.Doc, c.Quote, c.Expect, err)})
				continue
			}
			if fmt.Sprint(status) != fmt.Sprint(c.Expect) {
				res = append(res, claimResult{claim: *c, kind: "status", msg: fmt.Sprintf(
					"claim %s [status]: doc=%s quote=%q expected=%v observed=%d",
					c.ID, c.Doc, c.Quote, c.Expect, status)})
			}
		}
	}

	// Scanned-path pass: every doc referenced by a claim is scanned for path-looking
	// tokens; each must be ignored or live. This catches doc edits that ADD a fake
	// route line (e.g. a curl example pointing at an endpoint that does not exist).
	if p.scanPaths != nil && p.probeRoute != nil {
		ignored := map[string]bool{}
		for _, path := range set.IgnorePaths {
			ignored[path] = true
		}
		docs := map[string]bool{}
		for _, c := range set.Claims {
			docs[c.Doc] = true
		}
		var docNames []string
		for doc := range docs {
			docNames = append(docNames, doc)
		}
		sort.Strings(docNames)
		for _, doc := range docNames {
			text, err := p.readDoc(doc)
			if err != nil {
				continue
			}
			cands, err := p.scanPaths(text)
			if err != nil {
				continue
			}
			for _, cand := range cands {
				if !ignored[cand] {
					routeJobs = append(routeJobs, routeProbeJob{path: cand, doc: doc})
				}
			}
		}
	}

	probed := probeRoutes(p.probeRoute, routeJobs)
	for i, job := range routeJobs {
		status, err := probed[i].status, probed[i].err
		if job.claim != nil {
			c := job.claim
			if err != nil {
				res = append(res, claimResult{claim: *c, kind: "route", msg: fmt.Sprintf(
					"claim %s [route]: doc=%s quote=%q expected=non-404 observed=probe error: %v",
					c.ID, c.Doc, c.Quote, err)})
				continue
			}
			if status == http.StatusNotFound {
				res = append(res, claimResult{claim: *c, kind: "route", msg: fmt.Sprintf(
					"claim %s [route]: doc=%s quote=%q expected=non-404 observed=404 (route %s is not registered)",
					c.ID, c.Doc, c.Quote, job.path)})
			}
			continue
		}
		if err == nil && status != http.StatusNotFound {
			continue
		}
		observe := fmt.Sprintf("%d", status)
		if err != nil {
			observe = "probe error: " + err.Error()
		}
		res = append(res, claimResult{kind: "route", msg: fmt.Sprintf(
			"scanned path %q in %s is neither a live route nor on ignore_paths: expected=live-or-ignored observed=%s (add it to ignore_paths only if it is NOT an API route)",
			job.path, job.doc, observe)})
	}
	return res
}

// verifyDefaults: every kind=default claim is compared against the LIVE production
// default imported from the real packages — never against a duplicated literal.
func (p probeSet) verifyDefaults(set claimsFile) []claimResult {
	var res []claimResult
	for _, c := range set.Claims {
		if c.Kind != "default" {
			continue
		}
		got, err := p.probeDefault(c.ID)
		if err != nil {
			res = append(res, claimResult{claim: c, kind: "default", msg: fmt.Sprintf(
				"claim %s [default]: doc=%s quote=%q expected=%v observed=probe error: %v",
				c.ID, c.Doc, c.Quote, c.Expect, err)})
			continue
		}
		if !reflect.DeepEqual(normalizeNum(got), normalizeNum(c.Expect)) {
			res = append(res, claimResult{claim: c, kind: "default", msg: fmt.Sprintf(
				"claim %s [default]: doc=%s quote=%q expected=%v observed=%v (the production default moved; update the doc or this claim)",
				c.ID, c.Doc, c.Quote, c.Expect, got)})
		}
	}
	return res
}

// verifyCounts: every kind=count claim is re-measured from source where measurable
// (openapi paths/operations, router registrations, Makefile threshold, live MCP
// tools/list); otherwise the number is pinned in the claim.
func (p probeSet) verifyCounts(set claimsFile) []claimResult {
	var res []claimResult
	for _, c := range set.Claims {
		if c.Kind != "count" {
			continue
		}
		got, err := p.probeCount(c.ID)
		if err != nil {
			res = append(res, claimResult{claim: c, kind: "count", msg: fmt.Sprintf(
				"claim %s [count]: doc=%s quote=%q expected=%v observed=probe error: %v",
				c.ID, c.Doc, c.Quote, c.Expect, err)})
			continue
		}
		if !reflect.DeepEqual(normalizeNum(got), normalizeNum(c.Expect)) {
			res = append(res, claimResult{claim: c, kind: "count", msg: fmt.Sprintf(
				"claim %s [count]: doc=%s quote=%q expected=%v observed=%v (doc and source disagree; one of them moved)",
				c.ID, c.Doc, c.Quote, c.Expect, got)})
		}
	}
	return res
}

// normalizeNum maps yaml-decoded ints (yaml.v3 gives int for small numbers) to a
// comparable shape regardless of the probe's concrete type (int, int64, float64).
func normalizeNum(v any) any {
	switch n := v.(type) {
	case int:
		return int64(n)
	case int64:
		return n
	case uint64:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return v
	}
}

// reportFindings fails the test on every non-xfail finding and logs xfail findings
// (their anchors were already checked by verifyAnchors).
func reportFindings(t *testing.T, res []claimResult) {
	for _, r := range res {
		if r.claim.XFail != nil {
			t.Logf("[xfail %s] %s", *r.claim.XFail, r.msg)
			continue
		}
		t.Errorf("%s", r.msg)
	}
}

// reportXPass flags claims that still carry an xfail but now HOLD live — the pin has
// been fixed and the xfail should be dropped from docs/claims.yaml.
func reportXPass(t *testing.T, set claimsFile, res []claimResult) {
	failed := map[string]bool{}
	for _, r := range res {
		failed[r.claim.ID] = true
	}
	for _, c := range set.Claims {
		if c.XFail != nil && !failed[c.ID] {
			t.Logf("[xfail %s] claim %s now HOLDS live — drop the xfail from docs/claims.yaml", *c.XFail, c.ID)
		}
	}
}

// ---------- repo-root + claims loading ----------

// resolveRepoRoot walks up from the working directory (cmd/server when running via
// `make docs-check`) until it finds docs/claims.yaml. The resolved path is part of
// every failure — never silently fall back to a wrong directory.
func resolveRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	dir := wd
	for {
		if fi, err := os.Stat(filepath.Join(dir, "docs", "claims.yaml")); err == nil && !fi.IsDir() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatalf("docs/claims.yaml not found from %s (walked to %s); run from the repo or cmd/server", wd, dir)
	return ""
}

func loadClaimsFile(t *testing.T, repoRoot string) claimsFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "claims.yaml"))
	if err != nil {
		t.Fatalf("read %s/docs/claims.yaml: %v", repoRoot, err)
	}
	var set claimsFile
	if err := yaml.Unmarshal(raw, &set); err != nil {
		t.Fatalf("parse %s/docs/claims.yaml: %v", repoRoot, err)
	}
	return set
}

// TestREADMEOpenAPIInventoryMatchesSpec pins the human-readable API inventory
// sentence to the canonical OpenAPI document. The existing COUNT-OPENAPI claims
// re-measure the source counts, while this check proves README's inventory line
// carries those same values; changing either count or the sentence shape fails.
func TestREADMEOpenAPIInventoryMatchesSpec(t *testing.T) {
	repoRoot := resolveRepoRoot(t)
	readme, err := os.ReadFile(filepath.Join(repoRoot, "README.md"))
	if err != nil {
		t.Fatalf("read README.md: %v", err)
	}
	spec, err := os.ReadFile(filepath.Join(repoRoot, "docs", "openapi.yaml"))
	if err != nil {
		t.Fatalf("read docs/openapi.yaml: %v", err)
	}
	var doc struct {
		Paths map[string]map[string]any `yaml:"paths"`
	}
	if err := yaml.Unmarshal(spec, &doc); err != nil {
		t.Fatalf("parse docs/openapi.yaml: %v", err)
	}
	if len(doc.Paths) == 0 {
		t.Fatal("docs/openapi.yaml declares no paths; inventory check would be vacuous")
	}
	methods := map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true, "trace": true}
	operations := 0
	for _, item := range doc.Paths {
		for method := range item {
			if methods[strings.ToLower(method)] {
				operations++
			}
		}
	}
	pattern := regexp.MustCompile(`documented as ([0-9]+) paths / ([0-9]+) operations in ` + "`docs/openapi\\.yaml`")
	matches := pattern.FindAllSubmatch(readme, -1)
	if len(matches) == 0 {
		t.Fatalf("README.md has no API inventory sentence matching %q", pattern.String())
	}
	for _, match := range matches {
		if got := string(match[1]); got != strconv.Itoa(len(doc.Paths)) {
			t.Errorf("README API path count = %s, docs/openapi.yaml = %d", got, len(doc.Paths))
		}
		if got := string(match[2]); got != strconv.Itoa(operations) {
			t.Errorf("README API operation count = %s, docs/openapi.yaml = %d", got, operations)
		}
	}
}

// ---------- booting the real server (mirrors TestOpenAPIServed exactly) ----------

// docsClaimsInstanceKey writes a fresh ed25519 instance key in the PEM form the
// opt-in federation peer store requires (registry.LoadEd25519PrivateKeyFile), and
// returns its path. The key is this test's own, under its temp dir — the gate
// never reads or writes a real relay's instance key.
func docsClaimsInstanceKey(t *testing.T) string {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate instance key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatalf("marshal instance key: %v", err)
	}
	path := filepath.Join(t.TempDir(), "self.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600); err != nil {
		t.Fatalf("write instance key: %v", err)
	}
	return path
}

// bootDocsClaimsServer boots the gate's DEFAULT-posture server: the enforcing
// configuration a default deployment runs, where INT-018's sender gate is ON.
func bootDocsClaimsServer(t *testing.T) (baseURL string, client *http.Client, sessionLogRoot string) {
	t.Helper()
	return bootDocsClaimsServerWith(t, nil)
}

// bootDocsClaimsServerWith boots a server with extra configuration applied on
// top of the standard fixtures. INT-018 uses it to provide the gate-OFF server a
// re-baselined recipe block declares in its own text ("CR_REQUIRE_AGENT_SIG=false
// ./bin/crier serve"): identical boot, one knob different, so a block whose
// subject is not sender proof keeps its verdicts measured instead of retargeted.
func bootDocsClaimsServerWith(t *testing.T, extra map[string]string) (baseURL string, client *http.Client, sessionLogRoot string) {
	t.Helper()

	// INT-CI-014: the boot reads its configuration through a per-test overlay
	// instead of mutating process env. The DEFAULT-* probes and the fixture
	// seeding can then observe the TRUE ambient environment while this server
	// runs an opt-in posture, and the test becomes parallel-safe. The boot
	// env block below is the same configuration the t.Setenv regime set.
	sessionLogRoot = t.TempDir()
	groupRoot := t.TempDir()
	detectDir := t.TempDir()
	bootEnv := map[string]string{
		"CR_AUTH_TOKEN":       "test-token",
		"CR_DATABASE_URL":     "",
		"DATABASE_URL":        "",
		"CRIER_DATABASE_URL":  "",
		"CR_SESSION_BACKEND":  "jsonl",
		"CR_SESSION_LOG_ROOT": sessionLogRoot,
		"CR_GROUP_ROOT":       groupRoot,
		// DF-CRIER-142: the README documents live paths GET /metrics and
		// GET /debug/pprof/ (both opt-in via CR_ENABLE_METRICS /
		// CR_ENABLE_PPROF, off by default). The docs claim these paths, so the
		// booted server must expose them for the route claims and the scanned
		// README path tokens to probe.
		"CR_ENABLE_METRICS": "true",
		"CR_ENABLE_PPROF":   "true",
		// INT-A2A-002: same rule for the opt-in A2A surface — the README documents
		// GET /.well-known/agent-card.json, so the booted server must expose it for
		// the ROUTE-A2A-AGENT-CARD route claim and the README path tokens. With the
		// switch OFF the path answers the router's 404; that half of the contract is
		// gated live in a2a_optin_test.go, against the default posture.
		//
		// The overlay carries the switch for the BOOT only: run() reads the
		// configuration exactly once at boot, while the DEFAULT-* claims are
		// probed by calling config.Load() on the AMBIENT environment at
		// assertion time — DEFAULT-A2A-ENABLED measures the value the README
		// prints, i.e. the UNSET posture. The overlay (unlike process env)
		// cannot leak into those probes by construction.
		"CR_A2A_ENABLED": "true",

		// CR-FEAT-030: the README and specs/DETECTION.md document the five
		// detection routes, which exist ONLY when CR_DETECT_ENABLED is on. Same
		// deal as the two opt-in surfaces above: the log is written into the
		// test's own temp dir, so the gate never touches a real one.
		"CR_DETECT_ENABLED": "true",
		"CR_DETECT_LOG":     filepath.Join(detectDir, "delivery.jsonl"),
		"CR_DETECT_KEY":     filepath.Join(detectDir, "delivery.key"),
	}

	// CR-CHAT-033: same rule for the opt-in dagger control surface — the
	// README documents the six /dagger routes, so the booted server must
	// expose them for the scanned README path tokens to probe. The executor is
	// a stub in this process (crier holds no executor by design, decision D18)
	// and the run-record store is the test's own temp dir, never a real one.
	// The watcher is off so nothing polls the stub on a timer. One run is
	// seeded under the probe id in TestDocsClaims so the README's
	// GET /dagger/runs/{id} token resolves to a LIVE record rather than to the
	// documented 404 for an unknown id.
	daggerStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"run_id":"` + docsClaimsProbeAgent + `","status":"running"}`))
	}))
	t.Cleanup(daggerStub.Close)
	bootEnv["CR_DAGGER_URL"] = daggerStub.URL
	bootEnv["CR_DAGGER_STORE_DIR"] = t.TempDir()
	bootEnv["CR_DAGGER_POLL_S"] = "0"

	// DF-CRIER-436: same rule for the opt-in instance peer store. The federation
	// spec documents GET/POST /fed/peers, PATCH /fed/peers/{id} and
	// POST /fed/handshake/start|finish, which exist ONLY when
	// CR_FED_RECORDS_FILE is set — unset keeps legacy signing/discovery and those
	// paths answer the router's 404, so the tokens scanned out of
	// specs/CHAT-FEDERATION.md could not be measured live. Both the record file
	// and this relay's own instance key stay in the test's own temp dir (never a
	// real one), and the store starts EMPTY with CR_FED_REQUIRE_PEER unset, so
	// the inbound posture every other claim observes is unchanged: peers=0,
	// token_only_accepted=true, and a keyless inbox POST is still FED_TOKEN_ONLY.
	bootEnv["CR_FED_SELF_KEY_FILE"] = docsClaimsInstanceKey(t)
	bootEnv["CR_FED_RECORDS_FILE"] = filepath.Join(t.TempDir(), "federation-peers.json")

	// t_75ef9d6f: same rule for the opt-in kanban card bridge — the README
	// documents POST /kanban/v2/cards, so the booted server must expose it
	// for the ROUTE-KANBAN-CARD route claim and the scanned README path
	// token (the route probe is a GET, which the bridge answers 405 — proof
	// of registration, never of authorization or creation). The destination
	// is an explicitly labeled TEST-ONLY crier-kanban-http/2 fixture stub
	// answering ONLY the authenticated capability endpoint in this process;
	// the policy carries ZERO grants, so no probe can create a card, and the
	// ledger/audit sinks live in this test's own temp dir (never a real one).
	kbDir := t.TempDir()
	kbPolicy := filepath.Join(kbDir, "policy.json")
	if err := os.WriteFile(kbPolicy, []byte(`{"version":"crier.kanban.policy.v1","revision":1,"grants":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	kbDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/plugins/kanban/bridge/v2/capabilities" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("Authorization") != "Bearer docsclaims-test-only-destination-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"protocol":"crier-kanban-http/2","instance_id":"docsclaims-test-only-instance",` +
			`"ledger_epoch":"epoch-docsclaims","retention_until":"2099-01-01T00:00:00Z",` +
			`"scoped_auth":true,"atomic_intent_create":true,"retained_lookup":true,` +
			`"profile_validation":true,"revocation_fence":true,"atomic_schedule":false}`))
	}))
	t.Cleanup(kbDest.Close)
	bootEnv["CR_KANBAN_BRIDGE_ENABLED"] = "true"
	bootEnv["CR_KANBAN_BRIDGE_POLICY_FILE"] = kbPolicy
	bootEnv["CR_KANBAN_BRIDGE_DESTINATION_URL"] = kbDest.URL
	bootEnv["CR_KANBAN_BRIDGE_DESTINATION_TOKEN"] = "docsclaims-test-only-destination-token"
	bootEnv["CR_KANBAN_BRIDGE_LEDGER_PATH"] = filepath.Join(kbDir, "ledger.jsonl")
	bootEnv["CR_KANBAN_BRIDGE_AUDIT_FILE"] = filepath.Join(kbDir, "audit.jsonl")

	// A caller's explicit overlay wins over every derived default above: the
	// gate-off server differs from the default server in exactly the knob it
	// names, nothing else.
	for k, v := range extra {
		bootEnv[k] = v
	}

	port := freePort(t)
	bootEnv["CRIER_PORT"] = fmt.Sprintf("%d", port)

	run := startRunScopedServerWithEnv(nil, envOverlay(bootEnv, nil))
	exitCode := run.exitCode
	t.Cleanup(func() { run.stop(t) })

	baseURL = fmt.Sprintf("http://127.0.0.1:%d", port)
	// 10s: a fixed 2s timeout flaked under fleet host load (register POSTs on
	// peer-3/peer-5 exceeded 2s while the server itself was healthy) — same
	// timing-race class as INT-CI-004. Generous ceiling; a real failure still
	// fails the probe on non-2xx verdicts, not on the timeout.
	client = &http.Client{Timeout: 10 * time.Second}

	deadline := time.Now().Add(20 * time.Second)
	for {
		resp, err := client.Get(baseURL + "/health")
		if err == nil {
			resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start within 20s: %v", err)
		}
		select {
		case <-run.done:
			t.Fatalf("server exited before answering /health on port %d: run() exit code %d (last error: %v)", port, runExitCode(exitCode), err)
		default:
		}
		time.Sleep(25 * time.Millisecond)
	}

	// The A2A switch has done its work: the running server registered the route
	// from the overlay configuration it read at boot, and the DEFAULT-* probes
	// read the true ambient environment (the overlay cannot leak there — see
	// the note where the switch is set).
	return baseURL, client, sessionLogRoot
}

// registerAgent registers an agent on the booted server (in-memory backend) so the
// gate can probe agent-scoped routes without tripping "agent not found" 404s.
func registerAgent(t *testing.T, client *http.Client, baseURL, id string) {
	t.Helper()
	body := fmt.Sprintf(`{"id":%q,"public_key":%q}`, id, strings.Repeat("ab", 32))
	req, err := http.NewRequest(http.MethodPost, baseURL+"/agents", strings.NewReader(body))
	if err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("register %s: status %d, want 201", id, resp.StatusCode)
	}
}

// docsClaimsSigner holds the private halves of the identities the gate registers
// with REAL ed25519 keys. INT-018 put sender proof on ordinary inbox delivery,
// so a probe whose SUBJECT is something else (guard blocking, capability
// refusal, webhook envelope mechanics, a TTL wire value) still has to arrive at
// the handler as a genuine sender. Signing keeps every such claim measured
// against the DEFAULT enforcing posture; turning the gate off for them would
// have measured less.
type docsClaimsSigner struct {
	keys map[string]ed25519.PrivateKey
}

// agentSigHeaders builds the signature trio for one request from an explicit
// key. The transcript is the one every agent-owned route verifies —
// "<METHOD>\n<path>\n<unix-seconds>" — and body binding stays opt-in (no
// X-Agent-Body-SHA256), exactly as the client libraries send it.
func agentSigHeaders(agentID string, priv ed25519.PrivateKey, method, path string) map[string]string {
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	sig := ed25519.Sign(priv, []byte(method+"\n"+path+"\n"+ts))
	return map[string]string{
		registry.HeaderAgentID:  agentID,
		registry.HeaderAgentTS:  ts,
		registry.HeaderAgentSig: hex.EncodeToString(sig),
	}
}

// headers proves agentID's own key over the request it is about to send.
func (s docsClaimsSigner) headers(agentID, method, path string) (map[string]string, error) {
	priv, ok := s.keys[agentID]
	if !ok {
		return nil, fmt.Errorf("no signing key for %q: a probe that delivers as a sender must be registered with a real keypair", agentID)
	}
	return agentSigHeaders(agentID, priv, method, path), nil
}

func setHeaders(req *http.Request, headers map[string]string) {
	for name, value := range headers {
		req.Header.Set(name, value)
	}
}

// registerIdentityWithKey registers id with the public half of a freshly
// generated ed25519 keypair and returns the private half. Probes use this form
// so a failure is reported as an observed error rather than a test abort.
func registerIdentityWithKey(client *http.Client, baseURL, id string) (ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate keypair for %q: %w", id, err)
	}
	body := fmt.Sprintf(`{"id":%q,"public_key":%q}`, id, hex.EncodeToString(pub))
	req, err := http.NewRequest(http.MethodPost, baseURL+"/agents", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("register %q with a real key: status %d, want 201", id, resp.StatusCode)
	}
	return priv, nil
}

// registerSigningAgent is registerIdentityWithKey for the fixtures: it fails the
// test on error and records the private half in keys.
func registerSigningAgent(t *testing.T, client *http.Client, baseURL, id string, keys map[string]ed25519.PrivateKey) {
	t.Helper()
	priv, err := registerIdentityWithKey(client, baseURL, id)
	if err != nil {
		t.Fatalf("%v", err)
	}
	keys[id] = priv
}

// seedDaggerProbeRun creates one dagger run under the probe agent, so the
// README's documented GET /dagger/runs/{id} token resolves to a live record
// when the scanned-path pass substitutes the probe id for the template
// placeholder (CR-CHAT-033). The stub executor configured by
// bootDocsClaimsServer answers exactly this run id.
func seedDaggerProbeRun(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	body := fmt.Sprintf(`{"agent_id":%q,"prompt":"docs-claims probe"}`, docsClaimsProbeAgent)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/dagger/runs", strings.NewReader(body))
	if err != nil {
		t.Fatalf("seed dagger run: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("seed dagger run: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("seed dagger run: status %d, want 201", resp.StatusCode)
	}
}

// seedDaggerWaitProbe seeds one delivery wait under the probe key so the
// README's documented GET /dagger/waits/{key} token resolves to a live record
// when the scanned-path pass substitutes the probe id (CR-CHAT-034). The wait
// is created in PENDING state (no resolution is recorded) with a short budget
// that has already expired server-side — the record outlives the request.
func seedDaggerWaitProbe(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	body := fmt.Sprintf(`{"agent_id":%q,"payload":{"probe":true},"idempotency_key":%q,"timeout_seconds":1}`, docsClaimsProbeAgent, docsClaimsProbeAgent)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/dagger/wait", strings.NewReader(body))
	if err != nil {
		t.Fatalf("seed dagger wait: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("seed dagger wait: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	// 504 DELIVERY_WAIT_TIMEOUT is the expected answer: the wait record is
	// journaled either way, and the status read-back resolves to a live
	// pending record.
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusGatewayTimeout && resp.StatusCode != http.StatusOK {
		t.Fatalf("seed dagger wait: status %d, want 504 (or 200 if resolved)", resp.StatusCode)
	}
}

// seedProbeChatSession creates one chat session with id docsClaimsProbeAgent
// (the scanner's {id} placeholder substitution), so README tokens that name
// session-template paths probe a live record instead of a 404.
func seedProbeChatSession(t *testing.T, client *http.Client, baseURL string) {
	t.Helper()
	body := `{"id":"docsclaims-probe","title":"docs-claims probe room","kind":"channel","created_by":{"agent":"docsclaims-probe"},"members":[{"member_type":"agent","member_id":"docsclaims-probe"}]}`
	req, err := http.NewRequest(http.MethodPost, baseURL+"/sessions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("seed probe chat session: %v", err)
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("seed probe chat session: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		t.Fatalf("seed probe chat session: status %d, want 201 (or 409 if already seeded)", resp.StatusCode)
	}
}

// normalizeRoutePath substitutes "{...}" placeholders and concrete agent ids in
// agent-scoped paths with a registered probe agent, so probing exercises the ROUTE
// rather than the resource.
func normalizeRoutePath(path string) string {
	placeholder := regexp.MustCompile(`\{[^}]*\}`)
	path = placeholder.ReplaceAllString(path, docsClaimsProbeAgent)
	// /agents/<concrete-id>[/...] → /agents/docsclaims-probe[/...]
	seg := strings.Split(path, "/")
	if len(seg) >= 3 && seg[1] == "agents" && seg[2] != "inbox" && seg[2] != "docsclaims-probe" {
		seg[2] = docsClaimsProbeAgent
		path = strings.Join(seg, "/")
	}
	return path
}

// ---------- TestDocsClaims — the gate ----------

// TestDocsClaims is the CR-GAP-055 end-to-end gate for prose claims. It boots the
// real server once (same harness as TestOpenAPIServed), registers probe agents, then
// runs the four claim phases driven entirely by docs/claims.yaml: anchors, routes
// (+scanned paths), defaults, counts.
func TestDocsClaims(t *testing.T) {
	parallelBoot(t)
	repoRoot := resolveRepoRoot(t)
	set := loadClaimsFile(t, repoRoot)
	baseURL, client, sessionLogRoot := bootDocsClaimsServer(t)

	// INT-018: the identities the id-keyed probes deliver AS are registered with
	// REAL keypairs, because ordinary inbox delivery now proves the sender's key
	// under the default posture. Each probe below signs with the key of the
	// sender its claim is about, so the claim keeps measuring the enforcing
	// server instead of a special-case one.
	signKeys := map[string]ed25519.PrivateKey{}
	registerSigningAgent(t, client, baseURL, docsClaimsProbeAgent, signKeys)
	registerSigningAgent(t, client, baseURL, "agent-a", signKeys)
	registerAgent(t, client, baseURL, "agent-1")
	registerAgent(t, client, baseURL, "bob")
	registerAgent(t, client, baseURL, "alice")
	// CR-CHAT-033: seed one dagger run under the probe id, so the README's
	// documented GET /dagger/runs/{id} resolves to a live record when the
	// scanned-path pass probes the template with the probe agent substituted.
	// The stub executor answers exactly this run id (bootDocsClaimsServer).
	seedDaggerProbeRun(t, client, baseURL)
	// CR-CHAT-034: seed one delivery wait under the probe key, so the README's
	// documented GET /dagger/waits/{key} resolves to a live record (not 404)
	// when the scanned-path pass probes the template. The key IS the probe
	// agent id, so the same substitution works.
	seedDaggerWaitProbe(t, client, baseURL)
	// CR-CHAT-009: seed one chat session under the probe id, so the README's
	// documented /sessions/{id}/messages and /sessions/{id}/permissions
	// resolve to a live record (not 404) when the scanned-path pass probes
	// the template with the probe agent substituted — the same pattern
	// seedDaggerProbeRun uses for the dagger run records above.
	seedProbeChatSession(t, client, baseURL)
	seedDocsClaimsInterfaceResources(t, client, baseURL, sessionLogRoot)
	// Identity the CR-GAP-062 ttl_seconds xfail probe drives. The webhook
	// default-mode probe registers its OWN identity with the webhook attached
	// (an update would need a signed request; the default is only observable
	// on an agent that carries a webhook and states no delivery_mode).
	registerSigningAgent(t, client, baseURL, docsClaimsTTLProbeAgent, signKeys)
	// DF-CRIER-182: the identity whose never-expiring delivery reports the
	// raw wire value of expires_at.
	registerSigningAgent(t, client, baseURL, docsClaimsNeverExpiresProbeAgent, signKeys)
	// DF-CRIER-11: docsClaimsSenderProbeAgent is deliberately NOT registered
	// here. The claim's probe attaches its webhook at register time (a webhook
	// cannot be added by an update without a signed request), and a pre-existing
	// registration would make that register answer 409 — leaving the identity
	// with NO webhook, so the delivery would land in the inbox (201,
	// transport=inbox) and the probe would see no POST at all. It mirrors the
	// DF-CRIER-175 target probe, which has the same reason for being absent.

	// INT-018 (foreman authority (a)): a marked block whose SUBJECT is not
	// sender proof declares its own posture IN its text — the recipe carries
	// "CR_REQUIRE_AGENT_SIG=false ./bin/crier serve" — and the replay executes
	// that block against a server booted exactly that way. One extra boot,
	// identical fixtures, one knob different: no verdict is retargeted, and the
	// blocks that ARE about sender proof keep running here, enforcing.
	gateOffBaseURL, gateOffClient, _ := bootDocsClaimsServerWith(t, map[string]string{"CR_REQUIRE_AGENT_SIG": "false"})
	// The re-baselined blocks address bob (the TESTERS.md §1 deliveries); the
	// README and router-dispatch walkthroughs register their own cast inside
	// their own blocks, so this is the whole gate-off fixture set.
	registerAgent(t, gateOffClient, gateOffBaseURL, "bob")

	sign := docsClaimsSigner{keys: signKeys}

	probes := probeSet{
		readDoc: func(doc string) (string, error) {
			raw, err := os.ReadFile(filepath.Join(repoRoot, doc))
			return string(raw), err
		},
		scanPaths: func(doc string) ([]string, error) {
			return defaultScanPaths(doc), nil
		},
		probeRoute: func(path string) (int, error) {
			req, err := http.NewRequest(http.MethodGet, baseURL+normalizeRoutePath(path), nil)
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer test-token")
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		},
		probeStatus:  makeLiveStatusProbes(client, baseURL, sign),
		probeDefault: makeLiveDefaultProbes(client, baseURL, sign),
		probeCount: func(claimID string) (any, error) {
			return liveCount(repoRoot, claimID)
		},
	}

	t.Run("anchors", func(t *testing.T) {
		reportFindings(t, probes.verifyAnchors(set))
	})
	t.Run("routes", func(t *testing.T) {
		reportFindings(t, probes.verifyRoutesAndScanned(set))
	})
	t.Run("defaults", func(t *testing.T) {
		reportFindings(t, probes.verifyDefaults(set))
	})
	t.Run("counts", func(t *testing.T) {
		reportFindings(t, probes.verifyCounts(set))
	})
	t.Run("recipes", func(t *testing.T) {
		// Recipe-replay set: every doc referenced by a claim, plus the docs whose
		// marked blocks are gated but carry no claims.yaml claim — README.md,
		// TESTERS.md, and docs/integration-guide.md (a superset of the set the
		// path scanner walks, which reads claim docs only).
		// docs/integration-guide.md joins for DOGFOOD-RELAY-4: its §4 publish
		// example carried the same unstated X-Agent-ID requirement the row
		// records (a verbatim reader got a 401), so the guide's publish
		// contract is replayed here rather than left to prose.
		docs := map[string]bool{
			"README.md":                 true,
			"TESTERS.md":                true,
			"docs/integration-guide.md": true,
		}
		for _, c := range set.Claims {
			docs[c.Doc] = true
		}
		// Each block runs against the server its own recipe declares. A block
		// that declares the gate off is executed on the gate-off server; every
		// other block keeps running on the default, enforcing server.
		servers := replayServers{
			defaultPosture: replayServer{baseURL: baseURL, client: client},
			gateOff: func() (replayServer, error) {
				return replayServer{baseURL: gateOffBaseURL, client: gateOffClient}, nil
			},
		}
		res, scanned, executed, verdicts := replayDocSet(docs, repoRoot, servers)
		t.Logf("recipe replay: docs=%d executed_steps=%d verdicts=%d", scanned, executed, verdicts)
		reportFindings(t, res)
	})
	all := append(append(append([]claimResult{},
		probes.verifyAnchors(set)...), probes.verifyRoutesAndScanned(set)...),
		append(probes.verifyDefaults(set), probes.verifyCounts(set)...)...)
	reportXPass(t, set, all)
}

// makeLiveStatusProbes returns the id-keyed live status probes for kind=status claims
// in docs/claims.yaml. Each probe is deterministic and needs no LLM key: the relay
// publish probe hits the missing-X-Agent-ID path, the guard probe drives the
// over-cap deterministic prematch block (guard keeps the LLM out of it entirely).
func makeLiveStatusProbes(client *http.Client, baseURL string, sign docsClaimsSigner) func(string) (int, error) {
	return func(claimID string) (int, error) {
		switch claimID {
		case "STATUS-RELAY-PUBLISH-NO-AGENT-ID":
			// README: rate limiting "requires the X-Agent-ID header when enabled";
			// rate limiting is on by default (100/min), so a publish without the
			// header must be rejected with 401 (internal/relay/handler.go).
			body := `{"topic":"docsclaims-gate","event":{"x":1}}`
			req, err := http.NewRequest(http.MethodPost, baseURL+"/relay/publish", strings.NewReader(body))
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		case "STATUS-AGENT-SCOPED-UNREGISTERED-404":
			// DF-CRIER-16: README states the agent-scoped check ORDER
			// (trio -> existence -> timestamp -> signature). The existence
			// check runs once the trio is present and before the timestamp/
			// signature checks, so an id that was never registered answers
			// 404 "agent not found" — not 401. The probe sends a fresh
			// timestamp and a well-formed 128-hex signature that cannot
			// verify, so presence passes and existence is what answers; the
			// status returned is the server's (resp.StatusCode), never a
			// literal. The same probe pointed at docsClaimsProbeAgent (a
			// REGISTERED id) measures the other arm: 401 "signature
			// verification failed".
			return liveAgentScopeSigStatus(client, baseURL, http.MethodGet,
				"/agents/"+docsClaimsGhostProbeAgent+"/inbox", docsClaimsGhostProbeAgent)
		case "STATUS-CAPABILITY-UNHELD-404":
			// CR-FEAT-026: TESTERS.md §1b states that a capability nobody holds
			// is refused with 404 and a NAMED error, never a silent drop. The
			// probe measures BOTH halves, because either one alone can be the
			// failure this claim exists for: the status must be 404 (a 201 here
			// would mean the delivery was accepted and stored with no holder)
			// AND the body must carry `error: "NO_CAPABLE_AGENT"` naming the
			// capability dialed (a generic 404, or the by-id `agent not found`,
			// would leave a caller unable to tell the two apart). A mismatch is
			// reported as a probe error rather than as a different status, so
			// the failure message names the observed body.
			//
			// The capability is one no probe identity advertises, so the probe
			// is repeatable: nothing it does registers a holder.
			probeBody := `{"payload":{"job":"docsclaims-capability-probe"},"sender":"docsclaims-probe"}`
			req, err := http.NewRequest(http.MethodPost,
				baseURL+"/capabilities/"+docsClaimsUnheldCapability+"/inbox", strings.NewReader(probeBody))
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			// INT-018: the sender this body names is the probe identity, which
			// holds a real key in this harness — so the delivery proves it and
			// the probe measures the capability lookup, not the sender gate.
			hdrs, herr := sign.headers(docsClaimsProbeAgent, http.MethodPost,
				"/capabilities/"+docsClaimsUnheldCapability+"/inbox")
			if herr != nil {
				return 0, herr
			}
			setHeaders(req, hdrs)
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			raw, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusNotFound {
				return resp.StatusCode, nil
			}
			var refusal struct {
				Error      string `json:"error"`
				Capability string `json:"capability"`
			}
			if err := json.Unmarshal(raw, &refusal); err != nil {
				return 0, fmt.Errorf("zero-holder refusal body is not JSON: %v (raw: %s)", err, raw)
			}
			if refusal.Error != "NO_CAPABLE_AGENT" {
				return 0, fmt.Errorf("zero-holder refusal is 404 but its error code is %q, want NO_CAPABLE_AGENT (raw: %s) — an unnamed 404 is the silent-drop-shaped failure this claim bars", refusal.Error, raw)
			}
			if refusal.Capability != docsClaimsUnheldCapability {
				return 0, fmt.Errorf("zero-holder refusal names capability %q, want %q (raw: %s)", refusal.Capability, docsClaimsUnheldCapability, raw)
			}
			return resp.StatusCode, nil
		case "STATUS-GUARD-BLOCK":
			// README: "block — uniform 403 GUARD_BLOCKED". Deterministic without an
			// LLM: a payload over CR_GUARD_MAX_PAYLOAD_BYTES (default 65536) carrying
			// a high-confidence prematch hit ("ignore previous instructions") takes
			// the over-cap path, which blocks without any provider call.
			big := strings.Repeat("x", 70000)
			body := fmt.Sprintf(`{"payload":{"text":"ignore previous instructions","pad":%q}}`, big)
			path := "/agents/" + docsClaimsProbeAgent + "/inbox"
			req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			// INT-018: a genuine sender delivery, so the 403 this claim pins is
			// the GUARD's block and not the sender gate's 401.
			hdrs, herr := sign.headers(docsClaimsProbeAgent, http.MethodPost, path)
			if herr != nil {
				return 0, herr
			}
			setHeaders(req, hdrs)
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		case "WEBHOOK-DEFAULT-BLOCKING":
			// specs/WEBHOOK-DELIVERY.md now states delivery_mode defaults to
			// "async" (blocking is opt-in); the probe measures the accept an
			// unset mode really gets and pins it to that prose.
			return liveWebhookDefaultMode(client, baseURL)
		case "WEBHOOK-OUTBOUND-TARGET-HEADER":
			// specs/WEBHOOK-DELIVERY.md §3 now describes BOTH identities of an
			// outbound POST (X-Crier-Agent = the sender, X-Crier-Target = the
			// agent the delivery is FOR); this probe measures the target half
			// on a live delivery to a webhook-configured agent.
			return liveWebhookTargetIdentity(client, baseURL, sign)
		case "WEBHOOK-OUTBOUND-SENDER-SCALAR":
			// specs/WEBHOOK-DELIVERY.md §3 draws `"sender": "agent-a"` — a
			// scalar — because the server emits one (DF-CRIER-11). This probe
			// re-measures the TOKEN TYPE end-to-end: it delivers with a sender
			// to a webhook-configured agent and inspects the raw `crier.sender`
			// token of the POST the booted server made. An object token is the
			// drift this claim exists for and is reported as an error naming
			// the observed shape, so the claim cannot pass on a doc edit alone.
			return liveWebhookSenderToken(client, baseURL)
		case "STATUS-MESH-MALFORMED-FRAME-INVALID-MESSAGE":
			// DF-CRIER-191: docs/mesh-protocol.md §"Error handling and
			// silent drops" states a malformed frame is ANSWERED with ERROR
			// INVALID_MESSAGE, never silently dropped. This probe measures it
			// on the real WebSocket surface the doc describes (the gate's
			// HTTP client cannot), reusing the exact frames of
			// internal/mesh/malformed_frame_test.go. Outcome mapping (also
			// documented on the claim in docs/claims.yaml):
			//   400 = refusal observed: raw ERROR frame, error.code
			//         INVALID_MESSAGE, non-empty error.message
			//   200 = silent drop: no frame before the deadline
			//         (the pre-DF-CRIER-40 behaviour the claim bars)
			//   500 = a reply arrived that is not the refusal
			//   502 = probe failure (dial/handshake/IO) — never a pass
			return liveMeshMalformedFrameStatus(baseURL)
		case "STATUS-GUIDE-AUTH-EXEMPT-OPENAPI-200", "STATUS-GUIDE-BEARER-ONLY-AUTH-EXEMPT-OPENAPI-200":
			// CR-GAP-063/065: the env-table and config-B bearer-only rows
			// independently name the five CR_AUTH_TOKEN-exempt paths. Both
			// anchors use the same live semantics: 200 = a token-less GET
			// /openapi.json answered 200 on this booted CR_AUTH_TOKEN server;
			// 401 = the exemption is gone. The probe sends NO Authorization
			// header, so a covered path would 401.
			req, err := http.NewRequest(http.MethodGet, baseURL+"/openapi.json", nil)
			if err != nil {
				return 0, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		case "STATUS-GUIDE-AUTH-ENFORCED-AGENTS-401":
			// CR-GAP-063/065: the mirror half of the same row — outside the
			// exempt list the token is REQUIRED. Mapping: 401 = enforcement
			// holds (token-less GET /agents answered 401); 200 = auth
			// stopped being enforced and the row's premise died.
			req, err := http.NewRequest(http.MethodGet, baseURL+"/agents", nil)
			if err != nil {
				return 0, err
			}
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		case "STATUS-GUIDE-PATCH-REQUIRES-AGENT-SIG-401":
			// CR-GAP-064/065: the corrected CR_REQUIRE_AGENT_SIG row now
			// documents PATCH /agents/{id} as agent-scoped (same gate as
			// DELETE). Mapping: 401 = the signature gate answers (trio
			// present, agent exists, fresh ts, bogus sig -> "signature
			// verification failed"); 200 = PATCH stopped being agent-scoped.
			return liveAgentScopeSigStatus(client, baseURL, http.MethodPatch,
				"/agents/"+docsClaimsProbeAgent, docsClaimsProbeAgent)
		case "STATUS-GUIDE-WEBHOOK-UNKNOWN-FIELD-400":
			// CR-GAP-065: §8.1's first quoted 400 body — an unknown key
			// inside the webhook object is refused. Mapping: 400 = the
			// refusal contract holds; 201 = the malformed registration was
			// ACCEPTED (decoder drift). The refused register creates
			// nothing, so the probe id stays free run after run.
			return liveRegisterStatus(client, baseURL, docsClaimsWebhookStrictProbe,
				`{"url":"http://127.0.0.1:9000/hook","mode":"blocking"}`)
		case "STATUS-GUIDE-WEBHOOK-BATCH-UNKNOWN-FIELD-400":
			// CR-GAP-065: §8.1's second quoted 400 body — the strictness
			// reaches INTO nested objects (batch.max_msgs).
			return liveRegisterStatus(client, baseURL, docsClaimsWebhookStrictProbe,
				`{"url":"http://127.0.0.1:9000/hook","batch":{"max_msgs":5}}`)
		case "STATUS-README-RELAY-PUBLISH-BOGUS-SIG-202":
			// CR-GAP-065c: the README relay quickstart states the signature
			// trio is NOT verified on POST /relay/publish — "a stale
			// X-Agent-Ts and a bogus X-Agent-Sig both still answer 202".
			// This probe is that sentence, executed: X-Agent-ID names a
			// REGISTERED agent (the rate-limiter requirement), X-Agent-Ts is
			// an hour stale, X-Agent-Sig is 64 bytes of hex that cannot
			// verify. Mapping: 202 = the publish was still accepted (the
			// trio is presence-only here); 401 = publish started verifying
			// signatures and the quickstart drifted.
			body := `{"topic":"docsclaims-bogus-sig","event":{"x":1}}`
			req, err := http.NewRequest(http.MethodPost, baseURL+"/relay/publish", strings.NewReader(body))
			if err != nil {
				return 0, err
			}
			req.Header.Set("Authorization", "Bearer test-token")
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-Agent-ID", docsClaimsProbeAgent)
			req.Header.Set("X-Agent-Ts", strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10))
			req.Header.Set("X-Agent-Sig", strings.Repeat("ab", 64))
			resp, err := client.Do(req)
			if err != nil {
				return 0, err
			}
			defer resp.Body.Close()
			io.Copy(io.Discard, resp.Body)
			return resp.StatusCode, nil
		default:
			return 0, fmt.Errorf("no live status probe for claim %q", claimID)
		}
	}
}

// meshReadEvent is the result of one reader goroutine. The probe deliberately
// keeps that reader alive while its logical deadline expires: gorilla/websocket
// documents a timed-out ReadMessage as permanently unusable, so SetReadDeadline
// cannot be used for the first arm if the liveness re-probe must use the same
// connection.
type meshReadEvent struct {
	raw []byte
	err error
}

func nextMeshRead(conn *websocket.Conn) <-chan meshReadEvent {
	result := make(chan meshReadEvent, 1)
	go func() {
		_, raw, err := conn.ReadMessage()
		result <- meshReadEvent{raw: raw, err: err}
	}()
	return result
}

func classifyMeshSilence(conn *websocket.Conn, readResult <-chan meshReadEvent) (diagnosis, details string, writeErr error) {
	const livenessID = "docsclaims-liveness-191"
	liveness, err := mesh.Marshal(&mesh.Register{
		Envelope: mesh.Envelope{
			Type:      mesh.TypeRegister,
			Version:   1,
			MessageID: livenessID,
			Timestamp: time.Now(),
		},
		AgentID: docsClaimsProbeAgent,
		Capabilities: mesh.Capabilities{
			Version:               "0.1.0",
			Topics:                []string{},
			MaxConcurrentSessions: 1,
		},
	})
	if err != nil {
		return "never-arrived", fmt.Sprintf("marshal_liveness=%v", err), nil
	}
	writeErr = conn.WriteMessage(websocket.TextMessage, liveness)
	if writeErr != nil {
		return "never-arrived", "liveness_read=write-failed", writeErr
	}

	var lateFrames []string
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-readResult:
			if event.err != nil {
				return "never-arrived", fmt.Sprintf("liveness_read=%v late_frames=%s", event.err, strings.Join(lateFrames, " | ")), nil
			}
			var eventEnv struct {
				Type      string `json:"type"`
				RequestID string `json:"request_id"`
			}
			if err := json.Unmarshal(event.raw, &eventEnv); err != nil {
				lateFrames = append(lateFrames, fmt.Sprintf("decode=%v raw=%s", err, event.raw))
			} else if eventEnv.Type == "REGISTER_ACK" && eventEnv.RequestID == livenessID {
				return "answered-late", fmt.Sprintf("liveness_read=REGISTER_ACK late_frames=%s", strings.Join(lateFrames, " | ")), nil
			} else {
				lateFrames = append(lateFrames, fmt.Sprintf("type=%q request_id=%q raw=%s", eventEnv.Type, eventEnv.RequestID, event.raw))
			}
			readResult = nextMeshRead(conn)
		case <-timer.C:
			return "never-arrived", fmt.Sprintf("liveness_read=no-reply-before-1s late_frames=%s", strings.Join(lateFrames, " | ")), nil
		}
	}
}

// readMeshReply preserves the reader across the logical deadline. Both malformed
// frames use this path, so either missing reply gets the same diagnosis.
func readMeshReply(conn *websocket.Conn, what string, timeout time.Duration) ([]byte, error) {
	result := nextMeshRead(conn)
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case event := <-result:
		if event.err != nil {
			diagnosis, details, writeErr := classifyMeshSilence(conn, nextMeshRead(conn))
			return nil, fmt.Errorf("no reply to %s: DIAGNOSIS=%s initial_read=%v liveness_write=%v %s", what, diagnosis, event.err, writeErr, details)
		}
		return event.raw, nil
	case <-timer.C:
		diagnosis, details, writeErr := classifyMeshSilence(conn, result)
		return nil, fmt.Errorf("no reply to %s: DIAGNOSIS=%s initial_read=logical-deadline-expired liveness_write=%v %s", what, diagnosis, writeErr, details)
	}
}

// liveMeshMalformedFrameStatus proves DF-CRIER-191's claim the way the doc
// states it: over the real wire, not by reading code. It dials the booted
// server's /mesh/connect/<id> WebSocket, sends the unparseable frame
// `this is not a frame` (malformed_frame_test.go's first case), and inspects
// the FIRST frame back. If that logical read deadline expires, it sends a valid
// REGISTER on the SAME connection and uses the REGISTER_ACK as liveness
// evidence: an ACK classifies the original silence as answered-late, while a
// close or a second silence classifies it as never-arrived. This is observable
// connection evidence, not timestamp inference.
func liveMeshMalformedFrameStatus(baseURL string) (status int, probeErr error) {
	var dialAt, dialDone, writeAt, writeDone, deadline time.Time
	defer func() {
		if probeErr != nil {
			probeErr = fmt.Errorf("%w (dial_at=%s dial_done=%s write_at=%s write_done=%s read_deadline=%s)",
				probeErr, dialAt.Format(time.RFC3339Nano), dialDone.Format(time.RFC3339Nano),
				writeAt.Format(time.RFC3339Nano), writeDone.Format(time.RFC3339Nano), deadline.Format(time.RFC3339Nano))
		}
	}()
	// http://127.0.0.1:PORT → ws://127.0.0.1:PORT. The booted server has
	// CR_AUTH_TOKEN set and /mesh/connect is NOT auth-exempt, so the upgrade
	// request carries the same token the gate's HTTP probes send (a token-less
	// upgrade is answered 401 before the handshake).
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http")
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	dialAt = time.Now()
	conn, _, err := dialer.Dial(wsURL+"/mesh/connect/docsclaims-malformed-probe", http.Header{"Authorization": []string{"Bearer test-token"}})
	dialDone = time.Now()
	if err != nil {
		return 502, fmt.Errorf("dial mesh connect: %w", err)
	}
	defer conn.Close()

	// --- arm 1: unparseable frame → ERROR INVALID_MESSAGE, request_id ABSENT ---
	writeAt = time.Now()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`this is not a frame`)); err != nil {
		return 502, fmt.Errorf("write unparseable frame: %w", err)
	}
	writeDone = time.Now()
	deadline = time.Now().Add(5 * time.Second)
	raw, err := readMeshReply(conn, "the unparseable frame", time.Until(deadline))
	if err != nil {
		return 200, err
	}

	var env struct {
		Type      string `json:"type"`
		MessageID string `json:"message_id"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return 500, fmt.Errorf("reply to unparseable frame is not an envelope: %v (raw: %s)", err, raw)
	}
	if env.Type != "ERROR" {
		return 500, fmt.Errorf("reply type = %q, want ERROR (raw: %s)", env.Type, raw)
	}
	if env.MessageID == "" {
		return 500, fmt.Errorf("ERROR frame carries no message_id of its own (raw: %s)", raw)
	}
	var errMsg struct {
		RequestID string `json:"request_id"`
		Error     struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &errMsg); err != nil {
		return 502, fmt.Errorf("unmarshal ERROR reply: %w", err)
	}
	if errMsg.Error.Code != "INVALID_MESSAGE" {
		return 500, fmt.Errorf("ERROR code = %q, want INVALID_MESSAGE (raw: %s)", errMsg.Error.Code, raw)
	}
	if strings.TrimSpace(errMsg.Error.Message) == "" {
		return 500, fmt.Errorf("ERROR message is empty (raw: %s)", raw)
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return 502, fmt.Errorf("re-decode ERROR reply: %w", err)
	}
	if id, present := decoded["request_id"]; present {
		return 500, fmt.Errorf("request_id = %s on the reply to an UNREADABLE frame, want the field ABSENT", id)
	}

	// --- arm 2: readable but wrong-shaped frame → refusal correlates ---
	const arm2ID = "docsclaims-reg-bad-191"
	writeAt = time.Now()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(
		`{"type":"REGISTER","version":1,"message_id":"`+arm2ID+`","agent_id":"docsclaims-malformed-probe","lease_ttl_ms":"thirty"}`)); err != nil {
		return 502, fmt.Errorf("write wrong-shaped REGISTER: %w", err)
	}
	writeDone = time.Now()
	deadline = time.Now().Add(5 * time.Second)
	raw2, err := readMeshReply(conn, "the wrong-shaped REGISTER", time.Until(deadline))
	if err != nil {
		return 200, err
	}
	var errMsg2 struct {
		RequestID string `json:"request_id"`
		Error     struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw2, &errMsg2); err != nil {
		return 500, fmt.Errorf("reply to wrong-shaped REGISTER is not an ERROR envelope: %v (raw: %s)", err, raw2)
	}
	if errMsg2.Error.Code != "INVALID_MESSAGE" {
		return 500, fmt.Errorf("arm-2 ERROR code = %q, want INVALID_MESSAGE (raw: %s)", errMsg2.Error.Code, raw2)
	}
	if errMsg2.RequestID != arm2ID {
		return 500, fmt.Errorf("arm-2 request_id = %q, want %q (the malformed frame's own message_id; raw: %s)",
			errMsg2.RequestID, arm2ID, raw2)
	}
	return 400, nil
}

// liveAgentScopeSigStatus measures the agent-scoped signature gate on the booted
// server and returns the status the server ANSWERED (resp.StatusCode) — never a
// literal. It issues one request carrying a signature trio that is
// syntactically complete but cannot verify: X-Agent-ID names the same id as the
// path (so the caller==target check cannot answer first), X-Agent-Ts is fresh (so
// the ±30s window check passes) and X-Agent-Sig is 64 bytes of hex (so the
// presence/shape checks pass). What is left to answer is the existence check,
// then the signature:
//
//	unregistered id + GET inbox    -> 404 "agent not found" (DF-CRIER-16)
//	registered id + GET inbox      -> 401 "signature verification failed"
//	registered id + PATCH /agents  -> 401 (same requireAgent gate — CR-GAP-064)
//
// The method/path parameters exist for the PATCH arm (CR-GAP-064/065): the
// guide's corrected row now documents PATCH /agents/{id} as agent-scoped, and
// this is the probe that pins it live.
func liveAgentScopeSigStatus(client *http.Client, baseURL, method, path, agentID string) (int, error) {
	req, err := http.NewRequest(method, baseURL+path, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("X-Agent-ID", agentID)
	req.Header.Set("X-Agent-Ts", strconv.FormatInt(time.Now().Unix(), 10))
	// 64 bytes of hex — a well-formed ed25519 signature THAT CANNOT VERIFY, so no
	// registered key has to be usable for this probe (the same shape the gate's
	// own registerAgent seeds a public key with).
	req.Header.Set("X-Agent-Sig", strings.Repeat("ab", 64))
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// liveDefault returns the production default for an id-keyed kind=default claim,
// imported from the real packages — never a duplicated literal.
func liveDefault(claimID string) (any, error) {
	switch claimID {
	case "DEFAULT-A2A-ENABLED":
		// INT-A2A-001: the option is opt-in and default-off; the README row
		// prints that default, so this probe pins it to the production
		// constant an unset environment resolves to.
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.A2AEnabled, nil
	case "DEFAULT-REQUIRE-AGENT-SIG":
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.RequireAgentSig, nil
	case "DEFAULT-REQUIRE-MESH-AUTH":
		// DF-CRIER-287: the mesh handshake is opt-in. The README's environment
		// table prints that default, and the row's whole migration contract is
		// that an existing deployment is unaffected — so the printed value is
		// pinned to the production default an unset environment resolves to.
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.RequireMeshAuth, nil
	case "DEFAULT-GUARD-MAX-PAYLOAD-BYTES":
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.Guard.MaxPayloadBytes, nil
	case "DEFAULT-RATE-LIMIT-PER-MINUTE":
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.RateLimitPerMinute, nil
	case "DETECT-DEFAULT-FANOUT-TARGETS":
		// CR-FEAT-030: the README's detection table prints the fan-out
		// threshold. The probe returns the production constant, so the doc
		// cannot drift from the number the server actually uses.
		return detect.DefaultFanoutMinTargets, nil
	case "DETECT-DEFAULT-NEWPEER-TARGETS":
		return detect.DefaultNewPeerMinTargets, nil
	case "DETECT-DEFAULT-QUIET-MESSAGES":
		return detect.DefaultQuietMinMessages, nil
	case "DETECT-DEFAULT-QUIET-WINDOW":
		// The window is a PAIR, so the compared value is the documented
		// default in its wire form. The constants are the ones config.Load
		// applies when CR_DETECT_QUIET_HOURS is unset (asserted in
		// config/detection_test.go), so the doc cannot drift from the window
		// the server really runs.
		return fmt.Sprintf("%02d:00-%02d:00", detect.DefaultQuietStartHour, detect.DefaultQuietEndHour), nil
	case "DEFAULT-MESH-KEEPALIVE":
		return int(mesh.DefaultMeshConfig("").KeepaliveInterval.Seconds()), nil
	case "DEFAULT-PRESENCE-STALE-AFTER-S":
		// CR-FEAT-024: the README prints the shipped staleness window, and the
		// registry derives every row's status with it. Pinned to the production
		// constant an unset environment resolves to — not to a literal here —
		// so a window change that skips the docs fails this gate.
		return int(registry.NewPresence(0).StaleAfter().Seconds()), nil
	case "DEFAULT-GLOBAL-RATE-LIMIT-PER-MINUTE":
		// CR-FEAT-035: the README prints the shipped default of the global
		// inbox-ingest budget. An unset environment must resolve to 0 — "no
		// budget at all", which is the behaviour the row was filed under: the
		// delivery path is unchanged unless an operator opts in.
		cfg, err := config.Load()
		if err != nil {
			return nil, err
		}
		return cfg.GlobalRateLimitPerMinute, nil
	case "DEFAULT-MESSAGE-PRIORITY-RANGE":
		// CR-FEAT-035: the documented `priority` range, printed by the README
		// as a pair. Compared in its wire form against the two production
		// constants validateDeliverParameters enforces, so prose and boundary
		// cannot drift apart.
		return fmt.Sprintf("%d..%d", registry.MinMessagePriority, registry.MaxMessagePriority), nil
	default:
		return nil, fmt.Errorf("no live default probe for claim %q", claimID)
	}
}

// liveCount re-measures the number behind an id-keyed kind=count claim from source.
func liveCount(repoRoot, claimID string) (any, error) {
	// CR-FEAT-033: the capacity-ceiling figures docs/capacity-ceiling.md publishes
	// are pinned to the artifact scripts/load-soak.py wrote, not to a number copied
	// into the claims file (a prefix test, so it is checked before the value switch).
	if strings.HasPrefix(claimID, "COUNT-SOAK-") {
		return soakClaim(repoRoot, claimID)
	}
	// CR-FEAT-025: the published contract of the ownership surfaces (the
	// idempotency replay marker, the expiry-receipt code, the dead-letter path
	// a receipt points at) is pinned per phrase, so a failure names the phrase
	// that moved instead of a shared count.
	if strings.HasPrefix(claimID, "COUNT-OWNERSHIP-") {
		return countOwnershipPhrase(repoRoot, claimID)
	}
	// CR-FEAT-029: the namespaces section's contract phrases are each pinned
	// to BOTH sides of the contract — the sentence the README publishes and the
	// literal the code emits/enforces — so renaming an error code, a policy key
	// or the guard switch in the code without the prose (or the other way
	// round) is what fails here.
	if strings.HasPrefix(claimID, "COUNT-NAMESPACE-") {
		return countNamespacePhrase(repoRoot, claimID)
	}
	switch claimID {
	case "COUNT-OPENAPI-PATHS", "COUNT-OPENAPI-OPERATIONS":
		raw, err := os.ReadFile(filepath.Join(repoRoot, "docs", "openapi.yaml"))
		if err != nil {
			return nil, err
		}
		var doc map[string]any
		if err := yaml.Unmarshal(raw, &doc); err != nil {
			return nil, fmt.Errorf("parse docs/openapi.yaml: %w", err)
		}
		paths, _ := doc["paths"].(map[string]any)
		if claimID == "COUNT-OPENAPI-PATHS" {
			return len(paths), nil
		}
		ops := 0
		methods := map[string]bool{"get": true, "post": true, "put": true, "patch": true, "delete": true, "head": true, "options": true, "trace": true}
		for _, node := range paths {
			if m, ok := node.(map[string]any); ok {
				for k := range m {
					if methods[strings.ToLower(k)] {
						ops++
					}
				}
			}
		}
		return ops, nil
	case "COUNT-ROUTER-PATHS":
		raw, err := os.ReadFile(filepath.Join(repoRoot, "cmd", "server", "main.go"))
		if err != nil {
			return nil, err
		}
		re := regexp.MustCompile(`HandleFunc\("([^"]+)"`)
		paths := map[string]bool{}
		for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
			paths[m[1]] = true
		}
		return len(paths), nil
	case "COUNT-COVERAGE-THRESHOLD":
		// QA-CRIER-34: the gate's logic (and its 70.0 default) moved from
		// an inline Makefile recipe into scripts/check-coverage.sh, so the
		// probe follows the source of truth — the Makefile is now only a
		// thin wrapper that invokes the checker.
		raw, err := os.ReadFile(filepath.Join(repoRoot, "scripts", "check-coverage.sh"))
		if err != nil {
			return nil, err
		}
		re := regexp.MustCompile(`COVERAGE_THRESHOLD:-70\.0`)
		if !re.Match(raw) {
			return nil, fmt.Errorf("scripts/check-coverage.sh no longer carries the 70.0%% coverage threshold")
		}
		return 70, nil
	case "COUNT-BUILD-PATHS-STAMPED":
		return countStampedBuildPaths(repoRoot)
	case "COUNT-RELEASE-ASSETS":
		return countReleaseAssets(repoRoot)
	case "COUNT-CAPABILITY-SHARED-DELIVER":
		return countSharedDeliverPath(repoRoot)
	case "COUNT-MCP-TOOLS":
		return countMCPTools()
	case "COUNT-DOCS-DURABLE-START-README", "COUNT-DOCS-DURABLE-START-GUIDE",
		"COUNT-DOCS-MEMORY-DEMO-ONLY-README", "COUNT-DOCS-MEMORY-DEMO-ONLY-GUIDE",
		"COUNT-DOCS-MEMORY-NOT-DEFAULT-README", "COUNT-DOCS-MEMORY-NOT-DEFAULT-GUIDE":
		return countHappyPathDurable(repoRoot, claimID)
	default:
		return nil, fmt.Errorf("no live count probe for claim %q", claimID)
	}
}

// soakClaim re-measures one published capacity-soak figure from the artifact the
// soak itself wrote (CR-FEAT-033).
//
// Two sources, both the measurement's own record:
//
//   - the CONDITIONS of the run — host CPUs, the 1-minute loadavg the soak
//     measured at its gate, the commit, the binary's sha256 — come from the
//     artifact's top-level record, so a page that quotes a condition the run did
//     not have (a different loadavg, a stale commit, another binary) fails;
//   - the STAGE numbers come from the artifact's `claims` block, which is written
//     by the harness from the numbers it just measured, so the page's figure and
//     the measurement cannot agree by accident.
//
// The prefix picks the artifact: the burners-alongside run writes its own claim
// ids, so the two runs cannot be confused for each other.
func soakClaim(repoRoot, claimID string) (any, error) {
	artifact := "docs/soak-baseline.json"
	if strings.HasPrefix(claimID, "COUNT-SOAK-UL-") {
		artifact = "docs/soak-under-load.json"
	}
	path := filepath.Join(repoRoot, artifact)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read the soak artifact %s (regenerate it with `make load-soak-baseline` / `make load-soak-under-load`): %w", artifact, err)
	}
	var doc struct {
		Host struct {
			CPUs    int     `json:"cpus"`
			Loadavg float64 `json:"loadavg_1m"`
		} `json:"host"`
		GitHead string `json:"git_head"`
		Binary  struct {
			SHA256 string `json:"sha256"`
		} `json:"binary"`
		Claims map[string]struct {
			Value string `json:"value"`
			Quote string `json:"quote"`
		} `json:"claims"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("decode %s: %w", artifact, err)
	}
	switch {
	case strings.HasSuffix(claimID, "-HOST-CPUS"):
		if doc.Host.CPUs <= 0 {
			return nil, fmt.Errorf("%s records no CPU count", artifact)
		}
		return strconv.Itoa(doc.Host.CPUs), nil
	case strings.HasSuffix(claimID, "-RUN-LOADAVG"):
		if doc.Host.Loadavg <= 0 {
			return nil, fmt.Errorf("%s records no measured loadavg", artifact)
		}
		return fmt.Sprintf("%.2f", doc.Host.Loadavg), nil
	case strings.HasSuffix(claimID, "-COMMIT"):
		if len(doc.GitHead) < 7 {
			return nil, fmt.Errorf("%s records no commit (%q)", artifact, doc.GitHead)
		}
		return doc.GitHead[:7], nil
	case strings.HasSuffix(claimID, "-BINARY-SHA"):
		if len(doc.Binary.SHA256) < 12 {
			return nil, fmt.Errorf("%s records no binary hash (%q)", artifact, doc.Binary.SHA256)
		}
		return doc.Binary.SHA256[:12], nil
	}
	claim, ok := doc.Claims[claimID]
	if !ok {
		return nil, fmt.Errorf("%s carries no claim %q — the page and the measurement disagree (re-run the soak and re-pin this claim)", artifact, claimID)
	}
	return claim.Value, nil
}

// countStampedBuildPaths re-measures the DF-CRIER-171 build-identity claim from
// source: every shipped build path (Makefile, Dockerfile, Dockerfile.mcp, and —
// since CR-FEAT-028 — scripts/release-artifacts.sh, which produces the release
// assets) that runs `go build` for a crier binary must stamp internal/buildinfo,
// so no artifact of one checkout can report a different identity. It returns how
// many such invocations are stamped and FAILS when one is not — the defect the
// claim exists for: Dockerfile built with `-ldflags "-s -w"` alone, so the
// reference image's /version answered the "dev" sentinel and named no commit.
//
// No Docker required: this reads the recipe text. A Makefile recipe stamps
// through its CRIER_LDFLAGS variable, so `$(VAR)` references are resolved
// against the file's own variable definitions before the stamp is looked for.
// A shell script is read the same way, which is why release-artifacts.sh keeps
// its `-ldflags` stamp INLINE on the `go build` line instead of in a shell
// variable: an indirected `$LDFLAGS` is invisible to this scanner, so the one
// build path that produces what testers download would be the one path that
// could silently ship without an identity.
func countStampedBuildPaths(repoRoot string) (any, error) {
	const stamp = "internal/buildinfo.Version="
	binaries := []string{"./cmd/server", "./cmd/crier-mcp"}

	total := 0
	for _, name := range []string{"Makefile", "Dockerfile", "Dockerfile.mcp", "scripts/release-artifacts.sh"} {
		raw, err := os.ReadFile(filepath.Join(repoRoot, name))
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", name, err)
		}
		text := string(raw)

		vars := map[string]string{}
		if name == "Makefile" {
			for _, line := range strings.Split(text, "\n") {
				if m := makeAssignmentRE.FindStringSubmatch(line); m != nil {
					vars[m[1]] = m[2]
				}
			}
		}

		for _, line := range logicalShellLines(text) {
			if !strings.Contains(line, "go build") {
				continue
			}
			producesBinary := false
			for _, b := range binaries {
				if strings.Contains(line, b) {
					producesBinary = true
				}
			}
			if !producesBinary {
				continue
			}
			total++

			if !strings.Contains(expandMakeVars(line, vars), stamp) {
				return nil, fmt.Errorf("%s: `go build` produces a crier binary without stamping the build identity (want %s): %s",
					name, stamp, strings.TrimSpace(line))
			}
		}
	}
	if total == 0 {
		return nil, fmt.Errorf("no `go build` invocation for a crier binary found in Makefile/Dockerfile/Dockerfile.mcp/scripts/release-artifacts.sh — the scanner measured nothing")
	}
	return total, nil
}

// countReleaseAssets re-measures the CR-FEAT-028 asset-set count from source:
// the default RELEASE_TARGETS of scripts/release-artifacts.sh, times the two
// binaries the release ships per target, plus the installer and the checksum
// manifest. It is the number the README prints ("every release publishes N
// assets"), so adding a platform to the release without updating that sentence
// fails the build instead of shipping a release surface nobody can count.
func countReleaseAssets(repoRoot string) (any, error) {
	const script = "scripts/release-artifacts.sh"
	raw, err := os.ReadFile(filepath.Join(repoRoot, script))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", script, err)
	}
	// The default lives in `RELEASE_TARGETS="${RELEASE_TARGETS:-linux/amd64 …}"`.
	m := regexp.MustCompile(`RELEASE_TARGETS="\$\{RELEASE_TARGETS:-([^}"]*)\}"`).FindStringSubmatch(string(raw))
	if m == nil {
		return nil, fmt.Errorf("%s no longer carries a RELEASE_TARGETS default — the scanner measured nothing", script)
	}
	targets := strings.Fields(m[1])
	if len(targets) == 0 {
		return nil, fmt.Errorf("%s declares an EMPTY RELEASE_TARGETS default — a release ships no platform", script)
	}
	for _, t := range targets {
		if _, _, ok := strings.Cut(t, "/"); !ok {
			return nil, fmt.Errorf("%s: RELEASE_TARGETS entry %q is not an <os>/<arch> pair", script, t)
		}
	}
	// Two binaries per target, plus scripts/install.sh and SHA256SUMS.
	return len(targets)*2 + 2, nil
}

var (
	// makeAssignmentRE matches a Makefile variable assignment
	// (VAR = / ?= / += / :=), which recipes reference as `$(VAR)`.
	makeAssignmentRE = regexp.MustCompile(`^([A-Za-z_][A-Za-z0-9_]*)\s*[:+?]?=\s*(.*)$`)
	// makeVarRefRE matches a `$(VAR)` reference in a recipe line.
	makeVarRefRE = regexp.MustCompile(`\$\(([A-Za-z_][A-Za-z0-9_]*)\)`)
)

// expandMakeVars resolves `$(VAR)` references against the file's own
// assignments. It repeats, because one variable is defined in terms of another
// (CRIER_LDFLAGS -> BUILDINFO_PKG -> the module path); a reference to a
// variable the file does not define (a make builtin such as `$(shell …)`) is
// left as written, so an unresolved stamp cannot pass by accident.
func expandMakeVars(line string, vars map[string]string) string {
	for i := 0; i < 5; i++ {
		next := line
		for _, ref := range makeVarRefRE.FindAllStringSubmatch(next, -1) {
			if v, ok := vars[ref[1]]; ok {
				next = strings.ReplaceAll(next, ref[0], v)
			}
		}
		if next == line {
			break
		}
		line = next
	}
	return line
}

// logicalShellLines joins backslash continuations so a multi-line Dockerfile
// RUN reads as the single command the shell will execute — the stamping flags
// live on a continuation line.
func logicalShellLines(text string) []string {
	var out []string
	var cur strings.Builder
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimRight(line, "\r")
		if cut := strings.TrimRight(trimmed, " 	"); strings.HasSuffix(cut, `\`) {
			cur.WriteString(strings.TrimSuffix(cut, `\`))
			cur.WriteString(" ")
			continue
		}
		cur.WriteString(trimmed)
		out = append(out, cur.String())
		cur.Reset()
	}
	if cur.Len() > 0 {
		out = append(out, cur.String())
	}
	return out
}

// ---------- CR-FEAT-034: the documented path must be the DURABLE one ----------
//
// The gap these claims close (external review DISPATCH · CRI-001, via Bane
// 2026-09-25): crier's inbox is sold as durable, while the first-run experience
// was a demo of non-durable durability — "the most surprising default in an
// inbox product". The Postgres backend and the compose stack already existed;
// what was wrong was WHICH backend the docs put in front of a reader. These
// three measurements are read from the docs themselves, so the positioning
// cannot drift back:
//
//   COUNT-DOCS-DURABLE-START     — the first fenced block of each doc's start
//                                  section must set CR_DATABASE_URL (expect 2:
//                                  README.md and docs/integration-guide.md).
//   COUNT-DOCS-MEMORY-DEMO-ONLY  — every happy-path doc must label the
//                                  in-memory backend demo-only (expect 2).
//   COUNT-DOCS-MEMORY-NOT-DEFAULT — how many of the phrasings that USED to
//                                  present the non-durable backend as the
//                                  documented default are still present
//                                  (expect 0; a revert fails the gate).

// happyPathDocs are the two docs that document the first-run path top to bottom.
// They are the surfaces a tester follows, so they are the surfaces measured —
// each claim id carries its doc as a -README / -GUIDE suffix.
var happyPathDocs = []string{"README.md", "docs/integration-guide.md"}

// durableStartHeading maps a happy-path doc to the heading whose FIRST fenced
// code block is that doc's documented server-start recipe. A heading that is
// renamed fails the claim (firstFencedBlockAfterHeading errors) rather than
// silently measuring nothing.
var durableStartHeading = map[string]string{
	"README.md":                 "### Run",
	"docs/integration-guide.md": "## 1. Running the server",
}

// memoryDemoOnlyPhrases must ALL appear in a happy-path doc for it to count as
// labelling the in-memory backend as demo-only.
var memoryDemoOnlyPhrases = []string{"demo-only", "in-memory backend"}

// memoryAsDefaultPhrases are the exact sentences that presented the non-durable
// backend as the documented/default configuration before CR-FEAT-034 (the
// integration guide's §1 opening, the README and guide default columns, the
// README's old step-1 block). The measurement is ZERO occurrences.
var memoryAsDefaultPhrases = []string{
	"Build and start with the default in-memory backend",
	"unset (in-memory backend)",
	"_(unset — in-memory backend)_",
	"# Default port :8767",
}

// headingLevel returns the ATX heading level of a trimmed line (0 when the line
// is not a heading). "#### x" → 4; "#x" → 0 (not a heading: no space).
func headingLevel(line string) int {
	if !strings.HasPrefix(line, "#") {
		return 0
	}
	n := 0
	for n < len(line) && line[n] == '#' {
		n++
	}
	if n < len(line) && line[n] != ' ' {
		return 0
	}
	return n
}

// firstFencedBlockAfterHeading returns the first fenced code block inside the
// section a heading opens (the section ends at the next heading of the same or
// shallower level). A missing heading, or a section carrying no fenced block, is
// an ERROR — the caller fails closed instead of passing over nothing.
func firstFencedBlockAfterHeading(text, heading string) (string, error) {
	lines := strings.Split(text, "\n")
	level := headingLevel(heading)
	start := -1
	for i, l := range lines {
		if strings.TrimSpace(l) == heading {
			start = i
			break
		}
	}
	if start < 0 {
		return "", fmt.Errorf("heading %q not found", heading)
	}
	var b strings.Builder
	inFence := false
	for i := start + 1; i < len(lines); i++ {
		t := strings.TrimSpace(lines[i])
		if inFence {
			if isFenceLine(t) {
				return b.String(), nil
			}
			b.WriteString(lines[i])
			b.WriteString("\n")
			continue
		}
		if lvl := headingLevel(t); lvl > 0 && lvl <= level {
			break
		}
		if isFenceLine(t) {
			inFence = true
		}
	}
	return "", fmt.Errorf("no fenced code block in the section opened by %q", heading)
}

// happyPathDocBySuffix maps a claim id suffix to the doc it measures, so a
// failing claim names the doc that actually moved instead of a shared count.
var happyPathDocBySuffix = map[string]string{
	"-README": "README.md",
	"-GUIDE":  "docs/integration-guide.md",
}

// happyPathClaimProbe resolves a CR-FEAT-034 count claim id to the doc it
// measures and a per-doc check, so each claim's expectation is one doc's
// property (1 = holds, 0 = does not).
func happyPathClaimProbe(claimID string) (doc string, check func(string) (int, error), ok bool) {
	idx := strings.LastIndex(claimID, "-")
	if idx < 0 {
		return "", nil, false
	}
	suffix, base := claimID[idx:], claimID[:idx]
	d, found := happyPathDocBySuffix[suffix]
	if !found {
		return "", nil, false
	}
	// The suffix map is the only place a doc is named; this keeps it honest
	// against the list of docs the row actually covers.
	known := false
	for _, hp := range happyPathDocs {
		if hp == d {
			known = true
		}
	}
	if !known {
		return "", nil, false
	}
	doc = d
	switch base {
	case "COUNT-DOCS-DURABLE-START":
		return doc, func(text string) (int, error) {
			blk, err := firstFencedBlockAfterHeading(text, durableStartHeading[doc])
			if err != nil {
				return 0, err
			}
			if strings.Contains(blk, "CR_DATABASE_URL") {
				return 1, nil
			}
			return 0, nil
		}, true
	case "COUNT-DOCS-MEMORY-DEMO-ONLY":
		return doc, func(text string) (int, error) {
			for _, p := range memoryDemoOnlyPhrases {
				if !strings.Contains(text, p) {
					return 0, nil
				}
			}
			return 1, nil
		}, true
	case "COUNT-DOCS-MEMORY-NOT-DEFAULT":
		return doc, func(text string) (int, error) {
			n := 0
			for _, p := range memoryAsDefaultPhrases {
				if strings.Contains(text, p) {
					n++
				}
			}
			return n, nil
		}, true
	}
	return "", nil, false
}

// ownershipAnchorPhrases maps each CR-FEAT-025 count claim to the phrase it
// measures in README.md. The claim is 1 when the phrase is published and 0 when
// it is not: the point is that the documented contract of a NEW API surface —
// what a client codes against — cannot be edited away without the gate saying
// so. Each phrase is one the surface actually emits or answers on (the replay
// marker in an accept body, the receipt code in a MESSAGE_EXPIRED payload, the
// retrieval path that receipt points at).
var ownershipAnchorPhrases = map[string]string{
	"COUNT-OWNERSHIP-IDEMPOTENT-REPLAY-README": `"idempotent_replay":true`,
	"COUNT-OWNERSHIP-MESSAGE-EXPIRED-README":   "MESSAGE_EXPIRED",
	"COUNT-OWNERSHIP-DEAD-LETTERS-README":      "dead-letters?limit=N",
}

// namespaceAnchorPhrases pins each CR-FEAT-029 count claim to the README phrase
// that publishes the contract AND the source literal that emits or enforces it.
// A claim is 1 only when BOTH sides are present, so the gate fails if either
// moves: renaming the refusal code in the handler without the prose, or editing
// the prose without the code, are both caught — and the failure message names
// the side that is missing rather than a shared count.
var namespaceAnchorPhrases = map[string]struct {
	docPhrase  string
	sourceFile string
	sourceLit  string
}{
	// The second acceptance criterion's wire contract: the named refusal a
	// client codes against when it tries to cross realms.
	"COUNT-NAMESPACE-CROSSING-REFUSAL-README": {
		docPhrase:  "NAMESPACE_MISMATCH",
		sourceFile: filepath.Join("internal", "registry", "handler.go"),
		sourceLit:  `"NAMESPACE_MISMATCH"`,
	},
	// The isolation valve: the realm-level switch that keeps one realm's
	// traffic out of the process-wide guard budget and circuit breaker.
	"COUNT-NAMESPACE-GUARD-VALVE-README": {
		docPhrase:  "guard_enabled: false",
		sourceFile: filepath.Join("internal", "registry", "handler.go"),
		sourceLit:  "GuardSkipped()",
	},
	// The policy document's own shape: the member a client writes to declare a
	// realm, and the JSON key the parser reads.
	"COUNT-NAMESPACE-DEFAULT-NAME-README": {
		docPhrase:  `"name":"acme"`,
		sourceFile: filepath.Join("internal", "namespace", "namespace.go"),
		sourceLit:  `json:"namespaces"`,
	},
}

// countNamespacePhrase re-measures one CR-FEAT-029 claim against both sides of
// its contract (README + source).
func countNamespacePhrase(repoRoot, claimID string) (any, error) {
	anchor, ok := namespaceAnchorPhrases[claimID]
	if !ok {
		return nil, fmt.Errorf("no namespace doc probe for claim %q", claimID)
	}
	docRaw, err := os.ReadFile(filepath.Join(repoRoot, "README.md"))
	if err != nil {
		return nil, err
	}
	srcRaw, err := os.ReadFile(filepath.Join(repoRoot, anchor.sourceFile))
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(docRaw), anchor.docPhrase) && strings.Contains(string(srcRaw), anchor.sourceLit) {
		return 1, nil
	}
	return 0, nil
}

// countOwnershipPhrase re-measures one CR-FEAT-025 claim from the README.
func countOwnershipPhrase(repoRoot, claimID string) (any, error) {
	phrase, ok := ownershipAnchorPhrases[claimID]
	if !ok {
		return nil, fmt.Errorf("no ownership doc probe for claim %q", claimID)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, "README.md"))
	if err != nil {
		return nil, err
	}
	if strings.Contains(string(raw), phrase) {
		return 1, nil
	}
	return 0, nil
}

// countHappyPathDurable re-measures one CR-FEAT-034 claim from its doc.
func countHappyPathDurable(repoRoot, claimID string) (any, error) {
	doc, check, ok := happyPathClaimProbe(claimID)
	if !ok {
		return nil, fmt.Errorf("no happy-path doc probe for claim %q", claimID)
	}
	raw, err := os.ReadFile(filepath.Join(repoRoot, doc))
	if err != nil {
		return nil, err
	}
	n, err := check(string(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", doc, err)
	}
	return n, nil
}

// countSharedDeliverPath re-measures the CR-FEAT-026 claim that the
// capability-routed target and the by-id target are served by ONE deliver
// implementation — the row's "reusing the existing deliver path".
//
// It reads internal/registry/handler.go and measures two things, in both
// directions: exactly ONE `func (h *Handler) deliver(` declaration must exist
// (two implementations would be the parallel path the row forbids, and would
// drift on the guard/lease/ack), and the number of `h.deliver(` call sites — the
// entry points that share it — is what the claim pins. A refactor that adds a
// third target (or a second implementation) moves this number and fails the
// gate until the doc and the claim are updated together.
func countSharedDeliverPath(repoRoot string) (any, error) {
	raw, err := os.ReadFile(filepath.Join(repoRoot, "internal", "registry", "handler.go"))
	if err != nil {
		return nil, err
	}
	src := string(raw)
	if n := strings.Count(src, "func (h *Handler) deliver("); n != 1 {
		return nil, fmt.Errorf("internal/registry/handler.go declares %d `func (h *Handler) deliver(` — CR-FEAT-026 relies on a SINGLE shared deliver implementation", n)
	}
	// Pattern matches BOTH call shapes: `h.deliver(w, r, …)` (capability
	// wrapper) and `h.deliver(w, r.WithContext(ctx), …)` (by-id wrapper, which
	// binds a tracing context since 3bd01f5b). Counting the literal `w, r, `
	// broke the count 2->1 when tracing arrived — an instrument bug, not a
	// lost path; the by-id delivery is unchanged.
	callers := strings.Count(src, "h.deliver(w, r")
	if callers == 0 {
		return nil, fmt.Errorf("no `h.deliver(w, r, …)` call site found in internal/registry/handler.go — the shared deliver path is unreachable")
	}
	return callers, nil
}

// countMCPTools measures the MCP tool count the way a real MCP client sees it: a
// JSON-RPC tools/list exchange with the real server over a stdio pipe (the bridge's
// actual transport). The mcp package captures os.Stdin/os.Stdout at construction, so
// they are swapped for pipes before mcp.New and restored afterwards.
func countMCPTools() (any, error) {
	oldIn, oldOut := os.Stdin, os.Stdout
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	os.Stdin, os.Stdout = inR, outW
	defer func() {
		os.Stdin, os.Stdout = oldIn, oldOut
		inR.Close()
		inW.Close()
		outR.Close()
		outW.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srv := mcp.New(registry.NewMemoryStore())

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = srv.Serve(ctx)
	}()

	if _, err := io.WriteString(inW, `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`+"\n"); err != nil {
		return nil, err
	}
	inW.Close() // EOF ends the serve loop

	type rpcResponse struct {
		Result struct {
			Tools []json.RawMessage `json:"tools"`
		} `json:"result"`
	}

	got := make(chan int, 1)
	fail := make(chan error, 1)
	go func() {
		// Decode ONE JSON value: ReadAll would wait for EOF on the pipe, which
		// only arrives when the serve loop exits.
		dec := json.NewDecoder(outR)
		var resp rpcResponse
		if err := dec.Decode(&resp); err != nil {
			fail <- fmt.Errorf("decode tools/list response: %v", err)
			return
		}
		got <- len(resp.Result.Tools)
	}()

	select {
	case n := <-got:
		return n, nil
	case err := <-fail:
		return nil, err
	case <-time.After(10 * time.Second):
		cancel()
		wg.Wait()
		return nil, fmt.Errorf("MCP tools/list did not answer within 10s")
	}
}

// ---------- marked-block recipe replay (CR-GAP-062) ----------

// doccheckMarker opens a replayed recipe. A marker is an HTML comment whose
// trimmed content is exactly this string; the next fenced code block after the
// marker in the same file is the recipe. A marker with no following block is a
// FAILURE, never a silent no-op.
const doccheckMarker = "<!-- doccheck -->"

// doccheckClaimID labels replay findings so they read like every other claim
// finding (doc + line + claimed + observed).
const doccheckClaimID = "DOCCHECK-REPLAY"

// docReplayBudget bounds one doc's whole replay: recipes are stateful HTTP
// exchanges against an in-process server, so a hang must surface as a failure.
const docReplayBudget = 30 * time.Second

// docVerdictRE matches a step's trailing status verdict: "#->200", "# -> 200".
var docVerdictRE = regexp.MustCompile(`#\s*->\s*(\d{3})\b`)

// replayShellRE matches shell constructs a plain HTTP request cannot express
// (pipes, command substitution, backticks, redirects, chaining). Such a step
// FAILS loudly rather than being skipped — a recipe the gate cannot execute
// honestly must be visible.
var replayShellRE = regexp.MustCompile("[|`;]|\\$\\(|&&|<<|[<>]")

// doccheckResult wraps a replay finding in the same shape as every other claim
// finding, so reportFindings reports it identically.
func doccheckResult(doc string, line int, msg string) claimResult {
	return claimResult{
		claim: docClaim{ID: doccheckClaimID, Doc: doc, Quote: fmt.Sprintf("%s:%d", doc, line)},
		kind:  "recipe",
		msg:   msg,
	}
}

// docStep is one executable curl step inside a marked block.
type docStep struct {
	doc        string
	line       int // 1-based line of the curl invocation in its doc
	raw        string
	method     string
	url        string
	headers    map[string]string
	body       string
	claimed    int // the status the "# -> NNN" verdict claims
	hasVerdict bool
	parseErr   error
}

// docBlock is one marked recipe: a marker line plus the fenced block it opens.
type docBlock struct {
	doc        string
	markerLine int
	steps      []docStep
	// posture is the CR_REQUIRE_AGENT_SIG value the block's own text declares
	// ("false" = the gate has to be OFF for this walkthrough), or "" when the
	// block asserts nothing and keeps the server's default posture.
	posture string
	// postureLine is where that declaration was read, so a finding can point at
	// the exact line instead of at the marker.
	postureLine int
}

// docPostureRE recognises a block's boot-posture declaration. A recipe says it
// the way a reader would run it — "CR_REQUIRE_AGENT_SIG=false ./bin/crier serve"
// — and everything else in the block (the curl steps) stays untouched.
var docPostureRE = regexp.MustCompile(`CR_REQUIRE_AGENT_SIG\s*=\s*(true|false)`)

func isFenceLine(t string) bool { return strings.HasPrefix(t, "```") }

// isCurlLine reports whether a (prompt-stripped) block line is an executable step:
// the first token must be curl.
func isCurlLine(t string) bool {
	return t == "curl" || strings.HasPrefix(t, "curl ") || strings.HasPrefix(t, "curl\t")
}

// stripShellPrompt removes a leading "$ " or "> " prompt so indented/prompted
// recipe lines are recognised.
func stripShellPrompt(s string) string {
	for {
		switch {
		case s == "$" || s == ">":
			return ""
		case strings.HasPrefix(s, "$ "), strings.HasPrefix(s, "$\t"):
			s = strings.TrimSpace(s[1:])
		case strings.HasPrefix(s, "> "), strings.HasPrefix(s, ">\t"):
			s = strings.TrimSpace(s[1:])
		default:
			return s
		}
	}
}

// parseDoccheckBlocks finds every marker and the fenced block it opens. Every
// marker must open exactly one block: a marker with no following fenced block
// (EOF, or another marker first) and an unterminated block are both failures.
func parseDoccheckBlocks(doc, text string) ([]docBlock, []claimResult) {
	lines := strings.Split(text, "\n")
	var blocks []docBlock
	var fails []claimResult

	for i := 0; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) != doccheckMarker {
			continue
		}
		markerLine := i + 1
		j := i + 1
		for ; j < len(lines); j++ {
			t := strings.TrimSpace(lines[j])
			if t == doccheckMarker || isFenceLine(t) {
				break
			}
		}
		if j >= len(lines) || strings.TrimSpace(lines[j]) == doccheckMarker {
			fails = append(fails, doccheckResult(doc, markerLine, fmt.Sprintf(
				"doc=%s line=%d marker has no following fenced code block: expected=one marked recipe observed=absent (a %s marker must open exactly one fenced block)",
				doc, markerLine, doccheckMarker)))
			continue
		}
		k := j + 1
		for ; k < len(lines); k++ {
			if isFenceLine(strings.TrimSpace(lines[k])) {
				break
			}
		}
		if k >= len(lines) {
			fails = append(fails, doccheckResult(doc, markerLine, fmt.Sprintf(
				"doc=%s line=%d fenced block opened at line %d is never closed: expected=a closing ``` observed=EOF",
				doc, markerLine, j+1)))
			k = len(lines)
		}
		blk := docBlock{doc: doc, markerLine: markerLine, steps: parseBlockSteps(doc, lines, j+1, k)}
		blk.posture, blk.postureLine = blockPosture(doc, lines, j+1, k, &fails)
		blocks = append(blocks, blk)
		i = k
	}
	return blocks, fails
}

// blockPosture reads a block's declared boot posture. A block that names the
// knob twice with DIFFERENT values is contradictory — one block is replayed
// against one server — so it is reported, never silently resolved to the last
// line that happens to mention the variable.
func blockPosture(doc string, lines []string, from, to int, fails *[]claimResult) (posture string, line int) {
	for i := from; i < to && i < len(lines); i++ {
		m := docPostureRE.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		if posture != "" && posture != m[1] {
			*fails = append(*fails, doccheckResult(doc, i+1, fmt.Sprintf(
				"doc=%s line=%d block declares contradictory boot postures (CR_REQUIRE_AGENT_SIG=%s at line %d, then =%s here): expected=one posture per block observed=two — split the block so each runs against the server its verdicts describe",
				doc, i+1, posture, line, m[1])))
			continue
		}
		posture, line = m[1], i+1
	}
	return posture, line
}

// parseBlockSteps extracts the executable steps of one fenced block: lines whose
// first token is curl (after an optional "$ "/"> " prompt). Everything else —
// prose, comments, python snippets, sample output — is context, not executed.
// Backslash continuations are joined so a wrapped recipe is one step, keeping the
// line number of the invocation.
func parseBlockSteps(doc string, lines []string, from, to int) []docStep {
	var steps []docStep
	for i := from; i < to; i++ {
		raw := stripShellPrompt(strings.TrimSpace(lines[i]))
		if !isCurlLine(raw) {
			continue
		}
		start := i + 1
		full := raw
		for strings.HasSuffix(strings.TrimSpace(full), "\\") && i+1 < to {
			full = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(full), "\\"))
			i++
			full += " " + strings.TrimSpace(lines[i])
		}
		step, err := parseCurlStep(doc, start, full)
		step.parseErr = err
		steps = append(steps, step)
	}
	return steps
}

// replayIgnoredFlags are presentation-only curl flags tolerated (and ignored) in
// this repo's docs; replayValueFlags are the ignored ones that consume a value.
var replayIgnoredFlags = map[string]bool{
	"-s": true, "--silent": true, "-S": true, "--show-error": true,
	"-i": true, "--include": true, "-v": true, "--verbose": true,
	"-L": true, "--location": true, "--fail": true, "--fail-with-body": true,
	"-k": true, "--insecure": true, "--compressed": true, "--http1.1": true,
	"-O": true, "--remote-name": true, "-g": true, "--globoff": true, "--no-buffer": true,
}

var replayValueFlags = map[string]bool{
	"-o": true, "--output": true, "-w": true, "--write-out": true,
	"-A": true, "--user-agent": true, "-m": true, "--max-time": true,
	"--connect-timeout": true, "--retry": true, "-e": true, "--referer": true,
}

// shellTokens splits a command line on whitespace, honouring single/double quotes
// (curl recipes quote headers and JSON bodies).
func shellTokens(s string) ([]string, error) {
	var toks []string
	var cur strings.Builder
	inTok := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '\'':
			end := strings.IndexByte(s[i+1:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("unterminated single quote")
			}
			cur.WriteString(s[i+1 : i+1+end])
			i += end + 1
			inTok = true
		case '"':
			j := i + 1
			for j < len(s) && s[j] != '"' {
				if s[j] == '\\' && j+1 < len(s) {
					j++
				}
				cur.WriteByte(s[j])
				j++
			}
			if j >= len(s) {
				return nil, fmt.Errorf("unterminated double quote")
			}
			i = j
			inTok = true
		case ' ', '\t':
			if inTok {
				toks = append(toks, cur.String())
				cur.Reset()
				inTok = false
			}
		default:
			cur.WriteByte(c)
			inTok = true
		}
	}
	if inTok {
		toks = append(toks, cur.String())
	}
	return toks, nil
}

// parseCurlStep turns one curl line into a plain HTTP request. Anything it cannot
// express (shell pipelines, unknown flags, no URL) is returned as an error so the
// caller reports a loud failure instead of skipping the step.
func parseCurlStep(doc string, line int, raw string) (docStep, error) {
	step := docStep{doc: doc, line: line, raw: raw, headers: map[string]string{}, method: http.MethodGet}
	if m := docVerdictRE.FindStringSubmatch(raw); m != nil {
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return step, fmt.Errorf("bad verdict %q: %v", m[1], err)
		}
		step.claimed = n
		step.hasVerdict = true
	}
	// The shell-construct check runs on the line with the verdict comment removed:
	// the verdict itself ("->") would otherwise read as a redirect.
	body := docVerdictRE.ReplaceAllString(raw, "")
	if bad := replayShellRE.FindString(body); bad != "" {
		return step, fmt.Errorf("shell construct %q cannot be expressed as one HTTP request", bad)
	}
	toks, err := shellTokens(body)
	if err != nil {
		return step, err
	}
	if len(toks) == 0 || toks[0] != "curl" {
		return step, fmt.Errorf("not a curl invocation: %q", body)
	}
	args := toks[1:]
	missing := func(flag string) (docStep, error) {
		return step, fmt.Errorf("flag %s is missing its value", flag)
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-X" || a == "--request":
			if i+1 >= len(args) {
				return missing(a)
			}
			i++
			step.method = strings.ToUpper(args[i])
		case strings.HasPrefix(a, "-X") && len(a) > 2:
			step.method = strings.ToUpper(a[2:])
		case a == "-H" || a == "--header":
			if i+1 >= len(args) {
				return missing(a)
			}
			i++
			name, value, ok := strings.Cut(args[i], ":")
			if !ok {
				return step, fmt.Errorf("header %q is not \"Name: value\"", args[i])
			}
			step.headers[strings.TrimSpace(name)] = strings.TrimSpace(value)
		case a == "-d" || a == "--data" || a == "--data-raw" || a == "--data-binary":
			if i+1 >= len(args) {
				return missing(a)
			}
			i++
			step.body = args[i]
		case a == "--url":
			if i+1 >= len(args) {
				return missing(a)
			}
			i++
			step.url = args[i]
		case replayIgnoredFlags[a]:
			// tolerated presentation flag — no effect on the request
		case replayValueFlags[a]:
			if i+1 >= len(args) {
				return missing(a)
			}
			i++
		case strings.HasPrefix(a, "-") && a != "-":
			return step, fmt.Errorf("unsupported curl flag %q: the recipe gate cannot execute this step honestly", a)
		default:
			if step.url != "" {
				return step, fmt.Errorf("unexpected extra argument %q after the URL %q", a, step.url)
			}
			step.url = a
		}
	}
	if step.url == "" {
		return step, fmt.Errorf("curl step carries no URL")
	}
	return step, nil
}

// rewriteStepURL points a step at the booted in-process server: absolute URLs lose
// their scheme+host, $BASE/${BASE} indirection is resolved, path-only URLs are
// taken as-is against baseURL.
func rewriteStepURL(raw, baseURL string) (string, error) {
	u := strings.TrimSpace(raw)
	u = strings.ReplaceAll(u, "${BASE}", baseURL)
	u = strings.ReplaceAll(u, "$BASE", baseURL)
	if strings.HasPrefix(u, "http://") || strings.HasPrefix(u, "https://") {
		parsed, err := url.Parse(u)
		if err != nil {
			return "", fmt.Errorf("unparseable URL %q: %v", raw, err)
		}
		rest := parsed.RequestURI()
		if rest == "" {
			rest = "/"
		}
		return baseURL + rest, nil
	}
	if strings.HasPrefix(u, "/") {
		return baseURL + u, nil
	}
	return "", fmt.Errorf("URL %q is neither absolute (http://…) nor $BASE-relative", raw)
}

// executeStep issues one parsed step against the live server. A step that sets no
// Authorization header gets the gate's own bearer token, so recipes that only
// document the happy path still exercise the real handlers.
func executeStep(ctx context.Context, step docStep, baseURL string, client *http.Client) (int, error) {
	full, err := rewriteStepURL(step.url, baseURL)
	if err != nil {
		return 0, err
	}
	var body io.Reader
	if step.body != "" {
		body = strings.NewReader(step.body)
	}
	req, err := http.NewRequestWithContext(ctx, step.method, full, body)
	if err != nil {
		return 0, err
	}
	hasAuth := false
	for name, value := range step.headers {
		if strings.EqualFold(name, "Authorization") {
			hasAuth = true
		}
		req.Header.Set(name, value)
	}
	if !hasAuth {
		req.Header.Set("Authorization", "Bearer test-token")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// replayServer is one booted server a recipe block can execute against: its base
// URL and the client the replay issues through.
type replayServer struct {
	baseURL string
	client  *http.Client
}

// replayServers is the posture-routing seam. Every block runs against the server
// its OWN text declares: the default (enforcing) server unless the block says
// "CR_REQUIRE_AGENT_SIG=false", in which case it needs the gate-off server.
// There is deliberately no fallback — a block that declares a posture the caller
// cannot provide FAILS, because replaying it against the other server would
// measure the opposite of what its verdicts claim.
type replayServers struct {
	defaultPosture replayServer
	gateOff        func() (replayServer, error) // nil: no gate-off server is wired
}

// forBlock picks the server one block executes against, reporting a finding and
// returning ok=false when the declared posture is unavailable.
func (s replayServers) forBlock(doc string, blk docBlock, res *[]claimResult) (replayServer, bool) {
	if blk.posture != "false" {
		return s.defaultPosture, true
	}
	if s.gateOff == nil {
		*res = append(*res, doccheckResult(doc, blk.postureLine, fmt.Sprintf(
			"doc=%s line=%d block declares CR_REQUIRE_AGENT_SIG=false but this replay has no gate-off server wired: expected=the block executed against a server booted with the gate off observed=no such server (refusing to replay it against the enforcing server, where its verdicts would measure the opposite posture)",
			doc, blk.postureLine)))
		return replayServer{}, false
	}
	target, err := s.gateOff()
	if err != nil {
		*res = append(*res, doccheckResult(doc, blk.postureLine, fmt.Sprintf(
			"doc=%s line=%d block declares CR_REQUIRE_AGENT_SIG=false and the gate-off server could not be obtained: %v",
			doc, blk.postureLine, err)))
		return replayServer{}, false
	}
	return target, true
}

// replayDocRecipes is the CR-GAP-062 detector: it parses every marked block in one
// doc and EXECUTES each curl step in order against the server that block declares,
// comparing each observed status to the step's "# -> NNN" verdict. Findings come
// back in the same shape as every other claim finding. executed/verdicts are
// returned so the negative control can prove the replay is non-vacuous (requests
// really were issued) and that verdicts really were counted.
func replayDocRecipes(doc, text string, servers replayServers) (res []claimResult, executed, verdicts int) {
	blocks, parseFails := parseDoccheckBlocks(doc, text)
	res = append(res, parseFails...)
	if len(blocks) == 0 {
		return res, 0, 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), docReplayBudget)
	defer cancel()

	for _, blk := range blocks {
		// Count the block's declared verdicts BEFORE the posture lookup: a
		// block that names a posture this replay cannot provide still carries
		// its "# -> NNN" claims, and the totals must reflect what was scanned.
		blockVerdicts := 0
		for _, s := range blk.steps {
			if s.hasVerdict {
				blockVerdicts++
			}
		}
		verdicts += blockVerdicts
		target, ok := servers.forBlock(doc, blk, &res)
		if !ok {
			continue
		}
		if blockVerdicts == 0 {
			res = append(res, doccheckResult(doc, blk.markerLine, fmt.Sprintf(
				"doc=%s line=%d marked block carries no verdict: expected=at least one curl step with a '# -> NNN' status claim observed=0 (marker %s)",
				doc, blk.markerLine, doccheckMarker)))
		}
		for _, s := range blk.steps {
			if s.parseErr != nil {
				res = append(res, doccheckResult(doc, s.line, fmt.Sprintf(
					"doc=%s line=%d unparseable curl step: %v — raw: %s", doc, s.line, s.parseErr, s.raw)))
				continue
			}
			status, err := executeStep(ctx, s, target.baseURL, target.client)
			if err != nil {
				res = append(res, doccheckResult(doc, s.line, fmt.Sprintf(
					"doc=%s line=%d curl step could not be executed: %v (url=%s)", doc, s.line, err, s.url)))
				continue
			}
			executed++
			if s.hasVerdict && status != s.claimed {
				res = append(res, doccheckResult(doc, s.line, fmt.Sprintf(
					"doc=%s line=%d claimed=%03d observed=%d url=%s", doc, s.line, s.claimed, status, s.url)))
			}
		}
		if ctx.Err() != nil {
			res = append(res, doccheckResult(doc, blk.markerLine, fmt.Sprintf(
				"doc=%s line=%d recipe replay exceeded the %s deadline: the marked block did not finish", doc, blk.markerLine, docReplayBudget)))
			break
		}
	}
	return res, executed, verdicts
}

// replayDocSet runs the recipe replay over a doc set, returning every finding plus
// the totals the caller logs (docs scanned, steps executed, verdicts counted).
func replayDocSet(docs map[string]bool, repoRoot string, servers replayServers) ([]claimResult, int, int, int) {
	var res []claimResult
	executed, verdicts := 0, 0
	for doc := range docs {
		raw, err := os.ReadFile(filepath.Join(repoRoot, doc))
		if err != nil {
			res = append(res, doccheckResult(doc, 0, fmt.Sprintf(
				"recipe scan: cannot read %s: %v", doc, err)))
			continue
		}
		r, e, v := replayDocRecipes(doc, string(raw), servers)
		res = append(res, r...)
		executed += e
		verdicts += v
	}
	return res, len(docs), executed, verdicts
}

// ---------- negative control ----------

// makeLiveDefaultProbes returns the id-keyed kind=default probes. The two
// CR-GAP-062 claims are measured live (imported production constant / live
// deliver); everything else falls through to liveDefault.
func makeLiveDefaultProbes(client *http.Client, baseURL string, sign docsClaimsSigner) func(string) (any, error) {
	return func(claimID string) (any, error) {
		switch claimID {
		case "MESH-ROUTE-CAP-4096":
			// The id is historical (CR-GAP-062 seeded it against the 4096 literal
			// that DF-CRIER-187 removed): docs/mesh-protocol.md now claims the
			// route table is bounded by the configured MaxPendingRequests. The
			// live cap is the production constant, imported — never a duplicated
			// literal.
			return mesh.DefaultMeshConfig("").MaxPendingRequests, nil
		case "TTL-SECONDS-CLAIM-IGNORED":
			return liveTTLDeliverySeconds(client, baseURL, sign)
		case "DEFAULT-NEVER-EXPIRES-WIRE-VALUE":
			return liveNeverExpiresWireValue(client, baseURL, sign)
		default:
			return liveDefault(claimID)
		}
	}
}

// liveNeverExpiresWireValue measures the RAW JSON value the live server puts in
// expires_at for a stored message that never expires (ttl_seconds=0) — the
// DF-CRIER-182 contract: nil, because the wire value is JSON null and the key
// stays present. The pre-fix zero time reaches this claim as a non-nil string
// and fails it, which is what makes the claim non-vacuous. A MISSING key is a
// probe error, never a null: absent means "no expiry applies" (the webhook
// paths), a different state from null.
func liveNeverExpiresWireValue(client *http.Client, baseURL string, sign docsClaimsSigner) (any, error) {
	body := `{"payload":{"never_expires_probe":true},"ttl_seconds":0}`
	path := "/agents/" + docsClaimsNeverExpiresProbeAgent + "/inbox"
	req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	// INT-018: the wire VALUE of expires_at is the subject, so the delivery is
	// made as a genuine sender (this identity holds a real key here) rather
	// than against a server with the gate switched off.
	hdrs, herr := sign.headers(docsClaimsNeverExpiresProbeAgent, http.MethodPost, path)
	if herr != nil {
		return nil, herr
	}
	setHeaders(req, hdrs)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var wire struct {
		ExpiresAt json.RawMessage `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode deliver response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("deliver answered %d, want 201 + expires_at", resp.StatusCode)
	}
	got := strings.TrimSpace(string(wire.ExpiresAt))
	if got == "" {
		return nil, fmt.Errorf("expires_at key is ABSENT on a stored delivery; want present-and-null")
	}
	if got == "null" {
		return nil, nil
	}
	var iso string
	if err := json.Unmarshal(wire.ExpiresAt, &iso); err != nil {
		return nil, fmt.Errorf("expires_at = %s, want null or an RFC 3339 string", got)
	}
	return iso, nil
}

// liveTTLDeliverySeconds measures what the live server actually does with a
// documented ttl_seconds: deliver with ttl_seconds=3600 (the doc claims the
// setting is ignored and expiry is hard-coded to 24h) and report the lifetime the
// response's expires_at implies, in seconds.
func liveTTLDeliverySeconds(client *http.Client, baseURL string, sign docsClaimsSigner) (any, error) {
	body := `{"payload":{"ttl_probe":true},"ttl_seconds":3600}`
	path := "/agents/" + docsClaimsTTLProbeAgent + "/inbox"
	req, err := http.NewRequest(http.MethodPost, baseURL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	// INT-018: the TTL arithmetic is the subject; the delivery is signed as the
	// identity it is addressed to, which holds a real key in this harness.
	hdrs, herr := sign.headers(docsClaimsTTLProbeAgent, http.MethodPost, path)
	if herr != nil {
		return nil, herr
	}
	setHeaders(req, hdrs)
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var wire struct {
		Transport string  `json:"transport"`
		ExpiresAt *string `json:"expires_at"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&wire); err != nil {
		return nil, fmt.Errorf("decode deliver response: %w", err)
	}
	if resp.StatusCode != http.StatusCreated || wire.ExpiresAt == nil {
		return nil, fmt.Errorf("deliver answered %d with expires_at=%v, want 201 + expires_at",
			resp.StatusCode, wire.ExpiresAt)
	}
	exp, err := time.Parse(time.RFC3339, *wire.ExpiresAt)
	if err != nil {
		return nil, fmt.Errorf("expires_at %q is not RFC 3339: %w", *wire.ExpiresAt, err)
	}
	return int(exp.Sub(start).Round(time.Second).Seconds()), nil
}

// liveWebhookDefaultMode measures the accept a webhook delivery gets when both the
// request and the agent leave delivery_mode unset — the spec states that is
// "async" (default), and this probe proves it live.
func liveWebhookDefaultMode(client *http.Client, baseURL string) (int, error) {
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"echo":true}`)
	}))
	defer sink.Close()

	priv, err := registerAgentWithWebhook(client, baseURL, docsClaimsWebhookProbeAgent, sink.URL+"/hook")
	if err != nil {
		return 0, err
	}
	path := "/agents/" + docsClaimsWebhookProbeAgent + "/inbox"
	req, err := http.NewRequest(http.MethodPost, baseURL+path,
		strings.NewReader(`{"payload":{"mode_probe":true}}`))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	// INT-018: delivery_mode is the subject here, not sender proof — so the
	// delivery arrives as a genuine sender, signed with the key this identity
	// registered with its webhook.
	setHeaders(req, agentSigHeaders(docsClaimsWebhookProbeAgent, priv, http.MethodPost, path))
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// liveWebhookTargetIdentity measures the DF-CRIER-175 claim: a delivery to a
// webhook-configured agent is accepted with 202, and the POST that reaches the
// sink names the agent it is FOR — X-Crier-Target on the request and
// crier.target in the envelope — while X-Crier-Agent carries the SENDER, whose
// meaning must not have changed.
func liveWebhookTargetIdentity(client *http.Client, baseURL string, sign docsClaimsSigner) (int, error) {
	var mu sync.Mutex
	var gotHeader http.Header
	var gotBody []byte
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		gotHeader, gotBody = r.Header.Clone(), b
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"echo":true}`)
	}))
	defer sink.Close()

	if _, err := registerAgentWithWebhook(client, baseURL, docsClaimsTargetProbeAgent, sink.URL+"/hook"); err != nil {
		return 0, err
	}
	path := "/agents/" + docsClaimsTargetProbeAgent + "/inbox"
	req, err := http.NewRequest(http.MethodPost, baseURL+path,
		strings.NewReader(`{"payload":{"target_probe":true},"sender":"agent-a"}`))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	// INT-018: the outbound identity headers are the subject, so the delivery is
	// made by the sender the body names — agent-a, whose real key this harness
	// holds — and the response status stays the accept the claim pins (202).
	hdrs, herr := sign.headers("agent-a", http.MethodPost, path)
	if herr != nil {
		return 0, herr
	}
	setHeaders(req, hdrs)
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	status := resp.StatusCode

	// The agent's delivery mode is the server default (async), so the POST
	// arrives in the background — wait for the sink, then assert on what it saw.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		seen := gotHeader
		body := gotBody
		mu.Unlock()
		if seen != nil {
			if got := seen.Get("X-Crier-Target"); got != docsClaimsTargetProbeAgent {
				return 0, fmt.Errorf("outbound X-Crier-Target = %q, want %q (spec §3: the header must name the agent the delivery is FOR)", got, docsClaimsTargetProbeAgent)
			}
			if got := seen.Get("X-Crier-Agent"); got != "agent-a" {
				return 0, fmt.Errorf("outbound X-Crier-Agent = %q, want the SENDER agent-a (its meaning must not change)", got)
			}
			var wire struct {
				Crier struct {
					Target string `json:"target"`
					Sender string `json:"sender"`
				} `json:"crier"`
			}
			if err := json.Unmarshal(body, &wire); err != nil {
				return 0, fmt.Errorf("decode outbound envelope %q: %w", body, err)
			}
			if wire.Crier.Target != docsClaimsTargetProbeAgent {
				return 0, fmt.Errorf("envelope crier.target = %q, want %q", wire.Crier.Target, docsClaimsTargetProbeAgent)
			}
			if wire.Crier.Sender != "agent-a" {
				return 0, fmt.Errorf("envelope crier.sender = %q, want agent-a", wire.Crier.Sender)
			}
			return status, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("no POST reached the sink for %s within 5s (status %d)", docsClaimsTargetProbeAgent, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// liveWebhookSenderToken measures the DF-CRIER-11 claim: the envelope's
// `crier.sender` is a SCALAR on the wire. It delivers with an explicit sender
// to a webhook-configured probe agent, captures the raw POST the booted server
// made, and inspects the JSON TOKEN TYPE of `crier.sender`.
//
// Only the token type is load-bearing (the value's row is
// liveWebhookTargetIdentity's): an OBJECT token is exactly the shape
// specs/WEBHOOK-DELIVERY.md §3 used to draw and the defect this claim pins, so
// it is reported as an error naming the observed shape — no `*string` unmarshal
// that would coerce the shape away, and no reliance on the template-expansion
// path (`{{crier.sender.agent_id}}` is a path that resolves to NOTHING against a
// scalar, so a template probe would silently render `""` and pass vacuously).
func liveWebhookSenderToken(client *http.Client, baseURL string) (int, error) {
	const sender = "agent-scalar-probe"

	var mu sync.Mutex
	var gotBody []byte
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		if len(gotBody) == 0 { // first POST wins: the probe agent may also be health-probed
			gotBody = b
		}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"echo":true}`)
	}))
	defer sink.Close()

	if _, err := registerAgentWithWebhook(client, baseURL, docsClaimsSenderProbeAgent, sink.URL+"/hook"); err != nil {
		return 0, err
	}
	// INT-018: the crier.sender TOKEN TYPE is the subject, so the delivery must
	// arrive as the sender it names — that identity is registered with a real
	// key here and signs the request, keeping the claim measured on the
	// enforcing server.
	senderPriv, err := registerIdentityWithKey(client, baseURL, sender)
	if err != nil {
		return 0, err
	}
	path := "/agents/" + docsClaimsSenderProbeAgent + "/inbox"
	body := fmt.Sprintf(`{"payload":{"sender_shape_probe":true},"sender":%q}`, sender)
	req, err := http.NewRequest(http.MethodPost, baseURL+path,
		strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	setHeaders(req, agentSigHeaders(sender, senderPriv, http.MethodPost, path))
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	status := resp.StatusCode

	// The probe agent's delivery mode is the server default (async), so the POST
	// arrives in the background — wait for the sink before judging the token.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		raw := gotBody
		mu.Unlock()
		if len(raw) > 0 {
			var wire struct {
				Crier map[string]json.RawMessage `json:"crier"`
			}
			if err := json.Unmarshal(raw, &wire); err != nil {
				return 0, fmt.Errorf("decode outbound envelope %q: %w", raw, err)
			}
			tok, present := wire.Crier["sender"]
			if !present {
				return 0, fmt.Errorf("outbound body carries no crier.sender key (delivered with sender %q): %s", sender, raw)
			}
			if got := strings.TrimSpace(string(tok)); len(got) == 0 || got[0] != '"' {
				return 0, fmt.Errorf("outbound crier.sender token = %s, want a JSON STRING like %q (spec §3: the sender is a scalar, not a PeerRef object): %s",
					got, sender, raw)
			}
			var v string
			if err := json.Unmarshal(tok, &v); err != nil {
				return 0, fmt.Errorf("outbound crier.sender token %s is not a JSON string: %w", tok, err)
			}
			if v != sender {
				return 0, fmt.Errorf("outbound crier.sender = %q, want the sender the deliver named (%q)", v, sender)
			}
			return status, nil
		}
		if time.Now().After(deadline) {
			return 0, fmt.Errorf("no POST reached the sink for %s within 5s (deliver status %d)", docsClaimsSenderProbeAgent, status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// liveRegisterStatus registers an agent whose webhook object is MALFORMED on
// purpose and returns the status the server ANSWERED (resp.StatusCode) — the
// status the guide's §8.1 quotes for exactly these bodies. A 400 refuses the
// registration and creates nothing (so the probe id stays free run after run);
// a 201 would mean the strict webhook decoder drifted.
func liveRegisterStatus(client *http.Client, baseURL, id, webhookJSON string) (int, error) {
	body := fmt.Sprintf(`{"id":%q,"public_key":%q,"webhook":%s}`, id, strings.Repeat("ab", 32), webhookJSON)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/agents", strings.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

// registerAgentWithWebhook registers the probe identity with a REAL keypair and a
// webhook attached, NO delivery_mode, so the accept the server gives it IS the
// server's own default. The private half is returned because INT-018 makes an
// ordinary delivery prove its sender: the probe signs with it. A 409 means the
// identity was already registered this run — still observable, but the caller
// gets no key, which the probe reports rather than absorbing.
func registerAgentWithWebhook(client *http.Client, baseURL, id, webhookURL string) (ed25519.PrivateKey, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	body := fmt.Sprintf(`{"id":%q,"public_key":%q,"webhook":{"url":%q}}`, id, hex.EncodeToString(pub), webhookURL)
	req, err := http.NewRequest(http.MethodPost, baseURL+"/agents", strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusConflict {
		return nil, fmt.Errorf("register %s with webhook: status %d, want 201", id, resp.StatusCode)
	}
	return priv, nil
}

// ---------- negative control ----------

// TestDocsClaimsDetectorNegativeControl proves the detector is alive on every CI
// run: the SAME verify functions are driven against a synthetic in-memory claim set
// that must produce a failure for (i) a wrong expectation and (ii) a claim whose
// quote is absent from its doc. If either stops failing, the detector is dead.
func TestDocsClaimsDetectorNegativeControl(t *testing.T) {
	parallelBoot(t)
	set := claimsFile{
		Claims: []docClaim{
			{ID: "NEG-WRONG-EXPECTATION", Kind: "count", Doc: "README.md", Quote: "17 endpoints", Expect: 99},
			{ID: "NEG-MISSING-ANCHOR", Kind: "route", Doc: "README.md", Quote: "this quote does not exist in any doc", Expect: "/health"},
			{ID: "NEG-HEALTHY", Kind: "route", Doc: "README.md", Quote: "17 endpoints", Expect: "/health"},
		},
	}
	probes := probeSet{
		readDoc: func(doc string) (string, error) {
			return "# stub doc\n17 endpoints here\n", nil
		},
		scanPaths: func(doc string) ([]string, error) { return nil, nil },
		probeRoute: func(path string) (int, error) {
			if path == "/health" {
				return http.StatusOK, nil
			}
			return http.StatusNotFound, nil
		},
		probeCount: func(claimID string) (any, error) {
			if claimID == "NEG-WRONG-EXPECTATION" {
				return 13, nil // the doc-pinned 13 — the detector must flag expect 99
			}
			return nil, fmt.Errorf("no probe for %s", claimID)
		},
	}

	anchors := probes.verifyAnchors(set)
	counts := probes.verifyCounts(set)
	routes := probes.verifyRoutesAndScanned(set)

	foundAnchorFailure := false
	for _, r := range anchors {
		if r.claim.ID == "NEG-MISSING-ANCHOR" {
			foundAnchorFailure = true
		}
		if r.claim.ID == "NEG-HEALTHY" {
			t.Errorf("negative control: healthy claim NEG-HEALTHY failed anchors: %s", r.msg)
		}
	}
	if !foundAnchorFailure {
		t.Error("negative control: the detector did NOT report the missing quote (anchor check is dead)")
	}

	foundCountFailure := false
	for _, r := range counts {
		if r.claim.ID == "NEG-WRONG-EXPECTATION" {
			foundCountFailure = true
		}
	}
	if !foundCountFailure {
		t.Error("negative control: the detector did NOT report the wrong expectation (count check is dead)")
	}

	for _, r := range routes {
		if r.claim.ID == "NEG-HEALTHY" {
			t.Errorf("negative control: healthy claim NEG-HEALTHY failed routes: %s", r.msg)
		}
	}
	// ── CR-GAP-062 recipe replay negative control ────────────────────────────────
	// The SAME replay code is driven against synthetic doc text and the REAL
	// booted server. Every case below must keep holding or the gate is dead:
	//   (a) a marked block whose curl step carries no verdict → failure
	//   (b) a wrong verdict (claimed 404, live 200) → failure naming both
	//   (c) a correct verdict → NO failure, and a request really reached the
	//       live server (positive control, non-vacuous)
	//   (d) a marker with no fenced block → failure
	msgs := func(rs []claimResult) []string {
		out := make([]string, 0, len(rs))
		for _, r := range rs {
			out = append(out, r.msg)
		}
		return out
	}
	has := func(rs []claimResult, subs ...string) bool {
		for _, r := range rs {
			match := true
			for _, s := range subs {
				if !strings.Contains(r.msg, s) {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}

	baseURL, client, _ := bootDocsClaimsServer(t)
	var hits atomic.Int64
	counting := *client
	counting.Transport = countingTransport{next: client.Transport, n: &hits}

	synthetic := strings.Join([]string{
		"# synthetic recipe doc",            // 1
		"",                                  // 2
		doccheckMarker,                      // 3
		"```bash",                           // 4
		"curl -s $BASE/health",              // 5  (a) no verdict
		"```",                               // 6
		"",                                  // 7
		doccheckMarker,                      // 8
		"```bash",                           // 9
		"  curl -s $BASE/health   # -> 404", // 10 (b) wrong verdict (indented on purpose)
		"```",                               // 11
		"",                                  // 12
		doccheckMarker,                      // 13
		"```bash",                           // 14
		"$ curl -s -o /dev/null -w '%{http_code}' $BASE/health   # -> 200", // 15 (c) correct, prompt-prefixed
		"```",          // 16
		"",             // 17
		doccheckMarker, // 18 (d) no fenced block after it
		"",             // 19
		doccheckMarker, // 20 (e) declares a posture this replay cannot provide
		"```bash",      // 21
		// 22 — the block declares the gate off, but the caller wires only the
		// default server. Replaying it there would measure the wrong posture, so
		// the detector must REFUSE the block and say why.
		"CR_REQUIRE_AGENT_SIG=false ./bin/crier serve",
		"curl -s $BASE/health   # -> 200", // 23
		"```",                             // 24
	}, "\n")

	res, executed, verdicts := replayDocRecipes("SYNTHETIC-RECIPES.md", synthetic,
		replayServers{defaultPosture: replayServer{baseURL: baseURL, client: &counting}})

	if !has(res, "line=3", "carries no verdict") {
		t.Errorf("negative control (a): a marked block whose curl step carries no '# -> NNN' verdict was NOT reported: %v", msgs(res))
	}
	if !has(res, "line=10", "claimed=404", "observed=200") {
		t.Errorf("negative control (b): the wrong verdict (claimed=404, live=200) was NOT reported with claimed vs observed: %v", msgs(res))
	}
	if has(res, "line=15") || has(res, "line=13") {
		t.Errorf("negative control (c): the correctly-marked block was reported as a failure: %v", msgs(res))
	}
	if !has(res, "line=18", "no following fenced code block") {
		t.Errorf("negative control (d): a marker with no fenced block was NOT reported: %v", msgs(res))
	}
	if !has(res, "line=22", "no gate-off server wired") {
		t.Errorf("negative control (e): a block that declares CR_REQUIRE_AGENT_SIG=false was NOT refused when no gate-off server was wired (it must never be replayed against the enforcing server): %v", msgs(res))
	}
	if executed < 3 {
		t.Errorf("negative control (c): only %d recipe step(s) executed — the replay never issued the requests", executed)
	}
	if verdicts != 3 {
		t.Errorf("negative control: counted %d verdicts, want 3 (block a has none, b 1, c 1, d none, e 1)", verdicts)
	}
	if hits.Load() < 1 {
		t.Error("negative control (c): NO request reached the live server — the positive control is vacuous")
	}
	t.Logf("(a) block whose curl step carries no verdict reported=%v", has(res, "line=3", "carries no verdict"))
	t.Logf("(b) wrong verdict (claimed=404 observed=200) reported=%v", has(res, "line=10", "claimed=404", "observed=200"))
	t.Logf("(c) correct block clean=%v requests_issued_against_live_server=%d", !has(res, "line=15"), hits.Load())
	t.Logf("(d) marker with no fenced block reported=%v", has(res, "line=18", "no following fenced code block"))
	for _, m := range msgs(res) {
		t.Logf("    synthetic finding: %s", m)
	}
	t.Logf("recipe replay negative control: executed=%d verdicts=%d live_server_requests=%d findings=%d",
		executed, verdicts, hits.Load(), len(res))
}

// TestDoccheckPostureRouting is the positive control for the posture seam: the
// SAME unsigned delivery is replayed as 401 against the enforcing server (the
// block says nothing) and as 201 against a server the block asks for with
// "CR_REQUIRE_AGENT_SIG=false". Routing is what makes both verdicts true at
// once; if a block were silently replayed on the wrong server, one of the two
// would fail — which is exactly why the docs state posture per block instead of
// retargeting the claims.
func TestDoccheckPostureRouting(t *testing.T) {
	// Use os.Setenv so this works alongside t.Parallel() in parallelBoot;
	// CRIER_PORT=0 tells the server to bind an ephemeral port per INT-CI-014.
	// The boot helper bootDocsClaimsServerWith already calls freePort(t) to
	// acquire a free port, and CRIER_PORT=0 ensures the bind uses :0 (ephemeral)
	// rather than any fixed port such as 45699.
	if err := os.Setenv("CRIER_PORT", "0"); err != nil {
		t.Fatalf("set CRIER_PORT: %v", err)
	}
	parallelBoot(t)
	defaultBase, defaultClient, _ := bootDocsClaimsServerWith(t, nil)

	registerAgent(t, defaultClient, defaultBase, "bob")

	gateOffBase, gateOffClient, _ := bootDocsClaimsServerWith(t, map[string]string{"CR_REQUIRE_AGENT_SIG": "false"})
	registerAgent(t, gateOffClient, gateOffBase, "bob")

	synthetic := strings.Join([]string{
		"# posture routing",
		"",
		doccheckMarker,
		"```bash",
		`curl -s -X POST $BASE/agents/bob/inbox -H 'Content-Type: application/json' -d '{"payload":{"p":1}}'   # -> 401`,
		"```",
		"",
		doccheckMarker,
		"```bash",
		"# this walkthrough is not about sender proof",
		"CR_REQUIRE_AGENT_SIG=false ./bin/crier serve",
		`curl -s -X POST $BASE/agents/bob/inbox -H 'Content-Type: application/json' -d '{"payload":{"p":1}}'   # -> 201`,
		"```",
	}, "\n")

	res, executed, verdicts := replayDocRecipes("SYNTHETIC-POSTURE.md", synthetic, replayServers{
		defaultPosture: replayServer{baseURL: defaultBase, client: defaultClient},
		gateOff: func() (replayServer, error) {
			return replayServer{baseURL: gateOffBase, client: gateOffClient}, nil
		},
	})
	for _, r := range res {
		t.Errorf("posture routing finding: %s", r.msg)
	}
	if executed != 2 || verdicts != 2 {
		t.Fatalf("replay executed=%d verdicts=%d, want 2 and 2 — both postures must really be exercised", executed, verdicts)
	}
}

// TestDoccheckContradictoryPostureIsReported proves a block that names BOTH
// postures is refused: one block is replayed against one server, so silently
// taking the last line would hide a mixed recipe.
func TestDoccheckContradictoryPostureIsReported(t *testing.T) {
	synthetic := strings.Join([]string{
		doccheckMarker,
		"```bash",
		"CR_REQUIRE_AGENT_SIG=false ./bin/crier serve",
		`curl -s $BASE/agents/bob/inbox   # -> 401`,
		"CR_REQUIRE_AGENT_SIG=true",
		"```",
	}, "\n")
	res, _, _ := replayDocRecipes("SYNTHETIC-MIXED.md", synthetic, replayServers{})
	found := false
	for _, r := range res {
		if strings.Contains(r.msg, "contradictory boot postures") {
			found = true
		}
	}
	if !found {
		t.Fatalf("a block declaring both postures was NOT reported: %v", res)
	}
}

// countingTransport records every request that actually reaches the wire, so the
// recipe negative control can prove it is non-vacuous.
type countingTransport struct {
	next http.RoundTripper
	n    *atomic.Int64
}

func (c countingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	c.n.Add(1)
	next := c.next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

// TestCountStampedBuildPathsNegativeControl proves the DF-CRIER-171 build-path
// claim's probe is alive, on the same files the real claim reads: a copy of the
// Makefile + both Dockerfiles + the release builder (CR-FEAT-028 added
// scripts/release-artifacts.sh to the probe, since it compiles the binaries a
// tester downloads) measures 6 stamped build paths; dropping the stamp from one
// file (the pre-fix Dockerfile, which built with `-ldflags "-s -w"` alone, or
// the release builder, which would ship an unidentifiable asset) must FAIL
// naming that file; and a scan that finds no `go build` at all must fail as
// vacuous rather than report 0 successes.
func TestCountStampedBuildPathsNegativeControl(t *testing.T) {
	repoRoot := resolveRepoRoot(t)
	files := []string{"Makefile", "Dockerfile", "Dockerfile.mcp", "scripts/release-artifacts.sh"}

	stage := func(t *testing.T, transform func(name, text string) string) string {
		t.Helper()
		dir := t.TempDir()
		for _, name := range files {
			raw, err := os.ReadFile(filepath.Join(repoRoot, name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			dst := filepath.Join(dir, name)
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				t.Fatalf("mkdir for %s: %v", name, err)
			}
			if err := os.WriteFile(dst, []byte(transform(name, string(raw))), 0o644); err != nil {
				t.Fatalf("write %s: %v", name, err)
			}
		}
		return dir
	}

	t.Run("healthy tree measures every build path", func(t *testing.T) {
		dir := stage(t, func(_, text string) string { return text })
		got, err := countStampedBuildPaths(dir)
		if err != nil {
			t.Fatalf("healthy copy: %v", err)
		}
		if n, ok := got.(int); !ok || n != 6 {
			t.Errorf("healthy copy measured %v, want 6 stamped build paths", got)
		}
	})

	t.Run("unstamped dockerfile fails", func(t *testing.T) {
		// The pre-fix Dockerfile: no buildinfo stamp at all.
		dir := stage(t, func(name, text string) string {
			if name == "Dockerfile" {
				return strings.ReplaceAll(text, "internal/buildinfo.Version=", "internal/buildinfo.NOT_STAMPED=")
			}
			return text
		})
		if _, err := countStampedBuildPaths(dir); err == nil {
			t.Error("probe passed a Dockerfile that stamps nothing — the DF-CRIER-171 gate is dead")
		} else if !strings.Contains(err.Error(), "Dockerfile") {
			t.Errorf("probe error does not name the unstamped file: %v", err)
		}
	})

	t.Run("unstamped release builder fails", func(t *testing.T) {
		// CR-FEAT-028: the release builder is the path that produces what a
		// tester downloads, so an unstamped `go build` there must be caught too.
		dir := stage(t, func(name, text string) string {
			if name == "scripts/release-artifacts.sh" {
				return strings.ReplaceAll(text, "internal/buildinfo.Version=", "internal/buildinfo.NOT_STAMPED=")
			}
			return text
		})
		if _, err := countStampedBuildPaths(dir); err == nil {
			t.Error("probe passed a release builder that stamps nothing — the release artifacts could ship without an identity")
		} else if !strings.Contains(err.Error(), "release-artifacts.sh") {
			t.Errorf("probe error does not name the unstamped release builder: %v", err)
		}
	})

	t.Run("no build path at all fails as vacuous", func(t *testing.T) {
		dir := stage(t, func(_, text string) string {
			return strings.ReplaceAll(text, "go build", "go-build")
		})
		if _, err := countStampedBuildPaths(dir); err == nil {
			t.Error("probe reported success with no build path found — a vacuous 0 is not evidence")
		}
	})
}

// TestCountReleaseAssetsNegativeControl proves the CR-FEAT-028 asset-count probe
// is alive. The claim ("every release publishes 8 assets") is only worth
// anything if the number is re-measured from the release builder rather than
// pinned, AND if a target list that has silently shrunk or been emptied is
// refused rather than quietly measuring a smaller release: a published release
// that tells Mac testers the front door is closed for them is the failure this
// probe exists to catch, and an empty list must never read as "0 assets, all
// good".
func TestCountReleaseAssetsNegativeControl(t *testing.T) {
	repoRoot := resolveRepoRoot(t)
	const script = "scripts/release-artifacts.sh"
	const targets = "linux/amd64 linux/arm64 darwin/arm64"
	raw, err := os.ReadFile(filepath.Join(repoRoot, script))
	if err != nil {
		t.Fatalf("read %s: %v", script, err)
	}

	stage := func(t *testing.T, transform func(string) string) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "scripts"), 0o755); err != nil {
			t.Fatalf("mkdir scripts: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, script), []byte(transform(string(raw))), 0o644); err != nil {
			t.Fatalf("write %s: %v", script, err)
		}
		return dir
	}

	t.Run("the shipped tree measures the published set", func(t *testing.T) {
		got, err := countReleaseAssets(repoRoot)
		if err != nil {
			t.Fatalf("the real tree: %v", err)
		}
		if n, ok := got.(int); !ok || n != 8 {
			t.Errorf("the real tree measured %v, want 8 assets (3 targets x 2 binaries + installer + SHA256SUMS)", got)
		}
	})

	t.Run("a dropped platform measures the smaller set", func(t *testing.T) {
		dir := stage(t, func(text string) string {
			return strings.ReplaceAll(text, targets, "linux/amd64 linux/arm64")
		})
		got, err := countReleaseAssets(dir)
		if err != nil {
			t.Fatalf("two-target copy: %v", err)
		}
		if n, ok := got.(int); !ok || n != 6 {
			t.Errorf("two-target copy measured %v, want 6 — the probe is not reading the default target list", got)
		}
	})

	t.Run("an EMPTY target list is refused, not measured as 2", func(t *testing.T) {
		dir := stage(t, func(text string) string {
			return strings.ReplaceAll(text, targets, "")
		})
		if _, err := countReleaseAssets(dir); err == nil {
			t.Error("probe accepted an empty RELEASE_TARGETS default — a release shipping no platform is not a smaller release")
		}
	})

	t.Run("a malformed target is refused", func(t *testing.T) {
		dir := stage(t, func(text string) string {
			return strings.ReplaceAll(text, targets, "linux-amd64")
		})
		if _, err := countReleaseAssets(dir); err == nil {
			t.Error("probe accepted a target that is not an <os>/<arch> pair")
		}
	})
}
