package kanbanbridge

import (
	"os"
	"path/filepath"
	"testing"
)

func validPolicyJSON() []byte {
	return []byte(`{
  "version": "crier.kanban.policy.v1",
  "revision": 3,
  "grants": [
    {
      "agent": "planner",
      "realm": "research",
      "board": "ops-board",
      "tenant": "blue-team",
      "assignees": ["reviewer"],
      "allow_goal": true,
      "allow_single": false,
      "max_goal_turns": 5,
      "quota": {"per_minute": 10, "max_outstanding": 2}
    }
  ]
}`)
}

func writePolicy(t *testing.T, raw []byte, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.json")
	if err := os.WriteFile(path, raw, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPolicyLoadAndExactMatch(t *testing.T) {
	p, err := LoadPolicy(writePolicy(t, validPolicyJSON(), 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if p.Revision != 3 || len(p.Grants) != 1 {
		t.Fatalf("policy: %+v", p)
	}
	if p.GrantFor("planner", "research", "ops-board", "blue-team") == nil {
		t.Fatal("exact grant not found")
	}
	// Every near-miss dimension must miss: realm, board, tenant, agent.
	for _, q := range [][4]string{
		{"planner", "research", "finance-board", "blue-team"},
		{"planner", "research", "ops-board", "red-team"},
		{"planner", "other", "ops-board", "blue-team"},
		{"other", "research", "ops-board", "blue-team"},
	} {
		if p.GrantFor(q[0], q[1], q[2], q[3]) != nil {
			t.Fatalf("near-miss matched: %v", q)
		}
	}
	// The default realm is its own value: "" never equals "research".
	if p.GrantFor("planner", "", "ops-board", "blue-team") != nil {
		t.Fatal("empty realm must not wildcard")
	}
}

func TestPolicyZeroGrantsDenyAll(t *testing.T) {
	raw := []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[]}`)
	p, err := LoadPolicy(writePolicy(t, raw, 0o600))
	if err != nil {
		t.Fatal(err)
	}
	if p.GrantFor("planner", "research", "ops-board", "blue-team") != nil {
		t.Fatal("empty grants must deny")
	}
}

func TestPolicyRefusals(t *testing.T) {
	cases := map[string][]byte{
		"bad version":       []byte(`{"version":"other","revision":0,"grants":[]}`),
		"unknown field":     []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[],"extra":1}`),
		"duplicate member":  []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[],"grants":[]}`),
		"trailing":          []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[]} trailing`),
		"negative revision": []byte(`{"version":"crier.kanban.policy.v1","revision":-1,"grants":[]}`),
		"empty tenant":      []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[{"agent":"a","realm":"","board":"b","tenant":"","assignees":["x"],"allow_single":true,"max_goal_turns":5}]}`),
		"no assignees":      []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[{"agent":"a","realm":"","board":"b","tenant":"t","assignees":[],"allow_single":true,"max_goal_turns":5}]}`),
		"no mode":           []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[{"agent":"a","realm":"","board":"b","tenant":"t","assignees":["x"],"max_goal_turns":5}]}`),
		"bad turns":         []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[{"agent":"a","realm":"","board":"b","tenant":"t","assignees":["x"],"allow_single":true,"max_goal_turns":21}]}`),
		"quota too big":     []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[{"agent":"a","realm":"","board":"b","tenant":"t","assignees":["x"],"allow_single":true,"max_goal_turns":5,"quota":{"per_minute":601}}]}`),
		"dup tuple": []byte(`{"version":"crier.kanban.policy.v1","revision":0,"grants":[
			{"agent":"a","realm":"","board":"b","tenant":"t","assignees":["x"],"allow_single":true,"max_goal_turns":5},
			{"agent":"a","realm":"","board":"b","tenant":"t","assignees":["x"],"allow_goal":true,"max_goal_turns":5}]}`),
	}
	for name, raw := range cases {
		if _, err := LoadPolicy(writePolicy(t, raw, 0o600)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
}

func TestPolicyFileHygiene(t *testing.T) {
	if _, err := LoadPolicy("relative/policy.json"); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := LoadPolicy(writePolicy(t, validPolicyJSON(), 0o664)); err == nil {
		t.Fatal("group-writable policy accepted")
	}
	if _, err := LoadPolicy(filepath.Join(t.TempDir(), "missing.json")); err == nil {
		t.Fatal("missing policy accepted")
	}
}
