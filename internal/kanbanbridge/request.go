// Package kanbanbridge implements the Crier→Hermes kanban card bridge over
// the crier-kanban-http/2 destination protocol
// (specs/CRIER-HERMES-REMOTE-HTTP-V2.md). It is opt-in, disabled unless
// explicitly armed and configured, and refuses stock destinations.
package kanbanbridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const Version = "crier.kanban.create.v2"
const maxRequest = 32768

var identifier = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
var boardSlug = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
var token = regexp.MustCompile(`^[A-Za-z0-9._:-]{16,128}$`)

// Request is untrusted data. Validating it does not authenticate or authorize it.
type Request struct {
	Version         string      `json:"version"`
	Sender          string      `json:"sender"`
	SourceNamespace string      `json:"source_namespace"`
	Destination     Destination `json:"destination"`
	Title           string      `json:"title"`
	Body            string      `json:"body"`
	Assignee        string      `json:"assignee"`
	Goal            *bool       `json:"goal"`
	GoalMaxTurns    *int        `json:"goal_max_turns"`
	Key             string      `json:"key"`
	CorrelationID   string      `json:"correlation_id"`
}

type Destination struct {
	Board  string `json:"board"`
	Tenant string `json:"tenant"`
}

// Parse rejects duplicate members, omitted fields, unknown fields and coercions.
// It must be called only after the caller has bounded raw input to 32768 bytes.
func Parse(raw []byte) (Request, error) {
	var r Request
	if len(raw) == 0 || len(raw) > maxRequest || !utf8.Valid(raw) {
		return r, errors.New("invalid request encoding or size")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := scanValue(dec); err != nil {
		return r, errors.New("invalid JSON object")
	}
	if _, err := dec.Token(); err != io.EOF {
		return r, errors.New("trailing JSON")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
		return r, errors.New("object required")
	}
	for _, name := range []string{"version", "sender", "source_namespace", "destination", "title", "body", "assignee", "goal", "goal_max_turns", "key", "correlation_id"} {
		if _, ok := fields[name]; !ok {
			return r, fmt.Errorf("missing field: %s", name)
		}
	}
	var destination map[string]json.RawMessage
	if err := json.Unmarshal(fields["destination"], &destination); err != nil || destination == nil {
		return r, errors.New("destination object required")
	}
	if _, ok := destination["board"]; !ok {
		return r, errors.New("board required")
	}
	if _, ok := destination["tenant"]; !ok {
		return r, errors.New("tenant required")
	}
	strict := json.NewDecoder(bytes.NewReader(raw))
	strict.DisallowUnknownFields()
	if err := strict.Decode(&r); err != nil {
		return Request{}, errors.New("invalid field")
	}
	if r.Version != Version {
		return Request{}, errors.New("unsupported version")
	}
	if !identifier.MatchString(r.Sender) || !identifier.MatchString(r.SourceNamespace) || !boardSlug.MatchString(r.Destination.Board) || !identifier.MatchString(r.Destination.Tenant) || !identifier.MatchString(r.Assignee) || !token.MatchString(r.Key) || !token.MatchString(r.CorrelationID) {
		return Request{}, errors.New("invalid identifier")
	}
	if !validText(r.Title, 200, false) || strings.TrimSpace(r.Title) != r.Title || strings.HasPrefix(r.Title, "-") || !validText(r.Body, 16384, true) {
		return Request{}, errors.New("invalid text")
	}
	if r.Goal == nil || (*r.Goal && (r.GoalMaxTurns == nil || *r.GoalMaxTurns < 1 || *r.GoalMaxTurns > 20)) || (!*r.Goal && r.GoalMaxTurns != nil) {
		return Request{}, errors.New("invalid goal")
	}
	return r, nil
}

func validText(s string, limit int, multiline bool) bool {
	if len(s) == 0 || len(s) > limit || strings.TrimSpace(s) == "" {
		return false
	}
	for _, c := range s {
		if unicode.IsControl(c) && (!multiline || (c != '\n' && c != '\t')) {
			return false
		}
	}
	return true
}

// scanValue walks the JSON token stream so duplicate keys cannot be hidden in
// nested objects. Unknown members are separately rejected by the typed decoder.
func scanValue(dec *json.Decoder) error {
	t, err := dec.Token()
	if err != nil {
		return err
	}
	d, ok := t.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := k.(string)
			if !ok || seen[key] {
				return errors.New("duplicate member")
			}
			seen[key] = true
			if err := scanValue(dec); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim('}') {
			return errors.New("invalid object")
		}
	case '[':
		for dec.More() {
			if err := scanValue(dec); err != nil {
				return err
			}
		}
		end, err := dec.Token()
		if err != nil || end != json.Delim(']') {
			return errors.New("invalid array")
		}
	default:
		return errors.New("invalid delimiter")
	}
	return nil
}
