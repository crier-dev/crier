package harness

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/crier-dev/crier/internal/fabric"
)

// This file is the born-tagging spawn hook (CRIER-TAG-001, same pattern as
// OPERATOR-66): when a delivery opts in with dispatch identity AND a fabric
// config, the child process is BORN TAGGED — the binding row is written and
// MEMORY_FABRIC_TAGS is on the child's environment BEFORE cmd.Run(), never
// guessed afterwards from cwd or a process default. The identity is whatever
// the delivery resolved at spawn time; the hook never infers one.
//
// Three behaviour arms, in order of evaluation:
//
//  1. tagging requested + identity INCOMPLETE (blank project / task /
//     session) -> the spawn is REFUSED: no process starts, ExitCode -1 and
//     the typed refusal (ErrSpawnRefused via errors.As, text on StartError).
//     Nothing silent.
//  2. fabric configured but unreachable / refusing transiently -> the spawn
//     PROCEEDS UNTAGGED and the degraded reason lands on
//     ExecResult.FabricDegraded (data on the result, never a log-only side
//     effect). The child environment carries no tag variable at all.
//  3. fabric NOT configured (nil scope, or a config with a blank BaseURL) ->
//     byte-identical behaviour to the untagged baseline; the child env is
//     untouched.

// FabricScope is one delivery's opt-in dispatch identity for born tagging.
// The zero value means "untagged, unchanged behaviour": a delivery that never
// sees this type keeps today's spawn semantics exactly.
type FabricScope struct {
	// SessionID is the child session key (the binding row's primary key).
	SessionID string
	// Project is the resolved project id. Required, never inferred.
	Project string
	// TaskID is the resolved dispatch task id. Required, never inferred.
	TaskID string
	// Mode is the dispatch mode tag (e.g. "live"). Optional.
	Mode string
	// Tags are extra tags the delivery wants on the child beyond the identity
	// keys. They are advisory, never identity.
	Tags map[string]string
	// Config enables born tagging for this spawn. Config comes from explicit
	// values supplied by the caller — base URL, api-key ENV VAR NAME, timeout
	// — never a package-level global. A nil pointer, or a *fabric.Config with
	// a blank BaseURL, means DISABLED (untagged, unchanged behaviour).
	Config *fabric.Config
}

// ErrSpawnRefused marks every identity refusal. A refusal must never be
// downgraded into a degraded spawn: errors.As(err, &fabric.IdentityError{})
// through this wrapper names the blank field at the receipt layer.
var ErrSpawnRefused = errors.New("fabric spawn refused")

// fabricTagging is the result of applying a spec's FabricScope to a spawn.
type fabricTagging struct {
	// tags is the single extra env entry for the child, or nil when the
	// spawn proceeds untagged.
	tags []string
	// degraded is the recorded unreachable/declined reason; empty means the
	// binding row was written (or the hook was disabled).
	degraded string
}

// applyFabricScope runs the born-tagging hook for one child. It either
// returns the tag env entry (binding row written), a degrade note, or a
// refusal error.
func applyFabricScope(ctx context.Context, scope *FabricScope) (fabricTagging, error) {
	if scope == nil || scope.Config == nil || !scope.Config.Enabled() {
		return fabricTagging{}, nil
	}

	id := fabric.Identity{
		SessionID: scope.SessionID,
		Project:   scope.Project,
		TaskID:    scope.TaskID,
		Mode:      scope.Mode,
		Tags:      scope.Tags,
	}
	if err := fabric.ValidateIdentity(id); err != nil {
		return fabricTagging{}, fmt.Errorf("%w: %w", ErrSpawnRefused, err)
	}

	client, err := fabric.New(*scope.Config, fabric.Deps{Env: os.Getenv})
	if err != nil {
		return fabricTagging{degraded: err.Error()}, nil
	}
	citation, err := client.Tag(ctx, id)
	if err != nil {
		// The identity validated above, so a Tag error reaching here is a
		// fail-closed class the client treats as a refusal; the spawn must
		// not run half-tagged.
		return fabricTagging{}, fmt.Errorf("%w: %w", ErrSpawnRefused, err)
	}
	if !citation.Tagged() {
		return fabricTagging{degraded: citation.Degraded}, nil
	}
	return fabricTagging{
		tags: []string{fabric.TagsEnv + "=" + fabric.TagsValue(id)},
	}, nil
}

// injectTags appends the tag env to the child's environment, preserving the
// spec's existing inheritance semantics: a non-nil spec.Env is extended
// as-is, and a nil spec.Env falls back to an os.Environ-derived list (the
// same list a nil exec.Cmd.Env inherits).
func injectTags(base []string, tags []string) []string {
	if base == nil {
		base = os.Environ()
	}
	return append(append([]string{}, base...), tags...)
}

// spawnRefusedResult builds the execResult for a refused spawn: nothing
// started, ExitCode -1, the refusal named on StartError.
func spawnRefusedResult(err error) execResult {
	return execResult{
		ExitCode:   -1,
		StartError: err.Error(),
	}
}
