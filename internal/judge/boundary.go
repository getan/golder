package judge

// The boundary question: reading or writing outside the workspace can require
// a scoped capability. The workspace is the directory the user opened.
//
// The consent gate (consent.go) collects those capabilities and applies the
// active mode: read-only restricts access, ask obtains a person's answer,
// auto lets the reviewer decide, and full-access skips review while applying
// applicable path grants. Outside paths do not always cause a human prompt.
// A previously refused path is blocked on the ordinary non-full-access gate
// before a new approval decision is made.
//
// What lives here is the shared test that decides whether a path is a question
// at all (boundaryQuestion), the action it maps to, and the two helpers —
// WriteAllowed, which keeps the asker and the writer from disagreeing, and
// blockRefused, which refuses a path the user already said no about — the
// consent gate drives.
//
// Credential material is not on the table at all: a path the static floor
// refuses is passed through untouched, so the floor denies it and no dialog
// invites the user to hand over ~/.ssh or ~/.zshrc by pressing a key.

import (
	"fmt"
	"strings"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/permissions"
)

// insideSystemRoots reports whether p lives in the always-readable system
// whitelist. Asking about /usr/bin in every command that runs a program would
// train people to approve without reading, and the sandbox admits these paths
// anyway, so a path there is not a boundary question.
func insideSystemRoots(p string) bool {
	// The comparison lives in permissions so this gate and the sandbox cannot
	// disagree about "always readable": it checks both the literal spelling
	// (what the sandbox's own rules use) and the symlink-resolved one (where
	// "/tmp/x" and "/private/tmp/x" are one place).
	return permissions.InsideSystemReadRoots(p)
}

// boundaryQuestion reports whether one path needs a capability decision, given
// the path as written and as resolved. The consent gate applies the active mode
// to that need; a human prompt is not implied. Two callers share this test:
//
//   - the consent gate, which collects the capability need;
//   - the reviewer's state (AuthFacts), which distinguishes an outstanding need
//     from one already granted.
//
// Each clause is a reason the question is not worth asking:
//
//   - inside the workspace, or inside a root the session treats as its own (the
//     skills directory golder advertises itself);
//   - credential material, which is the static floor's to refuse: passing it
//     through untouched means the floor denies the call and no dialog offers to
//     grant what the user should never hand over by pressing a key;
//   - already granted, through either reader — the legacy registry (the
//     read-root list for a read, the sandbox's writable roots for a write) or
//     the authorization table;
//   - the system whitelist, which the sandbox admits anyway. It applies to
//     READS only: those paths are read-only by design, so a write there may
//     still require a capability decision.
//
// The two sides do not share their silencers, and the asymmetry is the point:
// a read at /etc/hosts needs no decision, while a write can require one; a
// directory granted for reading says nothing about writing it,
// and a sandbox writable root (which implies reading) says nothing about
// whether a read has been approved.
//
// A recorded REFUSAL outranks the ordinary grant and whitelist checks. It
// blocks without asking again, so the result is three-valued rather than bool.
func boundaryQuestion(raw, resolved, absRoot string, extraRoots []string, op grants.Capability, writableAt func(string) bool) boundaryAction {
	if permissions.Inside(absRoot, resolved) || insideAnyRoot(extraRoots, resolved) {
		return boundarySilent
	}
	if op.Has(grants.Write) {
		// Writing into live secret material is the static floor's to refuse, so
		// the path passes through untouched and no dialog offers it a key.
		if _, bad := secretPath(raw); bad {
			return boundarySilent
		}
		if grants.Check(resolved, grants.Write).Decision == grants.Denied {
			return boundaryRefused
		}
		if WriteAllowed(resolved, writableAt) {
			return boundarySilent
		}
		if permissions.InsideSystemWriteRoots(resolved) {
			return boundarySilent
		}
		return boundaryAsk
	}
	if _, bad := credentialPathRead(raw); bad {
		return boundarySilent
	}
	if grants.Check(resolved, grants.Read).Decision == grants.Denied {
		return boundaryRefused
	}
	if grants.Allows(resolved, grants.Read) {
		return boundarySilent
	}
	if insideSystemRoots(resolved) {
		return boundarySilent
	}
	return boundaryAsk
}

// boundaryAction is what the gate owes one path.
type boundaryAction uint8

const (
	// boundarySilent: nothing at all. The path is inside the boundary, already
	// granted, credential material the static floor owns, or on the system
	// whitelist the sandbox admits anyway.
	boundarySilent boundaryAction = iota
	// boundaryAsk: collect a capability need for the active mode to settle.
	boundaryAsk
	// boundaryRefused: this path has a recorded refusal; block without re-asking.
	boundaryRefused
)

// WriteAllowed reports whether a write to path is already authorized for this
// session: the session's writable registry covers it, or the authorization
// table carries a write grant for it.
//
// It is shared, deliberately, by the two callers that must not disagree — the
// gate, which decides whether a capability is needed, and the write tool, which
// decides whether to WRITE. Both sources matter: the registry includes config
// and sandbox roots, while the authorization table also includes exact-path
// one-call grants. A mismatch could refuse an already authorized write.
//
// writableAt may be nil for a caller that has no registry to consult; the table
// alone then decides, which is the stricter reading.
func WriteAllowed(path string, writableAt func(string) bool) bool {
	if writableAt != nil && writableAt(path) {
		return true
	}
	return grants.Allows(path, grants.Write)
}

// insideAnyRoot reports whether target is inside one of the extra trusted roots.
func insideAnyRoot(roots []string, target string) bool {
	for _, root := range roots {
		if strings.TrimSpace(root) == "" {
			continue
		}
		if permissions.InsideResolved(root, target) {
			return true
		}
	}
	return false
}

// blockRefused refuses a path with a recorded denial, without asking again.
// The message says so plainly and names how to change the answer:
// a refusal that reads like a fresh denial would leave the model (and the
// person) thinking the question had just been put, and a block nobody can lift
// is a trap rather than a decision.
func blockRefused(call agentcore.AgentToolCall, target string, writing bool) *agentcore.BeforeToolCallDecision {
	verb, cmd := "read", "/boundary readable add"
	if writing {
		verb, cmd = "write", "/boundary writable add"
	}
	msg := fmt.Sprintf("tool %q blocked: the %s of %s was refused earlier in this session, so it is not asked again", call.Name, verb, target)
	msg += fmt.Sprintf("; to change that, run %s %s, or start a new session", cmd, target)
	return &agentcore.BeforeToolCallDecision{
		Block:   true,
		Content: &agentcore.ContentList{agentcore.NewTextContent(msg)},
	}
}
