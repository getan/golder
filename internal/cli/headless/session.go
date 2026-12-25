// Package headless drives golder's non-interactive run paths: the print /
// stream-json headless run, the session listing/resume helpers, and the
// process-isolated sub-agent JSON-RPC server (--subagent-rpc).
//
// This file gives headless / stream-json runs the same session persistence and
// resume the interactive front-ends have, through the shared persist path
// (internal/cli/persist.go). Before this, a headless run built an in-memory
// AgentContext and threw it away on exit, so `--output-format stream-json` emitted
// no session id and `--resume`/`--continue` only worked in the REPL.
//
// Now a headless run is backed by a session file: resuming seeds the context
// from a prior session (and re-anchors the branch leaf), a fresh run creates a
// new session, and in both cases the run's newly produced messages are appended
// after it completes. The session id is threaded into the run so it appears in
// the first stream-json event (mirrors pi/Claude Code) and can be passed back via
// --resume to continue the run.
package headless

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/getan/golder/internal/agentcore"
	"github.com/getan/golder/internal/cli"
	"github.com/getan/golder/internal/golderhome"
	"github.com/getan/golder/internal/runtime"
	"github.com/getan/golder/internal/session"
)

// SessionStore returns the session store rooted at ~/.golder/sessions (or under
// the state root), creating the directory on first use. It is shared by the
// headless run path and the interactive REPL.
func SessionStore() (*session.Store, error) {
	dir := golderhome.File(golderhome.SessionsDir)
	if dir == "" {
		return nil, fmt.Errorf("cannot resolve the golder state directory (set %s or a home directory)", golderhome.EnvHome)
	}
	return session.NewStore(dir)
}

// PrintSessions prints the stored sessions, most-recent first, to out. Every
// project's sessions are listed (this is the explicit "show me everything"
// command, so it is not filtered) and each row carries the directory the
// session ran in, which is what makes the rows attributable.
func PrintSessions(out io.Writer) error {
	store, err := SessionStore()
	if err != nil {
		return err
	}
	headers, err := store.List()
	if err != nil {
		return err
	}
	if len(headers) == 0 {
		fmt.Fprintln(out, "no sessions")
		return nil
	}
	for _, h := range headers {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\n", h.ID, h.UpdatedAt.Local().Format("2006-01-02 15:04"), h.Model, cli.SessionDirDisplay(h))
	}
	return nil
}

// ContinueTarget resolves --continue for a launch directory: the most recently
// updated session of the current project. When this project has no sessions the
// newest session of any project is returned together with a note naming its
// directory, so continuing across projects is possible but never silent — the
// caller prints the note. An empty id means the store holds nothing at all.
func ContinueTarget(cwd string) (id, note string, err error) {
	store, err := SessionStore()
	if err != nil {
		return "", "", err
	}
	h, ok, err := cli.MostRecentSession(store, cli.ProjectScope(cwd))
	if err != nil || ok {
		if err != nil {
			return "", "", err
		}
		return h.ID, "", nil
	}
	h, ok, err = cli.MostRecentSession(store, cli.AllSessionsScope())
	if err != nil || !ok {
		return "", "", err
	}
	return h.ID, fmt.Sprintf("no sessions in %s; continuing %s from %s", cwd, h.ID, cli.SessionDirDisplay(h)), nil
}

// headlessSession is the session state backing one headless run: the store, the
// header (whose ID is the session id emitted and used for resume), and the
// branch-tracking cursor (curLeaf/persisted) so the run's messages append as a
// branch descending from the resumed leaf rather than flattening the tree.
type headlessSession struct {
	store   *session.Store
	writer  *session.WriterLock
	header  session.SessionHeader
	curLeaf string // active leaf id to descend from; "" for a fresh session
	// persisted is the number of agentCtx.Messages already on disk before the
	// run; persist appends only Messages[persisted:] as a new branch.
	persisted int
	// model/provider are the model and provider the run actually used, refreshed
	// onto the header before persisting so a resumed run does not write back the
	// original session's stale values (matching the REPL, cli.PersistTurn).
	model    string
	provider string
}

// openHeadlessSession resolves the session backing a headless run: it resumes an
// existing session when resumeID is set (seeding priorMsgs and re-anchoring the
// branch leaf) or creates a fresh session header otherwise. It returns the prior
// messages to seed into the context ahead of the new prompt, plus the session
// state used to persist the run afterward.
//
// prompt is the launch context the system prompt was built from: a resumed run
// rebuilds the prompt from THIS binary through it, carrying the session's own
// user-authored inputs over (see cli.ResumeSystemPrompt).
func openHeadlessSession(resumeID, model, providerName, sysPrompt string, prompt runtime.PromptInputs) (agentcore.MessageList, headlessSession, error) {
	return openHeadlessSessionWithWriter(resumeID, model, providerName, sysPrompt, prompt, false)
}

func openHeadlessWriterSession(resumeID, model, providerName, sysPrompt string, prompt runtime.PromptInputs) (agentcore.MessageList, headlessSession, error) {
	return openHeadlessSessionWithWriter(resumeID, model, providerName, sysPrompt, prompt, true)
}

func openHeadlessSessionWithWriter(resumeID, model, providerName, sysPrompt string, prompt runtime.PromptInputs, lock bool) (agentcore.MessageList, headlessSession, error) {
	store, err := SessionStore()
	if err != nil {
		return nil, headlessSession{}, err
	}
	now := time.Now().UTC()

	if resumeID != "" {
		var writer *session.WriterLock
		if lock {
			writer, err = store.AcquireWriter(resumeID, "Headless")
			if err != nil {
				return nil, headlessSession{}, err
			}
		}
		h, entries, err := store.LoadEntriesStreaming(resumeID)
		if err != nil {
			writer.Release()
			return nil, headlessSession{}, err
		}
		curLeaf := session.LatestLeaf(entries)
		msgs := session.ContextMessages(session.PathToLeaf(entries, curLeaf))
		// The stored prompt's guide and environment are recomputed from this
		// binary; the session's own user-authored inputs are carried over. The
		// header keeps its original SystemPrompt (it records what the session was
		// created with); the run uses the rebuilt one.
		h.SystemPrompt = cli.ResumeSystemPrompt(h, prompt)
		return msgs, headlessSession{store: store, writer: writer, header: h, curLeaf: curLeaf, persisted: len(msgs), model: model, provider: providerName}, nil
	}

	header := session.SessionHeader{
		ID:           session.NewID(now),
		CreatedAt:    now,
		UpdatedAt:    now,
		Model:        model,
		Provider:     providerName,
		SystemPrompt: sysPrompt,
		// Record the user-authored inputs separately so a later resume can rebuild
		// the rest of the prompt from the binary of the day.
		BaseInstruction:    prompt.Base,
		AppendInstructions: prompt.Appends,
		Cwd:                headlessCwd(),
	}
	var writer *session.WriterLock
	if lock {
		writer, err = store.AcquireWriter(header.ID, "Headless")
		if err != nil {
			return nil, headlessSession{}, err
		}
	}
	return nil, headlessSession{store: store, writer: writer, header: header, curLeaf: "", persisted: 0, model: model, provider: providerName}, nil
}

func (hs *headlessSession) close() {
	if hs != nil && hs.writer != nil {
		hs.writer.Release()
		hs.writer = nil
	}
}

// headlessCwd returns the absolute working directory the run executes in, used
// to attribute the session to a project (SessionHeader.Cwd → project id) so a
// later /dream pass can distill this session under the right project scope. An
// unresolvable cwd yields "" (the session stays unattributed) rather than
// aborting the run.
func headlessCwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return ""
	}
	return wd
}

// persist appends the messages produced during the run — everything in
// agentCtx.Messages past what was already on disk — as a branch descending from
// the resumed leaf, matching how the REPL grows a session tree (AppendBranch).
// It is a no-op when the run produced nothing new. Errors are returned for the
// caller to surface; the run's output has already been emitted regardless.
func (hs *headlessSession) persist(agentCtx *agentcore.AgentContext) error {
	leaf, err := cli.PersistTail(hs.store, hs.liveHeader(), hs.curLeaf, hs.persisted, agentCtx.Messages)
	if err != nil {
		return err
	}
	hs.curLeaf = leaf
	hs.persisted = len(agentCtx.Messages)
	return nil
}

func (hs *headlessSession) persistCompaction(before agentcore.MessageList, summary agentcore.CompactionMessage) error {
	leaf, err := cli.PersistCompactionTail(hs.store, hs.liveHeader(), hs.curLeaf, hs.persisted, before, summary)
	if err != nil {
		return err
	}
	hs.curLeaf = leaf
	hs.persisted = summary.KeptCount + 1
	return nil
}

func (hs *headlessSession) liveHeader() session.SessionHeader {
	h := hs.header
	h.Model = hs.model
	h.Provider = hs.provider
	return h
}
