package kanbanbridge

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"hash"
)

// Identity is only to be constructed by an ingress which has verified the
// sender's registered key, exact request body, and registered realm together.
// Populating it from the untrusted request is not authentication.
type Identity struct {
	Agent, Realm string
	BodyBound    bool
}

type Grant struct {
	Agent        string   `json:"agent"`
	Realm        string   `json:"realm"`
	Board        string   `json:"board"`
	Tenant       string   `json:"tenant"`
	Assignees    []string `json:"assignees"`
	AllowGoal    bool     `json:"allow_goal"`
	AllowSingle  bool     `json:"allow_single"`
	MaxGoalTurns int      `json:"max_goal_turns"`
	Quota        Quota    `json:"quota"`
}

// Authorize uses exact matching only. A zero policy denies all requests.
// The canonical empty realm IS the default realm, so an empty id.Realm is
// valid; population is checked on the agent id and the body-bound flag.
func Authorize(id Identity, req Request, grants []Grant) error {
	if !id.BodyBound || id.Agent == "" || id.Agent != req.Sender || id.Realm != req.SourceNamespace {
		return errors.New("unauthenticated")
	}
	for _, g := range grants {
		if g.Agent != id.Agent || g.Realm != id.Realm || g.Board != req.Destination.Board || g.Tenant != req.Destination.Tenant {
			continue
		}
		for _, assignee := range g.Assignees {
			if assignee != req.Assignee || req.Goal == nil {
				continue
			}
			if *req.Goal && g.AllowGoal && req.GoalMaxTurns != nil && *req.GoalMaxTurns <= g.MaxGoalTurns {
				return nil
			}
			if !*req.Goal && g.AllowSingle && req.GoalMaxTurns == nil {
				return nil
			}
		}
	}
	return errors.New("not authorized")
}

func field(h hash.Hash, s string) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(s)))
	_, _ = h.Write(n[:])
	_, _ = h.Write([]byte(s))
}

// ScopeDigest is a deterministic destination key derived from the verified
// identity and explicit destination, not from a caller-controlled key alone.
func ScopeDigest(id Identity, req Request) string {
	h := sha256.New()
	for _, s := range []string{Version, id.Agent, id.Realm, req.Destination.Board, req.Destination.Tenant, req.Key} {
		field(h, s)
	}
	return hex.EncodeToString(h.Sum(nil))
}

// IntentDigest binds every wire field, including correlation, to a reservation.
// Parse must be called first: this method is not a validator.
func IntentDigest(req Request) string {
	h := sha256.New()
	for _, s := range []string{req.Version, req.Sender, req.SourceNamespace, req.Destination.Board, req.Destination.Tenant, req.Title, req.Body, req.Assignee, req.Key, req.CorrelationID} {
		field(h, s)
	}
	if req.Goal == nil {
		field(h, "missing")
	} else if *req.Goal {
		field(h, "true")
	} else {
		field(h, "false")
	}
	if req.GoalMaxTurns == nil {
		field(h, "null")
	} else {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(*req.GoalMaxTurns))
		_, _ = h.Write(n[:])
	}
	return hex.EncodeToString(h.Sum(nil))
}
