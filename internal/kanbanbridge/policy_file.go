package kanbanbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"unicode/utf8"
)

// PolicyVersion is the only policy document version this build accepts.
const PolicyVersion = "crier.kanban.policy.v1"

// Hard ceilings for operator-supplied quota numbers. Values are policy, the
// bounds are implementation.
const (
	maxPerMinuteQuota     = 600
	maxOutstandingQuota   = 16
	maxPolicyBytes        = 1 << 20
	defaultGoalTurnsFloor = 1
	defaultGoalTurnsCeil  = 20
)

// Quota bounds one grant's request rate and unfinished work. Zero disables the
// limit; hard caps above refuse the policy at load.
type Quota struct {
	PerMinute      int `json:"per_minute"`
	MaxOutstanding int `json:"max_outstanding"`
}

// Grant is one explicit administrator mapping from a verified principal and
// source realm to a destination board and tenant. See policy.go for the type.

// Policy is a validated administrator policy document.
type Policy struct {
	Version  string  `json:"version"`
	Revision int     `json:"revision"`
	Grants   []Grant `json:"grants"`
}

var realmPattern = regexp.MustCompile(`^$|^[a-z0-9][a-z0-9._-]{0,63}$`)

// LoadPolicy reads and fully validates a policy file. A policy that fails any
// check is an error: callers must leave the adapter disabled rather than serve
// a weaker policy. The file must be owner-writable only (no group/other write
// bits) and owned by the invoking user or root.
func LoadPolicy(path string) (*Policy, error) {
	if path == "" || path[0] != '/' {
		return nil, errors.New("absolute policy file path required")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("policy file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("policy file is not a regular file")
	}
	if info.Size() > maxPolicyBytes {
		return nil, errors.New("policy file too large")
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, errors.New("policy file must not be writable by group or others")
	}
	if err := checkPolicyOwner(path, info); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("policy file: %w", err)
	}
	if !utf8.Valid(raw) {
		return nil, errors.New("policy file must be UTF-8")
	}
	return ParsePolicy(raw)
}

// ParsePolicy validates the exact policy grammar: one UTF-8 JSON object, no
// duplicate members, no unknown fields, no trailing data.
func ParsePolicy(raw []byte) (*Policy, error) {
	var p Policy
	if len(raw) == 0 || len(raw) > maxPolicyBytes || !utf8.Valid(raw) {
		return nil, errors.New("invalid policy encoding or size")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanValue(dec); err != nil {
		return nil, errors.New("invalid JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing JSON")
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&p); err != nil {
		return nil, errors.New("invalid policy field")
	}
	if p.Version != PolicyVersion {
		return nil, errors.New("unsupported policy version")
	}
	if p.Revision < 0 {
		return nil, errors.New("policy revision must be nonnegative")
	}
	seen := map[string]bool{}
	for i := range p.Grants {
		g := &p.Grants[i]
		if !identifier.MatchString(g.Agent) || !realmPattern.MatchString(g.Realm) || !boardSlug.MatchString(g.Board) {
			return nil, fmt.Errorf("grant %d: invalid identifiers", i)
		}
		if g.Tenant == "" || !identifier.MatchString(g.Tenant) {
			return nil, fmt.Errorf("grant %d: tenant must be an explicit nonempty identifier", i)
		}
		if len(g.Assignees) == 0 {
			return nil, fmt.Errorf("grant %d: assignees required", i)
		}
		for _, a := range g.Assignees {
			if !identifier.MatchString(a) {
				return nil, fmt.Errorf("grant %d: invalid assignee %q", i, a)
			}
		}
		if !g.AllowGoal && !g.AllowSingle {
			return nil, fmt.Errorf("grant %d: at least one mode required", i)
		}
		if g.MaxGoalTurns < defaultGoalTurnsFloor || g.MaxGoalTurns > defaultGoalTurnsCeil {
			return nil, fmt.Errorf("grant %d: max_goal_turns must be 1..20", i)
		}
		if g.Quota.PerMinute < 0 || g.Quota.PerMinute > maxPerMinuteQuota || g.Quota.MaxOutstanding < 0 || g.Quota.MaxOutstanding > maxOutstandingQuota {
			return nil, fmt.Errorf("grant %d: quota out of range", i)
		}
		key := g.Agent + "\x00" + g.Realm + "\x00" + g.Board + "\x00" + g.Tenant
		if seen[key] {
			return nil, fmt.Errorf("grant %d: duplicate tuple", i)
		}
		seen[key] = true
	}
	return &p, nil
}

// GrantFor returns the single exact-tuple grant, or nil. There are no
// wildcards, defaults, or conversions between names.
func (p *Policy) GrantFor(agent, realm, board, tenant string) *Grant {
	for i := range p.Grants {
		g := &p.Grants[i]
		if g.Agent == agent && g.Realm == realm && g.Board == board && g.Tenant == tenant {
			return g
		}
	}
	return nil
}
