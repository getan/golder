# Local memory roadmap

golder keeps a small, local-first memory system: Markdown is the durable
source of truth, SQLite/FTS5 is a rebuildable derived index, and no vector
database or external memory service is required. This document records the
current design, the boundaries we intentionally keep, and the next
implementation phases.

## Current design

- Memory root: `$GOLDER_HOME/memory/` (default `~/.golder/memory/`).
- Canonical files: Markdown, optionally with YAML frontmatter.
- Scopes: `global`, `projects/<sha12>`, `sessions/<id>`, optional `cc`.
- Types: `user`, `feedback`, `project`, `reference`, `checkpoint`, `progress`,
  `notes`, `free`.
- Index: pure-Go SQLite + FTS5 (BM25), lazily reconciled from disk.
- `memory_search`: ranked snippets over the index.
- `memory_core`: lazy list/read of small global and current-project blocks;
  core content is never injected into the system prompt.
- [Selective automatic recall](low-frequency-memory-recall.md): opt in with
  `/memory recall on`. Ordinary prompts and tool-only steps do not search.
  Dependency cues route an eligible input to project/session memory or narrowly
  scoped global preferences; at most one short cited result is injected.
- `/dream`: deterministic dedupe/path cleanup plus LLM merge/prune/distill.
- Redaction runs at indexing and recall boundaries.

## Session compaction and memory

Automatic and manual compaction shrink the **model window**, not the
conversation record. A v4 JSONL session adds a `compaction` message entry to
the active branch. `firstKeptEntryId` and `keptCount` refer to existing
messages; the original entries, IDs and sibling branches stay intact. Writes
still use the store's atomic replace to update the JSONL header and entries
together: this is a logical append, not a byte-level append. The next model
request and resume use the branch's summary plus retained tail; transcript
replay, JSONL export, fork and rewind still have the original entries. If the
marker cannot be written, the live window is not replaced.

This follows the separation in local Codex (`3acad4d3c0`,
`codex-rs/core/src/session/mod.rs` and `rollout_reconstruction.rs`): Codex
persists a `RolloutItem::Compacted` containing `replacement_history` and resumes
from it plus subsequent events. Golder uses a retained-entry reference instead
of copying retained messages, as described in [Pi's compaction docs][pi-compact].

Repeated compactions update the previous summary. Global/project core blocks
remain on-demand; compaction does not reload them and omits raw `memory_core`
and `memory_search` results from the summarization input. When memory is
enabled, `sessions/<id>/checkpoint.md` mirrors the summary for explicit lookup
and diagnostics; it is not required for resume and automatic recall skips it.
`/dream` uses budgeted recent transcript messages, not new compaction markers or
memory lookup results. Compaction itself never writes to global core memory.

Current builds can resume v1–v3 sessions; previously discarded messages cannot
be recovered from their inline summaries. Older binaries do not read v4 files.
Preserving the transcript increases disk usage over time, and the whole-session
read limit still applies to resume. For an on-demand literal phrase search, use
`golder session search <session-id> "phrase"` or the `session_search` tool.
Search streams one JSONL, including sibling branches and pre-compaction entries,
and returns redacted excerpts with entry IDs and line numbers. Older hits can be
paged with `--before-line N` (CLI flags precede the positionals). The agent tool
defaults to the active session and permits a named session in the launch project,
not a cross-project scan. Search covers saved text and tool arguments/results,
not image bytes, and explicitly reports malformed or oversized lines it skipped.

[pi-compact]: https://cdn.jsdelivr.net/npm/open-pi-coding-agent@0.57.2/docs/compaction.md

## Non-goals

- No vector database.
- No required remote embedding or decision model.
- No graph database in the first phases.
- No silent expansion across unrelated projects or sessions.
- No model-edited procedural/system prompt without explicit review.

`jev` remains available for tool-review policy, but is not part of the memory
path. A remote decision model would add latency, credentials, privacy exposure,
and fallback complexity without solving lexical recall.

## Target shape

```text
Markdown source of truth
  global/core/*.md
  global/archive/<type>/*.md
  projects/<id>/core/*.md
  projects/<id>/archive/<type>/*.md
  sessions/<id>/episodes/*.md
        |
        v
local memory controller
  scope / schema / provenance / lifecycle
        |
        v
SQLite derived index
  entries + FTS5 + entities/tags + access statistics
        |
        v
retrieval
  scope filter -> local candidate ranking -> budget -> citations
```

## Phases

### P0: local retrieval foundations

- Default retrieval scope: current `global + project + session`.
- `scope=all` is the only explicit cross-project search.
- Fix CJK candidate recall with bigram/trigram indexing and query generation.
- Add local access/recency/importance signals.
- Add a golden retrieval evaluation set.

### P1: structured memory writes

- Schema-validated frontmatter (`id`, `kind`, `scope`, `source`, timestamps,
  confidence, importance, tags, entities, `supersedes`, sensitivity).
- Dedicated `memory_write` and `memory_forget` tools while retaining Write/Edit
  compatibility through lazy reconcile.
- Small core blocks for user preferences, hard constraints, and current
  project facts, loaded on demand through `memory_core`.

### P2: lifecycle and consolidation

- Validity windows and invalidation instead of deleting history.
- Conflict detection during writes and dream consolidation.
- Background extraction at session end; incremental dream runs in addition to
  the periodic safety pass.
- Memory health: stale, duplicate, orphan, low-confidence and growth reports.

### P3: optional graph and adapters

- Local entity/relation tables for multi-hop queries only when evaluation shows
  value.
- Optional adapters for Mem0, Graphiti or Cognee behind interfaces; Markdown and
  SQLite remain the canonical local store.
- Multi-agent/shared namespaces with explicit ACLs.

## P0 implementation status

- [x] Scope-safe default retrieval for the `memory_search` tool and the
  per-turn reminder.
- [x] CJK bigram/trigram FTS.
- [x] Access/recency/importance ranking.
- [x] Golden retrieval evaluation.

### P1 implementation status

- [x] Lazy `memory_core` list/read tool; core content is not injected into the
  system prompt. Only global and the current project are visible.
- [ ] Dedicated `memory_write` / `memory_forget` tools and richer schema
  validation.

## References

- Letta memory blocks: https://docs.letta.com/guides/agents/memory-blocks
- Graphiti temporal context graphs:
  https://help.getzep.com/graphiti/getting-started/overview
- LangMem memory concepts:
  https://langchain-ai.github.io/langmem/concepts/conceptual_guide/
- Cognee: https://docs.cognee.ai/
- Basic Memory: https://github.com/basicmachines-co/basic-memory
