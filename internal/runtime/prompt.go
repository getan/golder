// This file implements system-prompt assembly (US-021, #40), the golder port of
// pi's prompt construction. A run's system prompt is built from three layers,
// in order:
//
//  1. a base instruction (who the agent is and how it should behave),
//  2. an environment block (working directory, OS/arch, current date),
//  3. the user-wide AGENTS.md under the state root (when present), and
//  4. every project AGENTS.md found on the path from a root directory down to
//     the working directory, concatenated general-to-specific.
//
// The AGENTS.md ordering mirrors zero/pi's monorepo behavior: a repo-root
// AGENTS.md states broad conventions, and a nested package's AGENTS.md refines
// them, so the more specific file appears later and takes precedence in the
// model's reading.
package runtime

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/golderhome"
)

// agentsFileName is the per-directory instruction file injected into the system
// prompt, general-to-specific from the root down to the working directory.
const agentsFileName = "AGENTS.md"

// PromptInputs is the launch-side context a system prompt is built from, kept
// together so a fresh session and a RESUMED one assemble their prompt the same
// way. It carries the user-authored inputs (Base replaces the default guide,
// Appends layer after everything) plus the environment the run is in.
type PromptInputs struct {
	// Base replaces the default coding-assistant guide when non-empty.
	Base string
	// Appends are layered after the guide, environment block, AGENTS.md and
	// skills, in order.
	Appends []string
	// WorkingDir anchors both the environment block and the AGENTS.md walk.
	WorkingDir string
	// Skills are advertised in an <available_skills> block at the end.
	Skills []*Skill
	// Tools decides whether skills are advertised at all (see HasReadTool).
	Tools []agentcore.AgentTool
}

// Build assembles the system prompt for these inputs. It is the ONE assembly
// path: SetupEnv builds a fresh session's prompt through it, and a resumed
// session builds a fresh one with the session's own Base/Appends substituted
// (see cli.ResumeSystemPrompt), so the two can never drift apart.
func (in PromptInputs) Build() (string, error) {
	return BuildSystemPrompt(PromptConfig{
		BaseInstruction:    in.Base,
		WorkingDir:         in.WorkingDir,
		Root:               in.WorkingDir,
		AppendInstructions: in.Appends,
		Skills:             in.Skills,
		ReadToolAvailable:  HasReadTool(in.Tools),
	})
}

// HasReadTool reports whether the read tool is in the set. Skills are
// advertised in the prompt only then, since the model loads a skill's body with
// that tool.
func HasReadTool(tools []agentcore.AgentTool) bool {
	for _, t := range tools {
		if t.Name() == "read" {
			return true
		}
	}
	return false
}

// PromptConfig configures system-prompt assembly. The zero value is usable: it
// produces the base instruction plus an environment block for the process
// working directory, with no AGENTS.md injection.
type PromptConfig struct {
	// BaseInstruction is the leading text of the system prompt. When empty,
	// DefaultBaseInstruction is used.
	BaseInstruction string
	// WorkingDir is the directory the run operates in. When empty, the process
	// working directory (os.Getwd) is used. It anchors both the environment
	// block and the lower bound of the AGENTS.md walk.
	WorkingDir string
	// Root bounds the AGENTS.md walk at its top. AGENTS.md files are injected for
	// every directory from Root down to WorkingDir, inclusive. When empty, only
	// WorkingDir's own AGENTS.md (if any) is considered — no ancestor walk.
	Root string
	// AppendInstructions are appended verbatim to the end of the assembled
	// prompt, in order, each preceded by a blank line. This is the sink for
	// --append-system-prompt (mirrors pi): extra guidance layered after the base
	// instruction, environment block, and AGENTS.md. Empty entries are skipped.
	AppendInstructions []string
	// Now supplies the timestamp for the environment block. When nil, time.Now
	// is used. Injected for deterministic tests.
	Now func() time.Time
	// ReadFile reads a file's contents. When nil, os.ReadFile is used. Injected
	// for tests so AGENTS.md layout can be faked without touching disk.
	ReadFile func(path string) ([]byte, error)
	// GlobalInstructionsPath is the user-wide AGENTS.md injected before the
	// project chain. When empty, $GOLDER_HOME/AGENTS.md (typically
	// ~/.golder/AGENTS.md) is used. The read is best-effort: a missing or
	// unreadable file is skipped, so personal instructions can never block a run.
	GlobalInstructionsPath string
	// Skills are the model-invocable skills to advertise in an <available_skills>
	// block at the end of the prompt (mirrors pi's progressive disclosure). Only their
	// name/description/location are injected; the model loads a skill's body with
	// the read tool on demand. Skills flagged disable-model-invocation are
	// filtered out by FormatSkillsForPrompt. Empty means no skills block.
	Skills []*Skill
	// ReadToolAvailable signals whether the read tool is in the current tool set.
	// Skills are advertised only when it is true, since the model needs the read
	// tool to load a skill's body; otherwise the block is omitted entirely.
	ReadToolAvailable bool
	// LookPath resolves a program on PATH, for the environment block's note on
	// which search program a shell should use. When nil, exec.LookPath is used;
	// injected so the note can be asserted for both answers on any machine.
	LookPath func(string) (string, error)
}

// DefaultBaseInstruction is the leading system-prompt text used when
// PromptConfig.BaseInstruction is empty.
const DefaultBaseInstruction = "You are golder, a helpful coding agent. " +
	"Use the available tools to inspect files and accomplish the user's request precisely and concisely.\n\n" +
	planGuide + "\n\n" +
	todoGuide + "\n\n" +
	choiceGuide + "\n\n" +
	taskGuide + "\n\n" +
	patchGuide + "\n\n" +
	sandboxGuide + "\n\n" +
	approvalGuide + "\n\n" +
	codeSearchGuide + "\n\n" +
	inspectGuide + "\n\n" +
	batchGuide + "\n\n" +
	searchGuide + "\n\n" +
	contextGuide

// planGuide sets the opening move: say what you are about to do before the
// first tool call, and ask before a fork that would be expensive to undo. It is
// scoped to the start of a task on purpose — batchGuide and searchGuide still
// forbid narrating between calls, which is the complaint this guide would
// otherwise create.
//
// The ask-first clause is narrow: only a fork that changes the plan (two
// plausible designs, an ambiguous target) or that costs real work to reverse.
// A question for its own sake costs a round trip and is not what this asks for.
const planGuide = "Open with the plan: with your first tool calls of a non-trivial task, state in one or " +
	"two sentences what you are going to do and why — the approach, and the files or areas it touches. " +
	"Not a script of every step, and no narration after that. Then work. The sentence does not wait for " +
	"a round of its own: write it in the same message as the first tool calls, so the plan costs no " +
	"extra turn and does not delay the work. If the task takes a todo list, the sentence comes first " +
	"and the todo call follows it in that same message — opening with a bare list of tasks reads as " +
	"abrupt, and the person wants to know what you understood before they see the steps. If the " +
	"request leaves a real " +
	"fork in approach — two plausible designs, an ambiguous target, a choice that is costly to undo — " +
	"ask the one question that decides it before you start, instead of picking for the user and " +
	"redoing the work later."

// todoGuide instructs the model on how to drive the todo tool. It is appended to
// the default base instruction so multi-step work is planned and its progress is
// made visible to the user (US-011).
const todoGuide = "When a request needs multiple steps or tools, start with todo to plan and track the work before acting. " +
	"A simple one-shot lookup or single-step action does not need a todo list; call the needed tool directly. " +
	"If the first tool call shows more steps remain, create the todo list before continuing. " +
	"If a request can be answered without tools, answer directly without todo. Submit the entire task list each call (it replaces the previous " +
	"list); each item has a content string and a status of pending, in_progress, or completed. " +
	"Keep exactly one item in_progress at a time, and mark an item completed as soon as it is " +
	"done before starting the next. " +
	"When you create a todo list, say one or two sentences about the approach first, then make the todo " +
	"call in that same message: the todo call is the FIRST tool call you make, but it is not the " +
	"first thing you write. Never send a bare todo list with no sentence — the plan explains the " +
	"list, and the two belong to one turn, not two. Do not spend a whole round on prose and call " +
	"the todo tool afterwards either — the list is " +
	"what makes the remaining steps visible and keeps the run from ending early. Never end a " +
	"turn by describing the next step — \"I'll now check X\" is a progress report, not a " +
	"result. Call the tool that does it, or give the final answer."

// choiceGuide points the model at the ask_user card: when a step needs the
// user to choose between concrete options, that is a tool call and not the end
// of the turn, so the run resumes with the answer instead of stopping.
const choiceGuide = "When a step needs the user to choose between concrete options, call the ask_user tool " +
	"instead of ending the turn with a prose question: it shows a mandatory choice card, blocks this " +
	"call until the user picks one option, and returns the picked option as the tool result so you " +
	"continue from there. Give 2 to 6 short option labels; set multiSelect when more than one option " +
	"may apply. The card always adds its own Other option " +
	"where the user can type a different answer, so do not list one yourself. Use it only for a real " +
	"decision only the user can make, never for capability approvals (the approval dialog handles " +
	"those) or a question you can answer by inspecting the project."

// patchGuide teaches the default local patch workflow without forbidding
// user-directed file operations in an authorized local or remote terminal pane.
const patchGuide = "Prefer apply_patch for ordinary local workspace edits. One call carries a patch that can add, " +
	"update, move, or delete any number of files. The patch is plain text in this format:\n\n" +
	"*** Begin Patch\n" +
	"*** Add File: path/new.go        (then one \"+\" line per content line)\n" +
	"*** Update File: path/old.go     (optional next line: *** Move to: path/new.go)\n" +
	"@@ optional context marker\n" +
	" unchanged line\n" +
	"-removed line\n" +
	"+added line\n" +
	"*** Delete File: path/gone.go\n" +
	"*** End Patch\n\n" +
	"Before writing an Update hunk, use read on the exact region and copy the context lines " +
	"verbatim from the file. Do not reconstruct context from memory or from an earlier turn. " +
	"Use about three unchanged lines above and three below each change; if the block is not " +
	"unique, add an @@ anchor naming its function/class (a second @@ can name a nested scope). " +
	"Every update hunk starts with @@ and carries at least one line prefixed by a space (context), " +
	"\"-\" (remove), or \"+\" (add); put every hunk for the same file in that one Update section, " +
	"one @@ each in file order. Add \"*** End of File\" to anchor a hunk at the end of a file. " +
	"Hunks are matched against the file AS IT IS NOW: re-read a file in the same turn if an earlier " +
	"patch or edit touched it, keep hunks non-overlapping, and never let one hunk's context include " +
	"a line another hunk changes. Paths are workspace-relative. Context matching tolerates " +
	"whitespace and typographic punctuation, but it cannot invent a line that is not there: a " +
	"failed hunk writes nothing. Do not resend the same patch; read the closest region named in " +
	"the error and rebuild only that hunk.\n\n" +
	"For a user-requested task in an existing terminal pane, local or already connected through SSH/mosh, " +
	"reviewed commands through tuios may create or modify files; the local apply_patch tool cannot " +
	"reach files available only on the remote host. A user-owned pane needs the applicable " +
	"one-call host_control:true or operator-confirmed session claim. Pane control or a root login " +
	"does not itself authorize unrelated effects. When the user requested the exact action and the " +
	"normal gate permits it, do not require the person to run it merely because it is a pane. " +
	"For SSH/mosh, inspect the current pane and verify " +
	"the remote host and account before mutation; use tuios run with script and its remote guard. " +
	"Do not let a dropped SSH connection redirect remote work into a local shell. For large or " +
	"multiline pane edits, use tuios run with script. Preserve unrelated content and permissions " +
	"unless the user requested changing them, and verify the result. Changes to access control " +
	"such as authorized_keys require the user's " +
	"explicit intent for the target account and public key; do not read or disclose private keys. " +
	"All calls remain subject to normal security review, pane-control and credential protections. " +
	"Do not bypass a refusal; if execution state is unknown, inspect it and never automatically replay."

// codeSearchGuide names the grep tool as THE way to search file contents — the
// grep the model reaches for, so the reflex lands on a tool that respects the
// workspace boundary, returns bounded results, and keeps its calls visible to
// the driver's grouping (a shell pipeline renders as its own card, while the
// named tools batch in parallel).
//
// The guide names the arguments that used to send the model to a shell —
// context lines, case-insensitive matching, whole words, literal patterns,
// inverted matches, file lists, type filters, hidden and ignored files, and now
// the path list, exclude and limit that a "several directories, minus the
// tests, first N hits" query needs — because an argument list is what makes
// "use bash rg" a legitimate reading: the old text told the model to reach for
// `rg` through bash whenever it needed a flag the schemas did not expose, and
// named context lines as the example. The guide has to name the arguments now
// that they exist, and must not name a gap that has closed: it pointed at
// `--type` long after `type` shipped, which kept inviting the shell for a
// search the tool already does. What genuinely remains outside the tools is
// named as such instead of being left to inference: multiline mode, and
// aggregation over matches, which are the two shapes a shell does better.
//
// The reading half is stated as a rule because it is the other half of the same
// reflex: `cat`, `sed -n`, `head` and `tail` over a file are how a model views
// code by habit, and each has a tool-side answer (read with offset/limit) that
// is bounded, line-numbered, and says when it truncated. Naming the tools
// without forbidding the shell spelling leaves the reflex intact.
//
// The closing sentence covers the machine where ripgrep is absent, which is
// also the machine where the tools cannot run at all (they are ripgrep-backed):
// telling the model to fall back to the shell's grep/find is the only advice
// that works there, and the environment block says which world it is in.
const codeSearchGuide = "To search code, use the grep tool (file contents) and the find tool " +
	"(file names); grep is golder's own ripgrep-backed search. Scope it with path (one " +
	"directory or a list of them), keep files with glob or type, drop them with exclude " +
	"(e.g. exclude=\"*_test.go\"); limit caps how many matches come back (default 1000) and " +
	"context shows the lines around each hit. It also takes ignore_case, word, literal, " +
	"invert, files_only, hidden and no_ignore (patterns are regexps, so (?i) works inline " +
	"too). Prefer them over a shell pipeline — they respect the workspace boundary, return " +
	"bounded results, and batch in parallel — and reach for `rg` through bash only for what " +
	"the tools have no argument for: multiline mode, and aggregating matches (`rg -l | " +
	"xargs`, `sort -u`, `wc -l`). For ordinary local workspace reads, use the read tool and its " +
	"offset/limit instead of `cat`, `sed -n`, `head` or `tail`: it numbers the lines and says " +
	"when it truncated. For a user-directed terminal pane " +
	"workflow or files accessible only through SSH/mosh, use the authorized pane with bounded output; " +
	"local read tools do not inspect a remote shell. When ripgrep is not installed (the environment block says so), " +
	"the tools cannot run at all: search from a shell with `grep` and `find` instead. Inside " +
	"a shell, prefer `rg` when it is installed and fall back to `grep`/`find` when it is not."

// inspectGuide states which half of the tool set to reach for when looking at
// code, and how to issue a multi-file read.
//
// The default is the native read tools, and the reason is a real asymmetry
// rather than a preference: read/grep/find/ls/view_image run in-process (no
// sandbox spawn) and return bounded output that names its own truncation. A
// read-only bash command is *contained in the sandbox* (agenttool/bash_tool.go,
// the containment floor under the recognizer), which is a process spawn and a
// policy to satisfy; it also renders as its own card instead of folding into the
// cell. So "prefer the tools" is the cheap path as well as the quiet one — but
// only where the tools can express the read, and the guide names the places they
// cannot (`git` has no native tool at all; multiline and aggregated search were
// already the shell's, per codeSearchGuide; a command's own output is a read no
// path argument describes). Note that the reviewer is not part of this
// asymmetry any more: every call is graded, so a native read and a shell read
// pay the same review — what differs is the spawn and the card.
// Without that second half the rule reads as "never touch a shell", which would
// push the model off legitimate work like `git diff` — the same failure the
// search guide had when it pointed at `--type` long after the tool had it.
//
// The batching half exists because of what the transcript does with a batch:
// consecutive native reads coalesce into one `• Explored` cell, and the model's
// own text seals that cell (transcript.announceToolCard). Measured over ten real
// sessions, that is why nearly half the cells wrapped a single call — the reads
// were fine, the narration between them split them. So the rule is stated as
// "narrate before or after a batch, not inside it" rather than "do not narrate":
// a progress line is worth keeping, and the user still needs to follow along.
const inspectGuide = "To inspect code, default to the tools: read, grep, find, ls and " +
	"view_image run in-process, skip the risk reviewer, return bounded output that says when " +
	"it truncated, and render as one cell rather than a card per command. Reach for bash only " +
	"for a read the tools cannot express — a multiline or aggregated search, anything git " +
	"(`git diff`, `git log`, `git status`), or a command's own output, such as a test or build " +
	"log. When you need several files or searches, ask in ONE message: the calls run as one " +
	"batch and land as one cell, while a line of narration between them splits the work into " +
	"separate rounds, each with its own cell. Narrate before or after a batch, not inside it."

// batchGuide teaches the parallelism contract of the tool loop: independent
// calls issued in ONE assistant message run concurrently (read/grep/find/ls and
// the rest of the read-only tools), while the same calls split across messages
// run one round after another. This is the codex "parallelize tool calls
// whenever possible" rule adapted to golder's bridge — there is no
// multi_tool_use namespace here, the message's own tool-call list IS the batch.
// The second half is the codex shell rule: a chained command renders as one
// transcript card, so unrelated steps belong in separate calls.
const batchGuide = "Batch independent tool calls in a single message: read, grep, find, ls and " +
	"bash calls issued together run in parallel, while the same calls split across messages run " +
	"one round after another. Sequence calls only when a later call consumes an earlier result — " +
	"two separate shell calls run concurrently, so ordering between them means either separate " +
	"messages or chaining inside one call. Keep each shell call to one step: put unrelated " +
	"commands in their own calls rather than chaining them with `;` or `&&`, and skip banner " +
	"echoes like `echo \"===\"`, which render as extra cards and hide which step failed."

// taskGuide instructs the model on how to use the generic `task` tool (US-008,
// #458). The task tool dispatches an independent sub-agent that runs its own
// agent loop and returns its final report, so it is the mechanism for
// delegation and fan-out. The gate is explicit authorization: only a request
// (from the user, AGENTS.md, or a loaded skill) for sub-agents, delegation, or
// parallel agent work opens it; "be thorough" or "research this" does not.
// Once authorized, the guide keeps the critical path local and delegates only
// bounded sidecar work. A fresh child gets the project brief but no parent
// conversation; a fork inherits both, which is the escape hatch for a task that
// continues work already discussed. Emitting MULTIPLE task calls in a single
// assistant message runs those sub-agents in parallel, letting skills like
// /graph achieve real concurrency.
// searchGuide disciplines web research so it terminates: batch independent
// queries in one turn without preamble narration, open pages with webfetch
// (never pass a URL back into search), never repeat a query or URL, and
// synthesize from cited results after two to three rounds instead of
// searching again.
const searchGuide = "For web research: issue searches immediately, without narrating each one; " +
	"batch independent queries in a single turn. Open result pages with the webfetch tool — " +
	"never pass a URL as a search query. Never repeat a search query or re-open a page; " +
	"reuse the cited results. After two to three rounds, synthesize the answer from what is " +
	"cited instead of searching again."

const taskGuide = "Use the task tool only when the user or applicable AGENTS.md or loaded skill instructions " +
	"explicitly ask for sub-agents, delegation, or parallel agent work — otherwise do not spawn one. " +
	"Requests for depth, thoroughness, research, investigation, or detailed codebase analysis do not " +
	"count as permission to spawn. If in doubt, do the work yourself. " +
	"Before delegating, plan locally and identify the immediate next step that blocks progress: do that " +
	"step yourself. Only delegate a concrete, bounded sidecar subtask that can run independently " +
	"alongside useful local work; a whole job you could do yourself is not one, so continue locally. Do " +
	"not delegate a blocking step, tightly coupled or urgent work, or a task you cannot state as a " +
	"self-contained brief. Do not duplicate work between yourself and a child, and do not issue another " +
	"task call on the same unresolved thread unless the new ask is genuinely different. Handle quick " +
	"lookups and small edits directly when delegation would add more overhead than value. " +
	"When you do delegate, give each child a clear goal, relevant context, constraints, file ownership " +
	"and acceptance checks. Choose context=fresh for self-contained work needing little conversation " +
	"history; it retains system instructions and a git-status brief. Choose context=fork for work that " +
	"depends on prior findings or decisions in this conversation. Children share the working tree and do " +
	"not coordinate automatically: assign non-overlapping files for concurrent edits, and do not edit a " +
	"child's assigned files yourself while it runs. If edits overlap, serialize them or explicitly " +
	"arrange separate worktrees and integrate the results. Batch independent task calls into a single " +
	"message for parallel execution; a dependent task must wait for the result it needs. While a child " +
	"runs, do meaningful non-overlapping work instead of waiting by reflex; do not redo its task. Both " +
	"modes return only a final report. Review and integrate each child's changes and test results before " +
	"reporting completion. Neither context mode grants additional tools or permissions."

// contextGuide points at the context-budget tools: the model should size long
// stretches of work to the room it actually has and roll into a fresh window
// between unrelated tasks instead of waiting for the window to fill up.
const contextGuide = "The context window is finite. Check the remaining budget with " +
	"get_context_remaining before committing to long stretches of work (many-file reads, " +
	"large refactors, long test loops). When the current task is finished and an unrelated " +
	"one is next — or the window is nearly full — call new_context to continue in a fresh " +
	"window: the finished work is summarized and recent messages are kept, so nothing is lost."

// sandboxGuide keeps scratch work inside the paths the OS sandbox can write
// (the working directory and $TMPDIR), so commands do not fail on denied
// writes to sibling or home directories — and delete operations outside those
// roots do not turn into unverifiable half-successes. It also names the
// escalation contract. Escape refusals are one-shot decisions, not permanent
// bans; only a file-path refusal can be recorded for the session. The result
// says which envelope the call actually ran in (bash_tool's escapeNote), so the
// guide can tell the model to read that line instead of assuming its request
// was granted.
const sandboxGuide = "Shell commands launched by bash may run inside an OS sandbox that confines file writes to the " +
	"working directory and $TMPDIR and turns the network off. For sandboxed bash, create scratch and " +
	"temporary files inside the working directory or $TMPDIR — never in sibling or home directories, " +
	"where writes are denied and nothing can be cleaned up from inside the sandbox. A user-owned " +
	"local or SSH pane may be outside that sandbox; its separate control and review rules still apply. " +
	"If a sandboxed bash command legitimately " +
	"needs access the sandbox denies, ask for it with sandbox_permissions=\"require_escalated\" and a " +
	"short justification; that is a normal request, not a failure. The approval mode decides who " +
	"answers: the reviewer under auto, the user under ask. The result then says which envelope the " +
	"call ran in — \"escape granted\" means it ran outside the sandbox, \"escape not granted\" means it " +
	"stayed contained — and that line is the fact to reason from; your request is not the fact. When " +
	"it says not granted, that answer applies to this call. A new user turn or materially changed " +
	"request is decided fresh. In auto, the gate can perform one bounded second review using an " +
	"observed matching failure and the first decision before any execution; do not submit a duplicate " +
	"just to trigger that review. If an earlier contained call actually ran and newly failed, its " +
	"output may support a remaining review, subject to the same limit. Stop after the gate blocks " +
	"the request, after a user refusal, or after an outside-sandbox failure. Never replay unknown " +
	"or partial effects; rewording a justification is not new evidence. Prefer a path-scoped grant " +
	"(/boundary readable add <path> or /boundary writable add <dir>) when it resolves the need. " +
	"Only a security-flagged refusal escalates to the user to choose a path grant or one " +
	"outside-sandbox run. " +
	"Only a file-path refusal reported as \"refused earlier in this session\" is recorded; do not ask " +
	"again for that exact path in this session. For one literal git push, including " +
	"a different repository, use `git -C <repo> push ...`; do not use `cd <repo> && git push`, " +
	"because shell chaining prevents deterministic remote resolution. Keep " +
	"network:on but do not guess credential paths or add require_escalated merely because the remote " +
	"needs authentication: the authorization gate resolves the effective push transport locally and " +
	"turns a verified SSH or HTTPS remote and bound hook into a binding-checked one-call capability. If any sandboxed git push " +
	"exits non-zero, do not classify its error text: request one outside-sandbox retry with network:on and require_escalated; " +
	"the gate may perform a bounded automatic re-review before deciding, without rerunning the push. " +
	"If the gate blocks the request or the outside-sandbox retry fails, stop. Never assume a failed " +
	"push changed no remote refs."

// approvalGuide keeps capability approvals from becoming a retry loop while
// preserving the user's ability to make a fresh decision. It separates
// one-shot risk-reviewer, sandbox and network refusals from recorded path
// refusals: only the latter is a session ban. It also covers the shapes that
// caused repeated human dialogs: per-call network grants, path consent raised
// by an absolute $HOME operand the call did not need, and PTY allocation.
const approvalGuide = "Approvals are capability answers for one call, not permanent bans. " +
	"Batch calls that need the same capability: one command for several downloads or network tests, " +
	"one write to a known external path, one interactive run. " +
	"Only file-path refusals are durable session bans: when the result says the path was refused earlier in this " +
	"session, do not ask again for that exact path in this session. Everything else — a sandbox escape, " +
	"a network request, or a credential-carrying call turned down by the risk reviewer — is decided " +
	"fresh on a new call and leaves no standing record. A changed call is a new question. For an exact " +
	"sandbox-escalation request with an observed matching failure, the gate may perform one automatic " +
	"second review with the failure and first decision as evidence before any execution; that review " +
	"may authorize the bounded outside-sandbox retry, and only a security-flagged " +
	"refusal escalates to the user (preferring a path-scoped boundary grant over a whole-command escape). " +
	"After that second refusal the request stops without another review. A changed shape includes: the person authorizes it in a new turn, the permission mode changed to " +
	"ask so the person answers instead of the reviewer, the caller established where a credential is " +
	"meant to go, a narrower target or scope, or a different path. When the person explicitly asks you " +
	"to run the same call again, submit it for their decision — do not refuse on the harness's or the " +
	"person's behalf. Only an unbroken loop of identical calls in one turn, with no new information, " +
	"must stop. " +
	"Never report a refusal as a permanent property of a credential, host, or tool, and never call a " +
	"credential invalid without an actual authentication result (401/403). Say what happened: which call " +
	"was turned down, by whom, and what would make it decidable. " +
	"When a sandboxed command cannot allocate a pseudo-terminal (PTY), assess whether it is safe " +
	"to repeat and whether sandbox restrictions may be responsible. If so, request one reviewed " +
	"outside-sandbox retry with sandbox_permissions=\"require_escalated\" and a short justification; " +
	"the reviewer decides under auto and the user under ask. Never repeat a command whose effects " +
	"or execution state are unknown. If the gate blocks the request or an outside-sandbox retry fails, stop and " +
	"report it; an escape may not solve host PTY exhaustion. Use an in-process or unit test when " +
	"appropriate. " +
	"Never redirect GOCACHE, GOMODCACHE or GOPATH into the repository to evade the sandbox; use " +
	"the installed Go defaults, and request the exact cache path once if the boundary denies it. " +
	"For Go builds/tests, prefer bash profile=\"go\" to request scoped SDK/module reads and build-cache writes; " +
	"profile=\"go-download\" additionally requests module-cache writes, but network=on remains separate. " +
	"Profiles are capability requests, not sandbox escapes; do not combine them with require_escalated. " +
	"Do not download Chromium/Chrome-for-Testing into a checkout: use an installed browser or a " +
	"shared cache outside repositories, and clean any explicit test runtime after the opt-in run. " +
	"Invoke installed programs by name rather than by an absolute $HOME path, so a read the call " +
	"does not need does not raise a consent dialog. " +
	"For predictable out-of-workspace I/O, ask once for a boundary grant " +
	"(/boundary readable|writable add), and state network intent up front so the reviewer can " +
	"authorize it."

// BuildSystemPrompt assembles the full system prompt from cfg: base instruction,
// environment block, then AGENTS.md files ordered general-to-specific from Root
// down to WorkingDir. Missing AGENTS.md files are skipped silently; only a
// present-but-unreadable file (a real I/O error other than not-exist) is
// reported.
func BuildSystemPrompt(cfg PromptConfig) (string, error) {
	base := cfg.BaseInstruction
	if base == "" {
		base = DefaultBaseInstruction
	}
	wd := cfg.WorkingDir
	if wd == "" {
		if cwd, err := os.Getwd(); err == nil {
			wd = cwd
		}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	readFile := cfg.ReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}

	var b strings.Builder
	b.WriteString(base)

	b.WriteString("\n\nEnvironment:\n")
	fmt.Fprintf(&b, "- Working directory: %s\n", wd)
	fmt.Fprintf(&b, "- OS: %s/%s\n", runtime.GOOS, runtime.GOARCH)
	fmt.Fprintf(&b, "- Search: %s\n", searchTooling(cfg.LookPath))
	fmt.Fprintf(&b, "- Date: %s", now().Format("2006-01-02"))

	// User-wide instructions layer in before the project chain, so a repository's
	// AGENTS.md can refine them. Best-effort by design: this file lives in the
	// user's state root, and a permission problem there must not prevent a run.
	globalPath := strings.TrimSpace(cfg.GlobalInstructionsPath)
	if globalPath == "" {
		globalPath = golderhome.File(agentsFileName)
	}
	globalPath = filepath.Clean(globalPath)
	if globalPath != "." && globalPath != string(filepath.Separator) {
		if data, err := readFile(globalPath); err == nil {
			if content := strings.TrimSpace(string(data)); content != "" {
				fmt.Fprintf(&b, "\n\n# User instructions (%s)\n%s", globalPath, content)
			}
		}
	}

	dirs := agentsDirChain(cfg.Root, wd)
	for _, dir := range dirs {
		path := filepath.Join(dir, agentsFileName)
		if filepath.Clean(path) == globalPath {
			continue // already injected as user-wide instructions
		}
		data, err := readFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return "", fmt.Errorf("read %s: %w", path, err)
		}
		content := strings.TrimSpace(string(data))
		if content == "" {
			continue
		}
		fmt.Fprintf(&b, "\n\n# Project instructions (%s)\n%s", path, content)
	}

	// Appended instructions (--append-system-prompt) come last so they layer on
	// top of the base instruction, environment, and AGENTS.md. Each is separated
	// by a blank line; empty entries are skipped.
	for _, extra := range cfg.AppendInstructions {
		extra = strings.TrimSpace(extra)
		if extra == "" {
			continue
		}
		b.WriteString("\n\n")
		b.WriteString(extra)
	}

	// Advertise model-invocable skills last (progressive disclosure), but only
	// when the read tool is available — the model needs it to load a skill's
	// body. FormatSkillsForPrompt returns "" when no visible skill remains, so
	// this leaves a skill-free prompt byte-for-byte unchanged.
	if cfg.ReadToolAvailable {
		b.WriteString(FormatSkillsForPrompt(cfg.Skills))
	}

	return b.String(), nil
}

// searchTooling renders the environment block's one-line note on which search
// program a shell should use. The dedicated grep/find tools are ripgrep-backed,
// so on a machine without ripgrep they cannot run at all and the model's only
// route is the shell's own grep/find — which is exactly the fact the note
// states, so the model does not spend a turn discovering it by failure.
//
// The probe is a LookPath, not a version check: presence is what the tools
// depend on too (they run `rg` by name), and it is cheap enough to do on every
// prompt build. lookPath is injectable so both answers are assertable on any
// machine — the sandboxed and unsandboxed cases must read the same here as the
// tool layer behaves.
func searchTooling(lookPath func(string) (string, error)) string {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if _, err := lookPath("rg"); err == nil {
		return "ripgrep (rg) is installed; prefer it in shell commands (grep/find tools are ripgrep-backed)."
	}
	return "ripgrep (rg) is NOT installed: the grep and find tools cannot run, so search from a shell with grep/find."
}

// agentsDirChain returns the directories whose AGENTS.md should be injected, in
// general-to-specific order (root first, working directory last). When root is
// empty or is not an ancestor of wd, only wd is returned. When wd is empty, the
// chain is empty.
func agentsDirChain(root, wd string) []string {
	if wd == "" {
		return nil
	}
	wd = filepath.Clean(wd)
	if root == "" {
		return []string{wd}
	}
	root = filepath.Clean(root)

	// Walk up from wd to root, collecting each directory, then reverse so the
	// root comes first (general → specific). If root is never reached, wd is not
	// under root, so fall back to wd alone.
	var up []string
	cur := wd
	for {
		up = append(up, cur)
		if cur == root {
			// Reverse in place: root-first.
			for i, j := 0, len(up)-1; i < j; i, j = i+1, j-1 {
				up[i], up[j] = up[j], up[i]
			}
			return up
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached filesystem root without hitting `root`: wd not under root.
			return []string{wd}
		}
		cur = parent
	}
}
