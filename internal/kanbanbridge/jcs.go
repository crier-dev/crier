package kanbanbridge

// jcs.go — RFC 8785 (JSON Canonicalization Scheme) serialization for the
// crier-kanban-http/2 destination intent object (specs/CRIER-HERMES-REMOTE-HTTP-V2.md §6).
//
// The destination protocol binds a lowercase hex SHA-256 of the JCS bytes of
// `intent` exactly as transmitted, and both sides must RECOMPUTE the digest
// rather than trust the submitted one. Only the value shapes the intent object
// can carry are supported (string, boolean, null, non-negative integer,
// objects, arrays); anything else is an error, never a silent approximation.
//
// String escaping follows ECMA-262 JSON.stringify as incorporated by RFC 8785:
// only quotation mark, reverse solidus and the C0 control characters are
// escaped (with the short escapes \b \t \n \f \r where applicable, else
// \u00xx with lowercase hex); every other code point is emitted literally as
// UTF-8. Object members are ordered by their UTF-16 code-unit sequences.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"
)

// jcsCanonical serializes v to RFC 8785 canonical JSON bytes.
func jcsCanonical(v any) (string, error) {
	var b strings.Builder
	if err := jcsValue(&b, v); err != nil {
		return "", err
	}
	return b.String(), nil
}

func jcsValue(b *strings.Builder, v any) error {
	switch t := v.(type) {
	case nil:
		b.WriteString("null")
	case bool:
		if t {
			b.WriteString("true")
		} else {
			b.WriteString("false")
		}
	case string:
		jcsString(b, t)
	case int:
		b.WriteString(strconv.FormatInt(int64(t), 10))
	case int64:
		b.WriteString(strconv.FormatInt(t, 10))
	case uint64:
		b.WriteString(strconv.FormatUint(t, 10))
	case map[string]any:
		b.WriteByte('{')
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return jcsKeyLess(keys[i], keys[j]) })
		for i, k := range keys {
			if i > 0 {
				b.WriteByte(',')
			}
			jcsString(b, k)
			b.WriteByte(':')
			if err := jcsValue(b, t[k]); err != nil {
				return err
			}
		}
		b.WriteByte('}')
	case []any:
		b.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				b.WriteByte(',')
			}
			if err := jcsValue(b, item); err != nil {
				return err
			}
		}
		b.WriteByte(']')
	default:
		return fmt.Errorf("jcs: unsupported value type %T", v)
	}
	return nil
}

// jcsKeyLess orders two member names by their UTF-16 code-unit sequences
// (RFC 8785 §3.2.3), which differs from byte-wise UTF-8 comparison only for
// supplementary code points against certain BMP values — both are handled.
func jcsKeyLess(a, b string) bool {
	if a == b {
		return false
	}
	if strings.HasPrefix(b, a) {
		return true
	}
	if strings.HasPrefix(a, b) {
		return false
	}
	au := utf16.Encode([]rune(a))
	bu := utf16.Encode([]rune(b))
	for i := 0; i < len(au) && i < len(bu); i++ {
		if au[i] != bu[i] {
			return au[i] < bu[i]
		}
	}
	return len(au) < len(bu)
}

// jcsString appends s as a canonical JSON string per RFC 8785 §3.2.2.2.
// s must be valid UTF-8 without unpaired surrogates (Go strings produced by
// strict UTF-8 validation satisfy this; intent values are validated upstream).
func jcsString(b *strings.Builder, s string) {
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString(`\"`)
		case '\\':
			b.WriteString(`\\`)
		case '\b':
			b.WriteString(`\b`)
		case '\f':
			b.WriteString(`\f`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
}

// jcsIntent is the exact crier-kanban-http/2 intent object. Every field is
// required; NotBefore is JSON null for immediate work (the only shape this
// wire version produces — timed requests are refused at ingress, §F5).
type jcsIntent struct {
	SourcePrincipal    string
	SourceRealm        string
	CorrelationID      string
	Title              string
	Body               string
	Assignee           string
	GoalMode           bool
	GoalMaxTurns       int
	CompletionContract string
	NotBefore          struct{}
}

func (d jcsIntent) object() map[string]any {
	return map[string]any{
		"source_principal":    d.SourcePrincipal,
		"source_realm":        d.SourceRealm,
		"correlation_id":      d.CorrelationID,
		"title":               d.Title,
		"body":                d.Body,
		"assignee":            d.Assignee,
		"goal_mode":           d.GoalMode,
		"goal_max_turns":      d.GoalMaxTurns,
		"completion_contract": d.CompletionContract,
		"not_before":          nil,
	}
}

// IntentSHA256 returns the lowercase hex RFC 8785 JCS SHA-256 of the intent
// exactly as it will be transmitted. The value is deterministic given the
// validated request and the grant: replays derive it again, and a grant
// change that alters the transmitted budget therefore produces a digest the
// destination will answer INTENT_CONFLICT — surfaced as an uncertain outcome,
// never a silent create.
func IntentSHA256(d jcsIntent) (string, error) {
	if d.GoalMaxTurns < 1 {
		return "", errors.New("intent goal_max_turns must be positive")
	}
	if d.CompletionContract != "local-only" {
		return "", errors.New("intent completion_contract must be local-only for this protocol version")
	}
	canonical, err := jcsCanonical(d.object())
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(canonical))
	return hex.EncodeToString(sum[:]), nil
}
