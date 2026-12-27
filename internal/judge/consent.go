package judge

// Consent is the one authorization seam: every capability a call needs is
// collected first, the active permission mode decides who answers, and the
// person (if anyone) sees one request for the whole call. Risk review is an
// input to that decision, not a second permission system.
//
// The old gates asked boundary, network and sandbox questions independently.
// That made a single shell command capable of producing three dialogs, each
// with its own lifetime and wording. Here the call is reduced to a set of
// Needs; the mode policy settles them, and the driver only carries one request.

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/controlcap"
	"github.com/getan/golder/internal/grants"
	"github.com/getan/golder/internal/permissions"
	"github.com/getan/golder/internal/toolchain"
)

// Capability is one thing a call may need beyond the default sandbox policy.
type Capability uint8

const (
	CapReadOutside Capability = 1 << iota
	CapWriteOutside
	CapNetwork
	CapUnconfined
	CapHostControl
	CapBrowserRuntime
	CapToolchain
)

// Need is one capability request with the exact scope it would cover.
type Need struct {
	Cap Capability
	// Path is the resolved target for an outside-workspace need.
	Path string
	// Dir is the narrowest directory a session grant would cover.
	Dir string
	// Key names a network host/command.
	Key string
	// Profile is locally resolved capability evidence, never tool input.
	Profile *toolchain.Plan
}

// Scope is the lifetime of an answered need.
type Scope uint8

const (
	ScopeOnce Scope = iota
	ScopeSession
	ScopeRemembered
)

// ExecMode is the execution envelope an answer chooses.
type ExecMode uint8

const (
	ExecSandboxed ExecMode = iota
	ExecUnconfined
)

// ConsentRequest is the complete question for one call. Needs is the exact set
// the call cannot run without; an Allow answer grants all of them.
type ConsentRequest struct {
	Tool          string
	Summary       string
	Justification string
	// Source names the layer that reached the verdict (jev/local/llm/static).
	// The driver prints it in the decision line.
	Source        string
	Needs         []Need
	Mode          string
	Level         Level
	Risk          string
	Authorization string
	Rationale     string
	Origin        string
	CanContain    bool
	RequestedExec ExecMode
}

// ConsentAnswer is one answer to a ConsentRequest. The driver never sets
// individual grant booleans: Needs and Scope are the decision.
type ConsentAnswer struct {
	Allow    bool
	Answered bool
	Scope    Scope
	Needs    []Need
	Exec     ExecMode
	// Reason is the reviewer's one-line explanation, when it gave one. The
	// dialog uses it for the note; a programmatic recovery uses it in the
	// transcript so a refusal is not silent.
	Reason string
}

// ConsentConfirm is the driver's one-question channel.
type ConsentConfirm func(ctx context.Context, req ConsentRequest) ConsentAnswer

// ConsentOpts configures the unified gate.
type ConsentOpts struct {
	Mode           *permissions.State
	Classifier     Classifier
	Escalation     *EscalationMemo
	Cwd            string
	ExtraRoots     []string
	Sandboxed      func(tool string) bool
	RequireSandbox bool
	Enforce        bool
	// BrowserRuntimeOutside is host policy for macOS Chromium, whose child
	// sandbox cannot initialize beneath an inherited Seatbelt profile.
	BrowserRuntimeOutside bool
	Notify                func(Note)
	Confirm               ConsentConfirm
	In                    *bufio.Reader
	Out                   io.Writer
	Mu                    *sync.Mutex
	OnPrompt              func(question string) func()
	WritableAt            func(path string) bool
	GrantWritable         func(root string, persist bool) (bool, string)
	PersistReadRoot       func(dir string) (bool, string)
	ResolveToolchain      func(context.Context, string, string) (toolchain.Plan, error)
}

// ConsentGate builds the single gate production drivers install after trust.
// It replaces the separate boundary and permission gates.
func ConsentGate(opts ConsentOpts) agentcore.BeforeToolCallFunc {
	return func(ctx context.Context, call agentcore.AgentToolCall) (dec *agentcore.BeforeToolCallDecision) {
		mode := permissions.FullAccess
		if opts.Mode != nil {
			mode = opts.Mode.Mode()
		}
		ctx = withEscalationMemo(ctx, opts.Escalation)
		lang := ConversationLanguage(agentcore.MessageSnapshotFromContext(ctx))
		var last Note
		var grade Verdict
		var profile *toolchain.Plan
		defer func() {
			if profile != nil && (dec == nil || !dec.Block) {
				if dec == nil {
					dec = &agentcore.BeforeToolCallDecision{}
				}
				if dec.Toolchain == nil && (mode == permissions.FullAccess || profileCovered(profile, opts.Cwd)) {
					dec.Toolchain = profileGrant(profile)
				}
				if dec.Toolchain == nil {
					dec = profileBlocked(call, mode, "profile_not_authorized", "toolchain profile capabilities were not authorized; command not run")
				}
				if !dec.Block && mode != permissions.FullAccess {
					dec.Sandbox, dec.Direct, dec.Bare = true, false, false
				}
			}
			if dec != nil && dec.Authorization == nil {
				reason := last.DecisionCode
				if reason == "" {
					reason = decisionCode(mode, opts.Enforce, call, grade, dec.Block)
				}
				if last.Source == "" {
					last.Source = grade.Source
				}
				if last.Rationale == "" {
					last.Rationale = firstReason(grade)
				}
				dec.Authorization = &agentcore.AuthorizationDecision{Mode: mode.String(), Source: last.Source, Reason: reason, Rationale: last.Rationale, EscapeRequested: askedToEscape(call), EscapeGranted: dec.Direct || mode == permissions.FullAccess}
			}
			if dec != nil && dec.Authorization != nil {
				dec.Authorization.Mode = mode.String()
				if dec.Block {
					dec.Authorization.EscapeGranted = false
				}
			}
		}()
		notify := func(n Note) {
			if n.Origin == "" {
				n.Origin = agentcore.OriginFromContext(ctx)
			}
			if n.Mode == "" {
				n.Mode = mode.String()
			}
			if strings.EqualFold(call.Name, "browser") {
				n.BrowserAudit = browserReviewAudit(ctx, call, n)
				if n.BrowserAudit != nil && n.BrowserAudit.Action != "" {
					n.Summary = "browser " + n.BrowserAudit.Action
				} else {
					n.Summary = "browser action"
				}
				n.Rationale = browserAuditRationale(n.Rationale)
			}
			n.Rationale = withHTTPWarning(ctx, lang, n.Rationale)
			if n.DecisionCode == "" {
				n.DecisionCode = decisionCode(mode, opts.Enforce, call, Verdict{Level: n.Level, Failed: n.Kind == NoteUnavailable}, n.Kind == NoteDenied || n.Kind == NoteReadOnly)
			}
			last = n
			if opts.Notify != nil {
				opts.Notify(n)
			}
		}

		if v, bad := staticDeny(call.Name, call.Arguments); bad {
			notify(noteFor(call, v, NoteDenied, lang))
			return blockCall(call, v, DenyGuidance)
		}
		if priorBrowserUnknown(call, agentcore.MessageSnapshotFromContext(ctx)) {
			v := Verdict{Level: Contain, Source: "browser-outcome", Reasons: []string{"the prior matching browser action may already have been dispatched"}}
			notify(noteFor(call, v, NoteDenied, lang))
			dec := blockCall(call, v, "browser_prior_outcome_unknown: no input was sent; inspect the actual business result before deciding on any new action")
			details := any(map[string]any{"execution_state": "not_dispatched", "reason": "browser_prior_outcome_unknown", "recovery": "inspect_business_result"})
			dec.Details = &details
			return dec
		}
		if call.RequireOperatorConfirmation && mode != permissions.Ask {
			return blockCall(call, Verdict{Level: Deny, Source: "operator-policy"}, "this operation requires a person's exact-call confirmation; switch /permissions to ask")
		}
		if name := requestedProfile(call); name != "" {
			if mode == permissions.ReadOnly {
				return profileBlocked(call, mode, "read_only", "read-only mode cannot write toolchain caches")
			}
			if askedToEscape(call) {
				return profileBlocked(call, mode, "profile_unavailable", "profile requests scoped sandbox capabilities; do not combine it with require_escalated")
			}
			resolve := opts.ResolveToolchain
			if resolve == nil {
				resolve = toolchain.Resolve
			}
			p, err := resolve(ctx, opts.Cwd, name)
			if err != nil {
				return profileBlocked(call, mode, "profile_unavailable", err.Error())
			}
			profile = &p
			if profileRefused(profile) {
				return profileBlocked(call, mode, "profile_refused", "a toolchain path has an explicit refusal")
			}
			ctx = context.WithValue(ctx, toolchainPlanKey{}, profile)
		}
		if mode == permissions.FullAccess {
			// Full access is a real mode: no review, no consent, no sandbox.
			// Only the static floor above survives.
			needs := collectNeeds(ctx, opts, call, Verdict{}, mode, lang)
			if !hasPathNeed(needs) && !call.RequirePolicyApproval {
				// No path grant is needed: the tool's own full-access branch
				// already runs it bare and its network branch already admits
				// egress. Returning an empty decision would only add noise to
				// callers that treat nil as "nothing to say".
				return nil
			}
			dec := applyNeeds(call, opts, needs, ScopeOnce, lang)
			if dec == nil {
				return nil
			}
			if dec.Block {
				return dec
			}
			dec.PolicyApproved = call.RequirePolicyApproval
			return dec
		}
		if dec := boundaryBlocked(call, opts); dec != nil {
			return dec
		}

		if mode == permissions.ReadOnly && (call.RequirePolicyApproval || !readOnlyAllowedCall(call.Name, call.Arguments)) {
			notify(Note{
				Tool: call.Name, ToolCallID: call.ID, Kind: NoteReadOnly, Level: Deny, Lang: lang,
				Summary:   riskSummary(call),
				Rationale: localized(lang, "只读档位只允许工作区内读取", "read-only permits in-workspace reads only"),
			})
			return blockCall(call, Verdict{Level: Deny, Source: "static", Reasons: []string{"read-only permissions mode"}},
				"switch with /permissions ask|auto|full-access to allow mutating tools")
		}
		// Resolve hidden execution dependencies once and give that exact snapshot
		// to every grader and capability collector. This is local config reading,
		// never a network operation; opaque/failed resolution remains contained.
		ctx = withExecutionFacts(ctx, resolveExecutionFacts(ctx, call, opts.Cwd))
		escalationRequest := mode == permissions.Auto &&
			strings.EqualFold(call.Name, "bash") && escalationRequested(call.Arguments)
		escalationRetry := escalationRequest && !opts.Enforce && opts.Escalation != nil
		var escalationFingerprintValue, escalationEvidence, escalationUser string
		var escalationAttempt priorBashAttempt
		if escalationRequest {
			escalationAttempt = latestPriorBashAttempt(call.Name, call.Arguments, opts.Cwd, agentcore.MessageSnapshotFromContext(ctx))
			if escalationAttempt.Unknown {
				v := Verdict{Level: Deny, Source: "execution-history", Reasons: []string{"a matching prior command is still running or its outcome is unknown"}}
				notify(noteFor(call, v, NoteDenied, lang))
				return blockCall(call, v, "the prior matching command has no known completed outcome; inspect its session and effects before requesting another execution")
			}
			if escalationAttempt.OutsideFailed {
				v := Verdict{Level: Deny, Source: "execution-history", Reasons: []string{"the prior matching outside-sandbox command already failed"}}
				notify(noteFor(call, v, NoteDenied, lang))
				return blockCall(call, v, "the matching command already failed outside the sandbox in this turn; stop and report the result rather than replay it")
			}
			if escalationAttempt.Found && duplicateEscalationInBatch(call, opts.Cwd, agentcore.MessageSnapshotFromContext(ctx)) {
				v := Verdict{Level: Deny, Source: "execution-history", Reasons: []string{"the same sandbox retry is already present in this tool batch"}}
				notify(noteFor(call, v, NoteDenied, lang))
				return blockCall(call, v, "duplicate sandbox retry in the same tool batch; this copy was not run")
			}
		}
		if escalationRetry {
			msgs := agentcore.MessageSnapshotFromContext(ctx)
			escalationFingerprintValue = escalationFingerprint(call.Name, call.Arguments, opts.Cwd)
			escalationEvidence = escalationEvidenceKey(call.Name, call.Arguments, opts.Cwd, msgs)
			escalationUser = escalationUserKey(msgs)
			if state, seen := opts.Escalation.Check(escalationFingerprintValue, escalationEvidence, escalationUser); seen {
				switch {
				case state.UserDeclined, state.SecurityConcern:
					if dec := repeatedEscalationDecision(ctx, opts, call, state, lang, notify); dec != nil {
						return dec
					}
				case state.PostState == "pending" && !isPostReview(ctx):
					return blockCall(call, Verdict{Level: Deny, Source: "execution-history"}, "the bounded post-failure review is still in progress; this call was not run")
				case state.PostState == "inspect_effects":
					return blockCall(call, Verdict{Level: Deny, Source: "execution-history"}, "the automatic review did not execute or authorize a replay; inspect the prior command's effects and obtain an explicit new decision before repeating it")
				case state.PostState == "unavailable":
					return blockCall(call, Verdict{Level: Deny, Source: "execution-history"}, "the bounded post-failure review was unavailable; no retry was authorized or run")
				case state.Denials >= escalationDenyLimit:
					return blockedRepeatedEscalation(ctx, opts, call, state, lang, notify)
				}
				if state.Denials > 0 && observedEscalationFailure(escalationAttempt) {
					ctx = withEscalationReReview(ctx)
				}
			}
		}
		if mode == permissions.Auto && !call.RequireOperatorConfirmation && !call.RequirePolicyApproval &&
			canContainCall(ctx, opts, call) && !executionRequiresUnconfined(ctx) && !priorSandboxFailure(ctx) && !escalationAttempt.Found &&
			containedProjectSearch(call, opts.Cwd) && len(boundaryNeeds(call, opts, mode, lang)) == 0 {
			v := Verdict{Level: Contain, Source: LocalSource, Risk: "low", Lang: lang,
				Reasons: []string{localized(lang, "项目内只读搜索无需沙箱豁免；本次仍在沙箱内运行", "project-local read-only search does not need an escape; running in the sandbox")}}
			grade = v
			n := noteFor(call, v, NoteSandboxed, lang)
			n.Escalation = true
			notify(n)
			return &agentcore.BeforeToolCallDecision{Sandbox: true}
		}
		if opts.Enforce && strings.EqualFold(call.Name, "browser") && !canContainCall(ctx, opts, call) {
			notify(noteFor(call, Verdict{Level: Deny, Source: "browser-runtime"}, NoteDenied, lang))
			return blockCall(call, Verdict{Level: Deny, Source: "browser-runtime"}, "browser_outer_sandbox_unavailable: this browser target cannot satisfy required outer OS containment; host_control is not a remedy")
		}
		v, fast := autoInteractiveVerdict(ctx, opts, mode, call)
		if !fast {
			v = classifyForGate(ctx, opts.Classifier, call)
		}
		grade = v
		if escalationRetry && !v.Failed {
			switch v.Level {
			case Contain, Deny:
				security := securityEscalation(v)
				state := opts.Escalation.RecordDenial(escalationFingerprintValue, escalationEvidence, escalationUser, v.Level, v.Source, firstReason(v), escalationAttempt.Output, security)
				if security {
					if dec := repeatedEscalationDecision(ctx, opts, call, state, lang, notify); dec != nil {
						return dec
					}
				} else if state.Denials >= escalationDenyLimit {
					return blockedRepeatedEscalation(ctx, opts, call, state, lang, notify)
				} else if v.Level == Contain && state.Denials == 1 && canReReviewEscalation(escalationAttempt) {
					// Review the same bounded request once more before execution. The
					// memo makes the first decision and the observed failure available
					// to the reviewer; it never grants the escape itself.
					v = classifyForGate(withEscalationReReview(ctx), opts.Classifier, call)
					grade = v
					if !v.Failed {
						switch v.Level {
						case Allow, Confirm:
							opts.Escalation.RecordApproval(escalationFingerprintValue)
						case Contain, Deny:
							security = securityEscalation(v)
							state = opts.Escalation.RecordDenial(escalationFingerprintValue, escalationEvidence, escalationUser, v.Level, v.Source, firstReason(v), escalationAttempt.Output, security)
							if security {
								if dec := repeatedEscalationDecision(ctx, opts, call, state, lang, notify); dec != nil {
									return dec
								}
							} else {
								return blockedRepeatedEscalation(ctx, opts, call, state, lang, notify)
							}
						}
					}
				}
			case Allow, Confirm:
				opts.Escalation.RecordApproval(escalationFingerprintValue)
			}
		}
		// A structured requirement for outer containment cannot be weakened by
		// a contradictory allow/confirm level in the same reviewer response.
		if strings.EqualFold(call.Name, "browser") && v.BrowserContainment == "outer_required" && v.Level != Deny {
			v.Level = Contain
		}
		if mode == permissions.ReadOnly {
			needs := collectNeeds(ctx, opts, call, v, mode, lang)
			if len(needs) > 0 {
				notify(Note{
					Tool: call.Name, ToolCallID: call.ID, Kind: NoteReadOnly, Level: Deny, Lang: lang,
					Summary:   riskSummary(call),
					Rationale: localized(lang, "只读档位只允许工作区内读取", "read-only permits in-workspace reads only"),
				})
				return blockCall(call, Verdict{Level: Deny, Source: "static", Reasons: []string{"read-only permissions mode"}},
					"switch with /permissions ask|auto|full-access to allow mutating tools")
			}
			return nil
		}

		needs := collectNeeds(ctx, opts, call, v, mode, lang)
		if opts.Enforce && hasNeed(needs, CapBrowserRuntime) {
			return blockCall(call, v, "sandbox enforce cannot grant the macOS browser runtime exception; Chromium's own sandbox cannot initialize inside Seatbelt")
		}
		if opts.Enforce && hasNeed(needs, CapUnconfined) && executionRequiresUnconfined(ctx) {
			return blockCall(call, v, "sandbox enforce cannot satisfy this call's required outside-sandbox execution facts")
		}
		if v.Level == Deny {
			n := noteFor(call, v, NoteDenied, lang)
			n.Needs = needs
			notify(n)
			return blockCall(call, v, DenyGuidance)
		}
		if mode == permissions.Auto && strings.EqualFold(call.Name, "browser") && !v.Failed && strings.EqualFold(v.Risk, "critical") {
			n := noteFor(call, v, NoteDenied, lang)
			n.Needs = needs
			notify(n)
			return blockCall(call, v, "critical browser risk is not automatically authorized; no input was sent")
		}
		if mode == permissions.Auto {
			return autoDecision(ctx, opts, call, v, needs, lang, notify)
		}
		return askDecision(ctx, opts, call, v, needs, mode, lang, notify)
	}
}

// ReviewRecovery settles a post-execution capability request with the SAME
// mode policy as ConsentGate. It exists because a sandbox denial is discovered
// after the call already ran: there is no tool call left to gate, only one
// concrete Need ("this path"), and asking the original question again would be
// both late and confusing.
//
// The distinction that keeps this honest:
//
//   - auto: the reviewer decides alone. An allow grants the Need for this retry;
//     a deny/contain/failure refuses it. Confirm and the stdin dialog are never
//     consulted, so auto remains fully automatic.
//   - ask: the reviewer filters an outright denial; otherwise this is the one
//     human dialog, carrying the same Need list the gate would have shown.
//   - read-only: refuse.
//   - full-access: allow; there is no sandbox to recover from.
//
// The caller applies the answer (path registration, retry). Policy lives here
// so the after-the-fact path cannot drift from the before-the-call one.
func ReviewRecovery(ctx context.Context, opts ConsentOpts, req ConsentRequest) ConsentAnswer {
	if len(req.Needs) == 0 {
		return ConsentAnswer{Answered: true}
	}
	ctx = withEscalationMemo(ctx, opts.Escalation)
	mode := permissions.FullAccess
	if opts.Mode != nil {
		mode = opts.Mode.Mode()
	}
	lang := ConversationLanguage(agentcore.MessageSnapshotFromContext(ctx))
	switch mode {
	case permissions.ReadOnly:
		return ConsentAnswer{Answered: true, Reason: localized(lang, "只读档位不授予额外能力", "read-only does not grant extra capabilities")}
	case permissions.FullAccess:
		return ConsentAnswer{Answered: true, Allow: true, Scope: ScopeOnce, Needs: req.Needs}
	}

	// The reviewer sees the command that was denied and the path the denial
	// named. It returns one verdict; the mode decides what that verdict means.
	payload := map[string]string{"command": req.Summary}
	if req.Justification != "" {
		payload["justification"] = req.Justification
	}
	if req.Rationale != "" {
		payload["justification"] = req.Rationale
	}
	args, _ := json.Marshal(payload)
	call := agentcore.AgentToolCall{ID: "sandbox-denial-recovery", Name: "bash", Arguments: args}
	v := classifyForGate(ctx, opts.Classifier, call)

	req.Mode = mode.String()
	req.Source = v.Source
	req.Level = v.Level
	req.Risk = riskWord(v.Risk, lang)
	req.Authorization = authWord(v.Authorization, lang)
	if req.Rationale == "" {
		req.Rationale = firstReason(v)
	}
	if mode == permissions.Auto {
		if v.Failed || v.Level == Deny || v.Level == Contain {
			return ConsentAnswer{Answered: true, Reason: firstReason(v)}
		}
		return ConsentAnswer{Answered: true, Allow: true, Scope: ScopeOnce, Needs: req.Needs, Reason: firstReason(v)}
	}

	// Ask. A reviewer denial is final without a dialog; a review failure is not:
	// the person can still make the capability decision the reviewer could not.
	if !v.Failed && v.Level == Deny {
		return ConsentAnswer{Answered: true, Reason: firstReason(v)}
	}
	if opts.Confirm != nil {
		return opts.Confirm(ctx, req)
	}
	return promptConsent(ctx, opts.In, opts.Out, opts.Mu, req, lang)
}

// collectNeeds asks each subsystem only what it would require, never whether
// the person agrees. Boundary, network and sandbox are dimensions of one list.
func collectNeeds(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, v Verdict, mode permissions.Mode, lang string) []Need {
	var needs []Need
	if p := planFromContext(ctx); p != nil && !profileCovered(p, opts.Cwd) {
		needs = append(needs, Need{Cap: CapToolchain, Key: p.Binding, Profile: p})
	}
	if opts.BrowserRuntimeOutside && controlcap.BrowserLaunch(call.Name, call.Arguments) {
		evidence, known := agentcore.ToolReviewEvidenceFromContext(ctx, call.Name, call.Arguments)
		if !strings.EqualFold(call.Name, "browser") || !known || !evidence.RuntimeAttested || evidence.LaunchRequired {
			needs = append(needs, Need{Cap: CapBrowserRuntime})
		}
	}
	if controlcap.Facade(call.Name) && controlcap.Parse(call.Arguments).HostControl {
		needs = append(needs, Need{Cap: CapHostControl})
	}
	needs = append(needs, boundaryNeeds(call, opts, mode, lang)...)
	if NetworkRequired(ctx, call.Name, call.Arguments) && !v.Network {
		need := Need{Cap: CapNetwork, Key: executionNetworkKey(ctx)}
		if key, ok := NetworkKey(call.Name, call.Arguments); ok {
			need.Key = key
		}
		needs = append(needs, need)
	}
	if executionRequiresUnconfined(ctx) {
		needs = append(needs, Need{Cap: CapUnconfined, Key: "git push"})
	}
	if escalationRequested(call.Arguments) && strings.EqualFold(call.Name, "bash") && !opts.Enforce {
		// In auto the level is the whole answer: allow/confirm authorize the
		// escape, contain isolates, deny blocks. A failed review has no level to
		// authorize it, so it fails closed. In ask the person decides. Enforce
		// never offers one: it contains every bash call, so a CapUnconfined need
		// would only block or ask for an impossible answer.
		if (mode == permissions.Ask || mode == permissions.Auto && v.Failed) && !hasNeed(needs, CapUnconfined) {
			needs = append(needs, Need{Cap: CapUnconfined})
		}
	}
	if strings.EqualFold(call.Name, "bash") && opts.RequireSandbox &&
		(opts.Sandboxed == nil || !opts.Sandboxed(call.Name)) {
		// RequireSandbox is a default: an allow/confirm level authorizes the
		// one-call Direct, and the tool's sandboxRoute honors it before checking
		// for a runner. Enforce and a failed review stay fail-closed; ask offers
		// the escape to the person.
		switch {
		case opts.Enforce, v.Failed, mode == permissions.Ask,
			mode == permissions.Auto && !directForLevel(v.Level):
			if !hasNeed(needs, CapUnconfined) {
				needs = append(needs, Need{Cap: CapUnconfined})
			}
		}
	}
	return dedupeNeeds(needs)
}

func dedupeNeeds(in []Need) []Need {
	seen := map[string]bool{}
	out := make([]Need, 0, len(in))
	for _, n := range in {
		key := fmt.Sprintf("%d|%s|%s|%s", n.Cap, n.Path, n.Dir, n.Key)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, n)
	}
	return out
}

// boundaryNeeds is the gate's whole boundary policy in one list. It is the
// successful, silent half of the old BoundaryGate: refused paths still block,
// but an allowed path is just a Need the mode policy settles.
func boundaryNeeds(call agentcore.AgentToolCall, opts ConsentOpts, mode permissions.Mode, lang string) []Need {
	root := strings.TrimSpace(opts.Cwd)
	if root == "" {
		return nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	absRoot = permissions.Canonical(absRoot)
	op := boundaryOp(call.Name)
	shellCmd := ""
	if shellTool(call.Name) {
		shellCmd, _ = bashCommand(call.Arguments)
	}
	if controlcap.Facade(call.Name) {
		shellCmd = strings.Join(controlcap.Commands(call.Name, call.Arguments), " ; ")
	}
	var needs []Need
	for _, raw := range boundaryPaths(call.Name, call.Arguments) {
		resolved, err := permissions.AbsAgainst(absRoot, raw)
		if err != nil {
			continue
		}
		resolved = permissions.Canonical(resolved)
		candOp := op
		writing := candOp.Has(grants.Write)
		cloneDir := false
		if !writing && shellCmd != "" {
			cloneDir = cloneCreates(shellCmd, raw)
			if cloneDir || PathWritten(resolved, shellCmd) {
				candOp |= grants.Write
				writing = true
			}
		}
		switch boundaryQuestion(raw, resolved, absRoot, opts.ExtraRoots, candOp, opts.WritableAt) {
		case boundarySilent:
			continue
		case boundaryRefused:
			return nil // the caller sees a refusal separately; see boundaryRefusal
		}
		dir := permissions.BoundaryCandidate(resolved)
		if cloneDir {
			dir = filepath.Clean(resolved)
		}
		cap := CapReadOutside
		if writing {
			cap = CapWriteOutside
		}
		needs = append(needs, Need{Cap: cap, Path: resolved, Dir: dir})
	}
	return needs
}

// boundaryBlocked reports a refusal the person already gave. It is checked in
// the same pass as the needs so a refused path never produces a dialog.
func boundaryBlocked(call agentcore.AgentToolCall, opts ConsentOpts) *agentcore.BeforeToolCallDecision {
	root := strings.TrimSpace(opts.Cwd)
	if root == "" {
		return nil
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil
	}
	absRoot = permissions.Canonical(absRoot)
	op := boundaryOp(call.Name)
	for _, raw := range boundaryPaths(call.Name, call.Arguments) {
		resolved, err := permissions.AbsAgainst(absRoot, raw)
		if err != nil {
			continue
		}
		resolved = permissions.Canonical(resolved)
		candOp := op
		if controlcap.Facade(call.Name) && PathWritten(resolved, strings.Join(controlcap.Commands(call.Name, call.Arguments), " ; ")) {
			candOp |= grants.Write
		}
		if boundaryQuestion(raw, resolved, absRoot, opts.ExtraRoots, candOp, opts.WritableAt) == boundaryRefused {
			return blockRefused(call, resolved, candOp.Has(grants.Write))
		}
	}
	return nil
}

func autoDecision(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, v Verdict, needs []Need, lang string, notify func(Note)) *agentcore.BeforeToolCallDecision {
	if call.RequirePolicyApproval && v.Failed {
		notify(noteFor(call, v, NoteUnavailable, lang))
		return blockCall(call, v, "the reviewer could not decide this exact external write; nothing was authorized")
	}
	if call.RequirePolicyApproval && !directForLevel(v.Level) {
		notify(noteFor(call, v, NoteDenied, lang))
		return blockCall(call, v, "the reviewer did not authorize this exact external write; not executed")
	}
	if v.Failed {
		if len(needs) > 0 {
			rationale := localized(lang, "评审不可用；能力扩张未获授权", "review was unavailable; capability expansion was not authorized")
			tail := "the reviewer could not decide the capability request; nothing was granted"
			if executionRequiresUnconfined(ctx) {
				// A failed review is not a policy answer. Saying so is the
				// difference between "retry" and "stop trying".
				rationale = localized(lang,
					"评审失败（超时或错误），Git push 未运行；重试即可",
					"the review failed (timeout or error), so the Git push did not run; retry the call")
				tail = "the reviewer failed rather than denied; the Git push did not run, retry it"
			}
			notify(Note{Tool: call.Name, ToolCallID: call.ID, Kind: NoteUnavailable, Level: v.Level, Lang: lang,
				Source: v.Source, Needs: needs,
				Summary: riskSummary(call), Rationale: rationale})
			return blockCall(call, v, tail)
		}
		if canContainCall(ctx, opts, call) {
			return &agentcore.BeforeToolCallDecision{Sandbox: true}
		}
		notify(Note{Tool: call.Name, ToolCallID: call.ID, Kind: NoteUnavailable, Level: v.Level, Lang: lang,
			Source:  v.Source,
			Summary: riskSummary(call), Rationale: localized(lang, "评审不可用；无可收容路径", "review unavailable; no containment path")})
		return blockCall(call, v, "the reviewer could not decide and the call cannot be contained")
	}
	if ev, allowed := browserRemoteEffectAllowed(ctx, opts, call, v, needs); allowed {
		kind := NoteApproved
		if !ev.CanSandbox {
			kind = NoteEscaped // actual browser runtime, not a bash escape
		}
		n := noteFor(call, v, kind, lang)
		n.Summary = "browser: reviewed remote action on one bound target"
		n.Rationale = firstReason(v) + " " + localized(lang,
			"评审确认仅涉及非严重远端业务影响，不要求外层隔离；此授权仅适用于本次目标。",
			"The reviewer classified this as a noncritical remote effect, not an outer-isolation requirement; this approval applies only to the bound target.")
		notify(n)
		return &agentcore.BeforeToolCallDecision{Network: v.Network && NetworkRequired(ctx, call.Name, call.Arguments)}
	}
	if v.Level == Contain {
		if strings.EqualFold(call.Name, "bash") && escalationRequested(call.Arguments) &&
			latestPriorBashAttempt(call.Name, call.Arguments, opts.Cwd, agentcore.MessageSnapshotFromContext(ctx)).Found {
			// A contained retry would repeat an already failed command without
			// granting the requested escape, regardless of the command type.
			n := noteFor(call, v, NoteDenied, lang)
			n.Needs = needs
			notify(n)
			return blockCall(call, v, "the outside-sandbox retry was not authorized; the prior command was not run again. Inspect its outcome and report the limitation")
		}
		if len(needs) > 0 {
			rationale := localized(lang, "评审要求收容，但调用需要额外能力", "review required containment, but the call needs extra capabilities")
			if executionRequiresUnconfined(ctx) {
				rationale = localized(lang,
					"评审要求收容，本次 Git push 的沙箱外执行未获授权，命令未运行",
					"the review contained this call; the outside-sandbox Git push was not authorized and did not run")
			}
			notify(Note{Tool: call.Name, ToolCallID: call.ID, Kind: NoteDenied, Level: v.Level, Lang: lang,
				Source: v.Source, Needs: needs,
				Summary: riskSummary(call), Rationale: rationale})
			if strings.EqualFold(call.Name, "browser") {
				return browserCapabilityBlocked(call, v, needs)
			}
			return blockCall(call, v, "the call needs a capability the reviewer did not grant")
		}
		if canContainCall(ctx, opts, call) {
			notify(noteFor(call, v, NoteSandboxed, lang))
			return containedDecision(ctx, call, v)
		}
		if strings.EqualFold(call.Name, "browser") {
			notify(noteFor(call, v, NoteDenied, lang))
			return browserContainmentBlocked(call, v)
		}
		return blockCall(call, v, "review required containment but no sandbox is available")
	}
	// A deterministic execution fact identifies the exact SSH/HTTPS Git push
	// and its hook. An allow/confirm grade authorizes that one bound escape to
	// access Git credentials. Other CapUnconfined needs retain the old
	// fail-closed meaning (for example no sandbox implementation is available).
	derivedUnconfined := hasNeed(needs, CapUnconfined) && executionRequiresUnconfined(ctx)
	if hasNeed(needs, CapUnconfined) && !derivedUnconfined {
		n := noteFor(call, v, NoteDenied, lang)
		n.Needs = needs
		n.Rationale = localized(lang,
			"没有可用的 OS 沙箱，命令未运行",
			"no OS sandbox runner is available; the call did not run")
		notify(n)
		return blockCall(call, v, "no OS sandbox is available and the call requires isolation; install the platform sandbox or use full-access")
	}
	// Allow and Confirm are the reviewer's authorization in auto. The model (or
	// the local/JEV layer standing in for it) has settled risk, so the call's
	// ordinary capabilities ride that one answer. This is the no-interruption
	// promise.
	dec := applyNeeds(call, opts, needs, ScopeOnce, lang)
	if dec == nil {
		dec = &agentcore.BeforeToolCallDecision{}
	}
	if dec.Block {
		return dec
	}
	dec.PolicyApproved = call.RequirePolicyApproval
	if NetworkRequired(ctx, call.Name, call.Arguments) {
		dec.Network = true
	}
	if (askedToEscape(call) || derivedUnconfined) && directForLevel(v.Level) && !v.Failed {
		// The level is the whole authorization. Only bash has an escape request;
		// a native tool carrying the argument must not inherit its bit.
		dec.Direct = true
		if derivedUnconfined {
			dec.ExecutionBinding = executionBinding(ctx)
		}
	}
	if len(needs) == 0 {
		if bare, why := envelopeFor(ctx, call, lang); bare {
			dec.Bare, dec.BareReason = true, why
		}
	}
	if opts.Enforce {
		// Enforce is the strictest setting: the tool forces every bash call into
		// the sandbox, so a Direct bit would be a promise it cannot keep. Clear
		// the envelope bits and report what will actually happen.
		dec.Direct = false
		dec.Sandbox = true
		dec.Bare, dec.BareReason = false, ""
	}
	kind := NoteApproved
	if opts.Enforce {
		kind = NoteSandboxed
	} else if dec.Direct {
		// Running outside the sandbox must never be invisible; it is the one
		// outcome a sandboxed session has to announce separately.
		kind = NoteEscaped
	}
	n := Note{Tool: call.Name, ToolCallID: call.ID, Kind: kind, Level: v.Level, Lang: lang,
		Source: v.Source, Granted: needs,
		Summary: riskSummary(call), Risk: v.Risk, Authorization: v.Authorization,
		Rationale: consentRationale(v, needs, lang), BrowserContainment: v.BrowserContainment, ReviewCoverage: v.Coverage}
	if opts.Enforce && askedToEscape(call) {
		n.Escalation = true
	}
	notify(n)
	return dec
}

func askDecision(ctx context.Context, opts ConsentOpts, call agentcore.AgentToolCall, v Verdict, needs []Need, mode permissions.Mode, lang string, notify func(Note)) *agentcore.BeforeToolCallDecision {
	if strings.EqualFold(call.Name, "browser") && v.Level == Contain && !canContainCall(ctx, opts, call) && !hasNeed(needs, CapBrowserRuntime) {
		notify(noteFor(call, v, NoteDenied, lang))
		return browserContainmentBlocked(call, v)
	}
	// A clearly safe call with no expansion is the JEV/local fast path: it never
	// reaches a person. This is what keeps `ask` usable for routine work.
	if v.Level == Allow && len(needs) == 0 && !v.Failed && !call.RequireOperatorConfirmation && !call.RequirePolicyApproval {
		dec := &agentcore.BeforeToolCallDecision{}
		if NetworkRequired(ctx, call.Name, call.Arguments) {
			dec.Network = true
		}
		if bare, why := envelopeFor(ctx, call, lang); bare {
			dec.Bare, dec.BareReason = true, why
		}
		return dec
	}
	req := ConsentRequest{
		Tool: call.Name, Summary: riskSummary(call), Justification: escalationJustification(call),
		Source: v.Source,
		Needs:  needs, Mode: mode.String(), Level: v.Level,
		Risk: riskWord(v.Risk, lang), Authorization: authWord(v.Authorization, lang),
		Rationale: firstReason(v), Origin: agentcore.OriginFromContext(ctx),
		CanContain: canContainCall(ctx, opts, call) && !hasNeed(needs, CapBrowserRuntime) && !hasNeed(needs, CapUnconfined),
	}
	if hasNeed(needs, CapUnconfined) {
		req.RequestedExec = ExecUnconfined
	}
	if req.Rationale == "" {
		req.Rationale = consentRationale(v, needs, lang)
	}
	req.Rationale = withHTTPWarning(ctx, lang, req.Rationale)
	done := func() {}
	if opts.OnPrompt != nil {
		if d := opts.OnPrompt(approvalQuestion(call.Name, req.Summary)); d != nil {
			done = d
		}
	}
	defer done()
	var ans ConsentAnswer
	if opts.Confirm != nil {
		ans = opts.Confirm(ctx, req)
	} else {
		ans = promptConsent(ctx, opts.In, opts.Out, opts.Mu, req, lang)
	}
	if !ans.Answered || !ans.Allow {
		code := "user_declined"
		rationale := localized(lang, "用户拒绝了本次请求", "denied by the user")
		if !ans.Answered {
			code = "approval_unanswered"
			rationale = localized(lang, "本次授权没有收到回答；未授予能力", "no authorization answer was received; no capabilities were granted")
		}
		notify(Note{Tool: call.Name, ToolCallID: call.ID, Kind: NoteDenied, Level: Deny, Lang: lang,
			DecisionCode: code,
			Source:       v.Source, Needs: needs,
			Summary: req.Summary, Rationale: rationale})
		return blockCall(call, v, rationale+"; propose a different approach or ask what they would prefer")
	}
	dec := applyNeeds(call, opts, ans.Needs, ans.Scope, lang)
	if dec == nil {
		dec = &agentcore.BeforeToolCallDecision{}
	}
	if dec.Block {
		return dec
	}
	dec.OperatorConfirmed = call.RequireOperatorConfirmation || call.RequirePolicyApproval
	dec.PolicyApproved = call.RequirePolicyApproval
	// The person's answer decides the envelope. Asking for an unconfined run
	// and then forcing Sandbox would silently discard it: the executor ignores
	// Direct whenever Sandbox is set, so the command would run contained and
	// fail on the very path the answer was meant to open. Containment is the
	// default only when the answer did not choose otherwise.
	unconfined := ans.Exec == ExecUnconfined && hasNeed(ans.Needs, CapUnconfined)
	if opts.Enforce {
		// The tool's ForceSandbox ignores the envelope; never report an escape
		// the execution layer will not perform.
		unconfined = false
	}
	if unconfined {
		dec.Direct = true
		if executionRequiresUnconfined(ctx) {
			dec.ExecutionBinding = executionBinding(ctx)
		}
	} else if v.Level == Contain && !dec.BrowserRuntime {
		dec.Sandbox = true
	}
	if opts.Enforce {
		dec.Direct = false
		dec.BrowserRuntime = false
		dec.Sandbox = true
	}
	// applyNeeds already carries a network need the person granted. The
	// reviewer's own grant has no Need (it would have blocked the call
	// otherwise), so carry that one here; never infer a grant from Approve
	// alone when the answer omitted the capability.
	if v.Network && NetworkRequired(ctx, call.Name, call.Arguments) {
		dec.Network = true
	}
	granted := ans.Needs
	if len(granted) == 0 {
		granted = needs
	}
	kind := NoteApproved
	if opts.Enforce {
		kind = NoteSandboxed
	} else if unconfined {
		// The person chose to leave the sandbox; say so rather than folding it
		// into an ordinary approval.
		kind = NoteEscaped
	}
	n := Note{Tool: call.Name, ToolCallID: call.ID, Kind: kind, Level: Allow, Lang: lang,
		Source: v.Source, Granted: granted,
		Summary: req.Summary, Risk: v.Risk, Authorization: v.Authorization,
		Rationale: consentRationale(v, ans.Needs, lang), BrowserContainment: v.BrowserContainment, ReviewCoverage: v.Coverage}
	if opts.Enforce && askedToEscape(call) {
		n.Escalation = true
	}
	notify(n)
	return dec
}

// containedDecision is the execution envelope for a call the reviewer asked to
// contain. Containment is a filesystem boundary, not a veto on capabilities the
// same review granted separately: a contained command may still have network
// access (the grant applies inside the sandbox, not on the host). Dropping the
// bit here made the executor refuse a call the reviewer had already authorized.
func containedDecision(ctx context.Context, call agentcore.AgentToolCall, v Verdict) *agentcore.BeforeToolCallDecision {
	dec := &agentcore.BeforeToolCallDecision{Sandbox: true}
	if v.Network && NetworkRequired(ctx, call.Name, call.Arguments) {
		dec.Network = true
	}
	return dec
}

// applyNeeds turns one answered set into execution flags and standing grants.
// One answer, one registration path: no caller writes a grant directly.
func applyNeeds(call agentcore.AgentToolCall, opts ConsentOpts, needs []Need, scope Scope, lang string) *agentcore.BeforeToolCallDecision {
	dec := &agentcore.BeforeToolCallDecision{}
	for _, n := range needs {
		switch n.Cap {
		case CapReadOutside:
			if scope == ScopeOnce {
				if dec.ReadGrant == "" {
					dec.ReadGrant = n.Path
				}
				_, _ = grants.Add(grants.Grant{Path: n.Path, Allow: grants.Read, Scope: grants.Exact,
					Lifetime: grants.Session, Source: "consent (once)"})
				continue
			}
			life := grants.Session
			if scope == ScopeRemembered {
				life = grants.Remembered
				if opts.PersistReadRoot != nil {
					_, _ = opts.PersistReadRoot(n.Dir)
				}
			}
			if n.Dir != "" {
				_, _ = grants.AddReadRoot(n.Dir, life, "consent")
			}
		case CapWriteOutside:
			if scope == ScopeOnce {
				if dec.WriteGrant == "" {
					dec.WriteGrant = n.Path
				}
				_, _ = grants.Add(grants.Grant{Path: n.Path, Allow: grants.Write, Scope: grants.Exact,
					Lifetime: grants.Session, Source: "consent (once)"})
				continue
			}
			if n.Dir != "" && opts.GrantWritable != nil {
				_, _ = opts.GrantWritable(n.Dir, scope == ScopeRemembered)
			}
		case CapNetwork:
			dec.Network = true
		case CapHostControl:
			dec.HostControl = true
		case CapBrowserRuntime:
			dec.BrowserRuntime = true // one invocation, never a standing path/Direct grant
		case CapToolchain:
			grant, err := applyProfile(n.Profile, scope)
			if err != nil {
				return profileBlocked(call, permissions.Auto, "grant_store_unavailable", err.Error())
			}
			dec.Toolchain = grant
		case CapUnconfined:
			// The caller decides the execution envelope; an escape is never
			// remembered and never establishes a standing grant.
		}
	}
	return dec
}

func hasNeed(needs []Need, cap Capability) bool {
	for _, n := range needs {
		if n.Cap == cap {
			return true
		}
	}
	return false
}

func hasPathNeed(needs []Need) bool {
	for _, n := range needs {
		if n.Cap == CapReadOutside || n.Cap == CapWriteOutside {
			return true
		}
	}
	return false
}

func consentRationale(v Verdict, needs []Need, lang string) string {
	// Capabilities describe WHAT was granted, not WHY. Notes already carry
	// Granted separately; do not replace the reviewer's explanation when a
	// call also asks for network, outside paths or another capability.
	for _, reason := range v.Reasons {
		if reason = strings.TrimSpace(reason); reason != "" {
			return reason
		}
	}
	if len(needs) == 0 {
		return localized(lang, "无需额外能力", "no extra capabilities were needed")
	}
	parts := make([]string, 0, len(needs))
	for _, n := range needs {
		parts = append(parts, needLabel(n, lang))
	}
	return localized(lang, "已授权："+strings.Join(parts, "、"), "granted: "+strings.Join(parts, ", "))
}

func needLabel(n Need, lang string) string {
	switch n.Cap {
	case CapReadOutside:
		return localized(lang, "读取 "+n.Path, "read "+n.Path)
	case CapWriteOutside:
		return localized(lang, "写入 "+n.Path, "write "+n.Path)
	case CapNetwork:
		if n.Key != "" {
			return localized(lang, "网络 "+n.Key, "network "+n.Key)
		}
		return localized(lang, "联网", "network")
	case CapUnconfined:
		if n.Key != "" {
			return localized(lang, "沙箱外运行（"+n.Key+"）", "run outside the sandbox ("+n.Key+")")
		}
		return localized(lang, "沙箱外运行", "run outside the sandbox")
	case CapHostControl:
		return localized(lang, "控制非本会话创建的终端/浏览器（宿主权限）", "control an external terminal/browser with host authority")
	case CapBrowserRuntime:
		return localized(lang, "仅浏览器在外层 Seatbelt 之外运行（保留 Chromium 自身沙箱与独立 profile）", "browser-only runtime outside Seatbelt (Chromium sandbox and separate profile retained)")
	case CapToolchain:
		return profileLabel(n.Profile)
	default:
		return "capability"
	}
}

func (n Need) String() string { return needLabel(n, "en") }

// promptConsent is the REPL's single-question shape. It never asks two
// questions: every need is shown together.
func promptConsent(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req ConsentRequest, lang string) ConsentAnswer {
	if in == nil || out == nil {
		return ConsentAnswer{}
	}
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	fmt.Fprintf(out, "\n%s needs authorization:\n", req.Tool)
	if s := strings.TrimSpace(req.Summary); s != "" {
		fmt.Fprintf(out, "  %s\n", s)
	}
	for _, n := range req.Needs {
		fmt.Fprintf(out, "  • %s\n", needLabel(n, lang))
	}
	onlyOnce := false
	for _, n := range req.Needs {
		if n.Cap == CapUnconfined {
			onlyOnce = true
		}
	}
	if onlyOnce {
		fmt.Fprint(out, "  [y] allow this call once   [N] deny\nChoice: ")
	} else {
		fmt.Fprint(out, "  [y] allow once   [a] allow these scopes for this session   [s] remember   [N] deny\nChoice: ")
	}
	line, ok := readLineOrCancel(ctx, in)
	if !ok {
		return ConsentAnswer{}
	}
	ans := ConsentAnswer{Answered: true, Needs: req.Needs, Exec: ExecSandboxed}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		ans.Allow, ans.Scope = true, ScopeOnce
	case "a", "all", "session":
		if onlyOnce {
			return ConsentAnswer{Answered: true}
		}
		ans.Allow, ans.Scope = true, ScopeSession
	case "s", "save", "remember":
		if onlyOnce {
			return ConsentAnswer{Answered: true}
		}
		ans.Allow, ans.Scope = true, ScopeRemembered
	default:
		return ans
	}
	for _, n := range req.Needs {
		if n.Cap == CapUnconfined {
			ans.Exec = ExecUnconfined
		}
	}
	return ans
}

// PromptConsent is the exported stdin shape for drivers that own no Confirm
// callback (notably the sandbox-denial recovery question).
func PromptConsent(ctx context.Context, in *bufio.Reader, out io.Writer, mu *sync.Mutex, req ConsentRequest, lang string) ConsentAnswer {
	return promptConsent(ctx, in, out, mu, req, lang)
}

// ConsentFromApproval adapts the driver callback to the consent gate: the
// driver speaks ApprovalRequest/ApprovalAnswer, the gate speaks
// ConsentRequest/ConsentAnswer.
func ConsentFromApproval(f func(context.Context, ApprovalRequest) ApprovalAnswer) ConsentConfirm {
	if f == nil {
		return nil
	}
	return func(ctx context.Context, req ConsentRequest) ConsentAnswer {
		legacy := ApprovalRequest{
			Kind: ApprovalConsent, Tool: req.Tool, Summary: req.Summary,
			Source:        req.Source,
			Justification: req.Justification, Mode: req.Mode, Level: req.Level,
			Rationale: req.Rationale, Origin: req.Origin, Needs: req.Needs,
		}
		a := f(ctx, legacy)
		needs := a.Needs
		if len(needs) == 0 && a.Approve {
			// Older dialog implementations answer only Approve; the request is
			// the exact set they were shown and approved.
			needs = req.Needs
		}
		return ConsentAnswer{Allow: a.Approve, Answered: a.Answered, Scope: a.Scope,
			Needs: needs, Exec: a.Exec}
	}
}
