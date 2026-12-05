package ci_test

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// INT-CI-052: the blocking cell's echo sink must not be a silent external
// dependency again. The bunker-matrix job's battery step is required to run
// behind scripts/with-ci-echo-sink.sh, which fails closed with a
// machine-readable "sink unavailable: ..." reason before any deploy when
// SINK_URL is unset or its sink is unreachable and non-local, and otherwise
// starts/health-checks a runner-local copy of deploy/crier-ci-sink.py. This
// contract pins the workflow to that wrapper (and to the matrix arguments it
// wraps) so a future edit cannot silently remove the preflight.
func TestBunkerWorkflowRunsMatrixBehindEchoSinkWrapper(t *testing.T) {
	raw, err := os.ReadFile(repoPath(".github", "workflows", "bunker-e2e.yml"))
	if err != nil {
		t.Fatalf("read bunker workflow: %v", err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name string `yaml:"name"`
				Run  string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	if err := yaml.Unmarshal(raw, &workflow); err != nil {
		t.Fatalf("parse bunker workflow: %v", err)
	}
	job, ok := workflow.Jobs["bunker-matrix"]
	if !ok {
		t.Fatal("bunker-e2e.yml has no bunker-matrix job")
	}

	var battery *string
	for i, step := range job.Steps {
		if strings.Contains(step.Run, "bunker-matrix.sh") {
			battery = &job.Steps[i].Run
			break
		}
	}
	if battery == nil {
		t.Fatal("bunker-matrix job has no step invoking scripts/bunker-matrix.sh")
	}

	if !strings.Contains(*battery, "scripts/with-ci-echo-sink.sh") {
		t.Errorf("matrix battery step no longer runs behind the sink preflight wrapper (INT-CI-052):\n%s", *battery)
	}
	// All original matrix arguments must survive the wrapping — except the
	// --sink value: the workflow caller expands "$SINK_URL" before the wrapper
	// starts, so pre-expansion there is expected and the wrapper itself must
	// rewrite the --sink argument (asserted in
	// TestEchoSinkWrapperRewritesSinkArgvAndParentDeathBindsSink below).
	// Requiring `--sink "$SINK_URL"` here would lock in the broken seam.
	for _, arg := range []string{
		`--host "$BUNKER_HOST"`,
		"--port 30011",
		`--agent "$BUNKER_AGENT"`,
		`--server "$BUNKER_SERVER"`,
	} {
		if !strings.Contains(*battery, arg) {
			t.Errorf("matrix battery step lost argument %q after wrapping:\n%s", arg, *battery)
		}
	}
}

// INT-CI-052 R4 (run 47505542532): the substituted sink runs on the CI runner,
// but the matrix client runs INSIDE the crier container on the remote bunker
// host — for that container, the runner's 127.0.0.1 is unreachable. The
// workflow must therefore resolve a runner-reachable advertise host
// (CI_SINK_ADVERTISE_HOST) and set the step-level SINK_URL from it.
func TestBunkerWorkflowAdvertisesRunnerReachableSinkHost(t *testing.T) {
	raw, err := os.ReadFile(repoPath(".github", "workflows", "bunker-e2e.yml"))
	if err != nil {
		t.Fatalf("read bunker workflow: %v", err)
	}
	src := string(raw)
	for _, marker := range []string{
		"CI_SINK_ADVERTISE_HOST",
		"tailscale ip -4",
		"hostname -I",
		"SINK_URL: http://${{ steps.sinkhost.outputs.host }}:19012",
	} {
		if !strings.Contains(src, marker) {
			t.Errorf("bunker-e2e.yml lost the runner-reachable sink marker %q", marker)
		}
	}
}

// The preflight's fail-closed vocabulary is part of the contract: the wrapper
// and its selftest must keep printing the machine-readable
// "sink unavailable: ..." token on every refusal path.
func TestEchoSinkWrapperKeepsMachineReadableRefusalToken(t *testing.T) {
	wrapper, err := os.ReadFile(repoPath("scripts", "with-ci-echo-sink.sh"))
	if err != nil {
		t.Fatalf("read wrapper: %v", err)
	}
	if !strings.Contains(string(wrapper), "sink unavailable:") {
		t.Error("scripts/with-ci-echo-sink.sh no longer emits the machine-readable 'sink unavailable:' refusal token")
	}
	// INT-CI-052 R1 (run 47502269937): a dead non-local SINK_URL must be
	// substituted with a runner-local sink on loopback, not refused. Pin the
	// substitution marker so a future edit cannot silently drop the redirect.
	if !strings.Contains(string(wrapper), "is not runner-local — substituting a runner-local sink") {
		t.Error("scripts/with-ci-echo-sink.sh no longer substitutes a runner-local sink for a non-local SINK_URL")
	}
	// INT-CI-052 R4: the fallback must rewrite to the advertise host
	// (CI_SINK_ADVERTISE_HOST, default loopback), not a hardcoded 127.0.0.1 —
	// a remote bunker container cannot reach the runner's loopback.
	for _, marker := range []string{
		"CI_SINK_ADVERTISE_HOST",
		`http://${advertise_host}:$port`,
	} {
		if !strings.Contains(string(wrapper), marker) {
			t.Errorf("scripts/with-ci-echo-sink.sh lost the advertise-host marker %q", marker)
		}
	}
	selftest, err := os.ReadFile(repoPath("scripts", "with-ci-echo-sink-selftest.sh"))
	if err != nil {
		t.Fatalf("read selftest: %v", err)
	}
	if !strings.Contains(string(selftest), "sink unavailable") {
		t.Error("scripts/with-ci-echo-sink-selftest.sh no longer asserts the 'sink unavailable' refusal token")
	}
}

// INT-CI-052 R2: the loopback rewrite must reach the matrix through ARGV, not
// only the environment. The workflow caller expands "$SINK_URL" before the
// wrapper starts, so an env-only export never reaches scripts/bunker-matrix.sh
// (it reads --sink from argv) — the wrapper must rebuild its argv with every
// --sink value replaced by the loopback URL. The wrapper must also bind the
// sink it starts to the wrapper's lifetime via CRIER_CI_SINK_PDEATHSIG, so a
// SIGKILL'd wrapper cannot orphan the sink and leave the port occupied.
func TestEchoSinkWrapperRewritesSinkArgvAndParentDeathBindsSink(t *testing.T) {
	wrapper, err := os.ReadFile(repoPath("scripts", "with-ci-echo-sink.sh"))
	if err != nil {
		t.Fatalf("read wrapper: %v", err)
	}
	src := string(wrapper)
	for _, marker := range []string{
		`--sink=*)`,                    // rewrites the --sink=<url> argv form
		`argv+=("--sink" "$SINK_URL")`, // rewrites the --sink <url> argv form
		"CRIER_CI_SINK_PDEATHSIG=1",    // parent-death-binds the started sink
	} {
		if !strings.Contains(src, marker) {
			t.Errorf("scripts/with-ci-echo-sink.sh lost the marker %q (argv rewrite / parent-death binding)", marker)
		}
	}
	sink, err := os.ReadFile(repoPath("deploy", "crier-ci-sink.py"))
	if err != nil {
		t.Fatalf("read tracked sink: %v", err)
	}
	if !strings.Contains(string(sink), "PR_SET_PDEATHSIG") {
		t.Error("deploy/crier-ci-sink.py no longer honors CRIER_CI_SINK_PDEATHSIG via prctl(PR_SET_PDEATHSIG)")
	}
}
