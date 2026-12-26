package kanbanbridge

import (
	"strings"
	"testing"
)

const valid = `{"version":"crier.kanban.create.v2","sender":"planner","source_namespace":"research","destination":{"board":"ops-board","tenant":"blue-team"},"title":"Check service readiness","body":"Inspect\nservice","assignee":"reviewer","goal":true,"goal_max_turns":5,"key":"request-20261213-0001","correlation_id":"conversation-00000001"}`

func TestParse(t *testing.T) {
	r, err := Parse([]byte(valid))
	if err != nil || r.GoalMaxTurns == nil || *r.GoalMaxTurns != 5 {
		t.Fatalf("valid request: %#v %v", r, err)
	}
	cases := map[string]string{
		"duplicate nested":  strings.Replace(valid, `"tenant":"blue-team"`, `"tenant":"blue-team","tenant":"x"`, 1),
		"duplicate root":    strings.Replace(valid, `"sender":"planner"`, `"sender":"planner","sender":"other"`, 1),
		"unknown":           strings.Replace(valid, `"sender":"planner"`, `"sender":"planner","extra":true`, 1),
		"missing namespace": strings.Replace(valid, `"source_namespace":"research",`, ``, 1),
		"missing tenant":    strings.Replace(valid, `,"tenant":"blue-team"`, ``, 1),
		"bad slug":          strings.Replace(valid, `ops-board`, `ops.board`, 1),
		"body control":      strings.Replace(valid, `Inspect\nservice`, `Inspect\u0000service`, 1),
		"unbounded goal":    strings.Replace(valid, `"goal_max_turns":5`, `"goal_max_turns":21`, 1),
		"fractional goal":   strings.Replace(valid, `"goal_max_turns":5`, `"goal_max_turns":1.0`, 1),
		"false numeric":     strings.Replace(valid, `"goal":true`, `"goal":false`, 1),
		"missing null goal": strings.Replace(valid, `,"goal_max_turns":5`, ``, 1),
		"ambiguous title":   strings.Replace(valid, `Check service readiness`, `-x`, 1),
		"trailing":          valid + ` {}`,
		"oversize":          strings.Replace(valid, `Inspect\nservice`, strings.Repeat("x", 32768), 1),
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := Parse([]byte(raw)); err == nil {
				t.Fatal("accepted invalid request")
			}
		})
	}
	single := strings.Replace(strings.Replace(valid, `"goal":true`, `"goal":false`, 1), `"goal_max_turns":5`, `"goal_max_turns":null`, 1)
	if _, err := Parse([]byte(single)); err != nil {
		t.Fatalf("single goal: %v", err)
	}
}
