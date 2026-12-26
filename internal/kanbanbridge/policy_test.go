package kanbanbridge

import "testing"

func TestAuthorizeAndDigests(t *testing.T) {
	req, err := Parse([]byte(valid))
	if err != nil {
		t.Fatal(err)
	}
	id := Identity{Agent: "planner", Realm: "research", BodyBound: true}
	grant := Grant{Agent: "planner", Realm: "research", Board: "ops-board", Tenant: "blue-team", Assignees: []string{"reviewer"}, AllowGoal: true, MaxGoalTurns: 5}
	if err := Authorize(id, req, []Grant{grant}); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Identity, *Request){
		"missing proof":  func(i *Identity, _ *Request) { i.BodyBound = false },
		"spoof sender":   func(i *Identity, _ *Request) { i.Agent = "other" },
		"spoof realm":    func(i *Identity, _ *Request) { i.Realm = "other" },
		"wrong board":    func(_ *Identity, r *Request) { r.Destination.Board = "other" },
		"wrong tenant":   func(_ *Identity, r *Request) { r.Destination.Tenant = "other" },
		"wrong assignee": func(_ *Identity, r *Request) { r.Assignee = "other" },
		"excess budget":  func(_ *Identity, r *Request) { n := 6; r.GoalMaxTurns = &n },
	} {
		t.Run(name, func(t *testing.T) {
			i, r := id, req
			mutate(&i, &r)
			if Authorize(i, r, []Grant{grant}) == nil {
				t.Fatal("allowed")
			}
		})
	}
	if Authorize(id, req, nil) == nil {
		t.Fatal("empty policy allowed")
	}
	changed := req
	changed.CorrelationID = "another-correlation-01"
	if ScopeDigest(id, changed) != ScopeDigest(id, req) || IntentDigest(changed) == IntentDigest(req) {
		t.Fatal("correlation binding failed")
	}
	changed = req
	changed.Destination.Board = "other"
	if ScopeDigest(id, changed) == ScopeDigest(id, req) {
		t.Fatal("board not in scope")
	}
}
