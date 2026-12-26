// This file implements the apply_patch tool: one call carries a whole patch
// (add / update / move / delete, any number of files) in the codex apply_patch
// format. It replaces the former separate write and edit tools, so a
// multi-file change lands as one call and the model keeps one editing tool in
// context. The parser and matcher live in internal/patch; this file owns the
// workspace-path policy, the /rewind snapshots, and persistence.
package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/judge"
	"github.com/getan/golder/internal/patch"
	"github.com/getan/golder/internal/permissions"
)

// ApplyPatchTool edits files under Root via an apply_patch-format patch.
type ApplyPatchTool struct {
	// Root bounds all writes; a path resolving outside Root is rejected. Empty
	// Root defaults to the current working directory.
	Root string
	// ExtraRoots are additional trusted directories a change may target even
	// though they lie outside Root (the skills directory, so the model can
	// author skills it advertises).
	ExtraRoots []string
	// Snap, when non-nil, records each file's prior content before it is
	// mutated so /rewind can roll the change back: every path a patch touches
	// is snapshotted, creates and deletes included.
	Snap *FileSnapshotRecorder
	// BeforePersist, when set, runs after ALL changes are computed and before
	// the first write. An isolated worker uses it to transfer the rewind
	// baseline to its parent and wait for acknowledgement: a worker that dies
	// during a write must not leave the parent without a way to rewind it.
	BeforePersist func([]patch.Change) error
	// WritableAt, when set, reports whether a path is already writable for this
	// session — the sandbox's writable-root registry, which config.toml,
	// permissions.toml and every prior write dialog feed. It is injected for the
	// same reason BashTool's sandbox is: this package cannot import that registry
	// (the cli layer wires the two), and a nil value simply means only the
	// authorization table can authorize a write. See judge.WriteAllowed, which
	// combines the two so the tool and the gate cannot disagree.
	WritableAt func(path string) bool
}

// applyPatchArgs is the decoded argument shape. The patched text is the tool
// input, exactly as in codex; it travels as one JSON string only because
// golder's tool interface is JSON-typed, which is why the model escapes
// newlines as \n.
type applyPatchArgs struct {
	Patch string `json:"patch"`
	// Input is the Codex-style spelling some callers use for the freeform
	// payload. The canonical key is patch; accepting this alias avoids losing a
	// whole call at schema validation over a key name.
	Input string `json:"input"`
}

// Name implements AgentTool.
func (t *ApplyPatchTool) Name() string { return "apply_patch" }

// Description implements AgentTool.
func (t *ApplyPatchTool) Description() string {
	return "Edit files with one patch: add, update, move, or delete any number " +
		"of files per call. The patch text uses the *** Begin Patch / *** End " +
		"Patch format; update chunks are line-oriented diffs. Before writing " +
		"an update hunk, read the exact region and copy the context lines " +
		"verbatim; never reconstruct them from memory. Use about three " +
		"unchanged lines above and below each change. If that is not unique, " +
		"add an @@ line naming the function or section (a second @@ names a " +
		"nested scope). Matching tolerates whitespace and typographic " +
		"punctuation, and a hunk whose edges do not match is retried with " +
		"reduced context only when the remainder is unique in the file. It " +
		"cannot invent a missing context line: a failed hunk writes nothing. " +
		"Context/deletion rows must contain whole source lines, never truncated " +
		"read previews or inline fragments. For long lines, read with limit=1 " +
		"and a sufficient max_line_bytes; merge edits to the same original line " +
		"into one hunk. There is no implicit substring replacement. " +
		"Do not resend the same patch; read the closest region named in the " +
		"error and rebuild only that hunk. Every hunk line starts with a space " +
		"(context), '-' (remove) or '+' (add); a line without a prefix is read " +
		"as an addition when its neighbours are additions, and refused when " +
		"the reading is ambiguous. Prefer this over shell patch utilities for " +
		"ordinary workspace edits; it does not prohibit authorized terminal-pane " +
		"file changes."
}

// Schema implements AgentTool.
func (t *ApplyPatchTool) Schema() json.RawMessage {
	return json.RawMessage(`{
  "type": "object",
  "properties": {
    "patch": {"type": "string", "description": "The complete patch text, from \"*** Begin Patch\" through \"*** End Patch\"."},
    "input": {"type": "string", "description": "Alias for patch; prefer patch."}
  },
  "additionalProperties": true
}`)
}

// ExecutionMode implements AgentTool. Patches mutate the filesystem →
// sequential so a batch cannot race concurrent writes to the same tree.
func (t *ApplyPatchTool) ExecutionMode() agentcore.ToolExecutionMode {
	return agentcore.ToolExecutionSequential
}

// resolvePath resolves p against Root (or any ExtraRoots) via the shared
// resolveWithin boundary policy — the same guard every file tool uses. It is
// the workspace half only; consent for a path outside the workspace is
// resolveWrite's business.
func (t *ApplyPatchTool) resolvePath(p string) (string, error) {
	if len(t.ExtraRoots) == 0 {
		return resolveWithin(t.Root, p)
	}
	return resolveWithinAny(append([]string{t.Root}, t.ExtraRoots...), p)
}

// resolveWrite resolves p the way the write path does: against the workspace
// boundary, and — when that refuses — against a write grant the user gave.
//
// It is the write side's twin of resolveReadable, and the symmetry is
// deliberate: the boundary gate asks the same three-answer question about a
// write as about a read ("this once", "this directory for the session",
// "remembered"), so the tool that performs the write must honour the same
// answers. Before this existed, an out-of-workspace patch was refused with no
// consent path at all — the gate never asked, because no answer could have
// changed the outcome.
//
// What is deliberately NOT symmetric is the grant it honours: a READ grant says
// nothing about writing (TestApplyPatchIgnoresReadGrants), which is why the
// table keeps the capabilities apart and this reads only the write ones.
func (t *ApplyPatchTool) resolveWrite(ctx context.Context, p string) (string, error) {
	full, err := t.resolvePath(p)
	if err == nil || ProjectOnly(ctx) {
		return full, err
	}
	// Outside the workspace: the same question the gate put, answered either by
	// a one-call grant on this call's context or by a standing grant.
	target, terr := permissions.AbsAgainst(t.Root, p)
	if terr != nil {
		return "", err
	}
	// Live secret material is refused in BOTH spellings, for the reason the read
	// side documents: the literal one carries the home-relative form secretPath
	// matches on, and the resolved one catches a link that lands there.
	resolved := permissions.Canonical(target)
	for _, spelling := range []string{target, resolved} {
		if reason, bad := judge.SecretPathReason(spelling); bad {
			return "", fmt.Errorf("%s is not writable here", reason)
		}
	}
	target = resolved
	if g := strings.TrimSpace(agentcore.WriteGrantFromContext(ctx)); g != "" && permissions.InsideResolved(g, target) {
		return target, nil
	}
	if judge.WriteAllowed(target, t.WritableAt) {
		return target, nil
	}
	return "", err
}

// Execute implements AgentTool. Every failure — malformed patch, path escape,
// missing file, stale context — is decided before the first byte is written,
// so a rejected patch leaves the tree untouched. The returned Go error is
// reserved for nothing here; failures are error results.
func (t *ApplyPatchTool) Execute(ctx context.Context, id string, args json.RawMessage, onUpdate agentcore.ToolUpdateFunc) (agentcore.AgentToolResult, error) {
	a, bad := decodeArgs[applyPatchArgs](args, "apply_patch")
	if bad != nil {
		return *bad, nil
	}
	patchText := a.Patch
	if strings.TrimSpace(patchText) == "" {
		patchText = a.Input
	}
	if strings.TrimSpace(patchText) == "" {
		return errorResult("apply_patch: patch is required (use patch; input is accepted as an alias)"), nil
	}
	if len(patchText) > applyPatchMaxInputBytes {
		return errorResult(fmt.Sprintf(
			"apply_patch: patch text is %d bytes, over the %d-byte input limit; nothing was written. Split it into smaller apply_patch calls",
			len(patchText), applyPatchMaxInputBytes)), nil
	}
	if err := acquireApplyPatch(ctx); err != nil {
		return errorResult("apply_patch: cancelled while waiting for another patch to finish: " + err.Error()), nil
	}
	defer releaseApplyPatch()
	ops, err := patch.Parse(patchText)
	if err != nil {
		return errorResult("apply_patch: " + err.Error()), nil
	}
	// Unknown argument keys are ignored rather than refused: a stale field from
	// another tool costs a whole round trip otherwise, and it cannot change what
	// this call does. The result says what was ignored.
	var rawArgs map[string]json.RawMessage
	_ = json.Unmarshal(args, &rawArgs)
	var extra []string
	for k := range rawArgs {
		if k != "patch" && k != "input" {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	remaining := int64(applyPatchMaxWorkingBytes) - int64(len(patchText))
	changes, err := patch.ComputeLimited(ops, func(p string) (string, error) {
		return t.resolveWrite(ctx, p)
	}, remaining)
	if err != nil {
		return errorResult("apply_patch: " + err.Error()), nil
	}
	if len(changes) == 0 {
		// Every hunk matched, and every one of them was context-only. Saying
		// "Applied 0 change(s)" invites the reader to wonder what went wrong;
		// naming the actual shape — the lines matched, nothing was added or
		// removed — says the patch did not describe an edit.
		return agentcore.AgentToolResult{
			Content: agentcore.ContentList{agentcore.NewTextContent(
				"apply_patch: no changes — every hunk matched the file but none added or removed a line " +
					"(a patch of context lines only). Nothing was written; send a patch with +/- lines.")},
			Details: map[string]any{"changes": 0, "files": []string{}, "diff": ""},
		}, nil
	}
	if len(changes) > applyPatchMaxFiles {
		return errorResult(fmt.Sprintf(
			"apply_patch: this patch touches %d files, over the %d-file limit; nothing was written. Split it into smaller apply_patch calls",
			len(changes), applyPatchMaxFiles)), nil
	}
	budget := estimatePatchBudget(patchText, changes)
	if budget.total > applyPatchMaxWorkingBytes {
		return errorResult(patchBudgetError(budget)), nil
	}
	if t.Snap != nil && !t.Snap.CanRecord(budget.snapshot) {
		return errorResult(fmt.Sprintf(
			"apply_patch: this patch's %d-byte rewind snapshot would exceed the %d-byte turn budget (%d already retained); nothing was written. Split it into smaller apply_patch calls or start a new turn",
			budget.snapshot, snapshotTurnMaxBytes, t.Snap.PendingBytes())), nil
	}
	if t.BeforePersist != nil {
		if err := t.BeforePersist(changes); err != nil {
			return errorResult("apply_patch: cannot journal before writing: " + err.Error()), nil
		}
	}

	var summaries []string
	var diffs strings.Builder
	touched := make([]string, 0, len(changes))
	for _, ch := range changes {
		label := t.displayPath(ch.Path)
		if err := t.persist(ch); err != nil {
			return errorResult(fmt.Sprintf("apply_patch: %v", err)), nil
		}
		touched = append(touched, label)
		if ch.Kind == patch.ChangeMove {
			summaries = append(summaries, summarizeChange(ch, t.displayPath(ch.OldPath)+" \u2192 "+label))
		} else {
			summaries = append(summaries, summarizeChange(ch, label))
		}
		remainingDiff := applyPatchMaxDiffBytes - diffs.Len()
		if remainingDiff > 0 {
			if diff := unifiedDiffLimited(label, ch.OldContent, ch.NewContent, remainingDiff); diff != "" {
				diffs.WriteString(diff)
			}
		}
	}

	msg := fmt.Sprintf("Applied %d change(s):\n%s", len(changes), strings.Join(summaries, "\n"))
	for _, op := range ops {
		for _, n := range op.Notes {
			msg += "\n  note: " + n
		}
	}
	for _, ch := range changes {
		if ch.Note != "" {
			msg += "\n  note: " + ch.Note
		}
	}
	if len(extra) > 0 {
		msg += "\n  note: ignored unknown argument(s): " + strings.Join(extra, ", ")
	}
	if diff := diffs.String(); diff != "" {
		msg += "\n" + diff
	}
	return agentcore.AgentToolResult{
		Content: agentcore.ContentList{agentcore.NewTextContent(msg)},
		Details: map[string]any{"changes": len(changes), "files": touched, "diff": diffs.String()},
	}, nil
}

// persist writes one computed change, snapshotting each affected path first so
// /rewind can restore the turn.
func (t *ApplyPatchTool) persist(ch patch.Change) error {
	switch ch.Kind {
	case patch.ChangeAdd, patch.ChangeUpdate, patch.ChangeMove:
		if ch.Kind == patch.ChangeMove {
			t.Snap.Record(ch.OldPath)
		}
		t.Snap.Record(ch.Path)
		if dir := filepath.Dir(ch.Path); dir != "" {
			if err := os.MkdirAll(dir, dirPerm); err != nil {
				return fmt.Errorf("cannot create parent directories for %s: %v", ch.Path, err)
			}
		}
		if err := os.WriteFile(ch.Path, []byte(ch.NewContent), filePerm); err != nil {
			return fmt.Errorf("cannot write %s: %v", ch.Path, err)
		}
		if ch.Kind == patch.ChangeMove {
			if err := os.Remove(ch.OldPath); err != nil {
				return fmt.Errorf("moved to %s but cannot remove %s: %v", ch.Path, ch.OldPath, err)
			}
		}
	case patch.ChangeDelete:
		t.Snap.Record(ch.Path)
		if err := os.Remove(ch.Path); err != nil {
			return fmt.Errorf("cannot delete %s: %v", ch.Path, err)
		}
	default:
		return fmt.Errorf("unknown change kind %d", ch.Kind)
	}
	return nil
}

// displayPath renders one path for the summary and diff labels,
// relative to Root when possible so the model sees workspace-relative names.
func (t *ApplyPatchTool) displayPath(path string) string {
	base := t.Root
	if base == "" {
		base, _ = os.Getwd()
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return path
	}
	return filepath.ToSlash(rel)
}

// summarizeChange renders one result line: a one-letter verb plus the path,
// with a move showing both ends.
func summarizeChange(ch patch.Change, label string) string {
	switch ch.Kind {
	case patch.ChangeAdd:
		return "  A " + label
	case patch.ChangeUpdate:
		return "  U " + label
	case patch.ChangeDelete:
		return "  D " + label
	case patch.ChangeMove:
		return "  M " + label
	default:
		return "  ? " + label
	}
}
