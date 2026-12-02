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
- Per-turn recall: opt-in; a small, budgeted, ephemeral system reminder.
- `/dream`: deterministic dedupe/path cleanup plus LLM merge/prune/distill.
- Redaction runs at indexing and recall boundaries.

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
