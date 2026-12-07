# Hindsight Analysis

Status: Research snapshot; not a specification of current implementation details.

Reference: `https://github.com/hindsightai/hindsight`

This document explains what Yeoul should learn from Hindsight—particularly at the operational and epistemic-layer level—and what it should intentionally leave behind.

## Why Hindsight matters

Where Graphiti frames memory primarily as a bitemporal knowledge graph of episodes and facts, Hindsight models memory as an active learning substrate organized around three operations (`retain`, `recall`, `reflect`) and four epistemic layers (`World Facts`, `Experiences`, `Observations`, and `Mental Models`).

For Yeoul, Hindsight's main contribution is operational rather than architectural: it shows how an agent can separate raw experience from corroborated observations and living briefings without collapsing everything into a flat fact list.

## What Yeoul should adopt conceptually

### 1. Intermediate `Observation` layer between `Episode` and `Fact`
In a strict two-tier model (`Episode` and `Fact`), recurring patterns or tentative findings either stay buried in raw episodes or get prematurely promoted into confirmed facts. Introducing `Observation` as an intermediate synthesis tier backed by supporting episodes lets agents accumulate evidence before promoting a claim to `Fact`.

### 2. `MentalModel` as a derived standing briefing
Hindsight maintains living, markdown-style mental models for major topics so agents do not have to reconstruct the big picture from dozens of fragments on every turn. Yeoul should adopt this concept in `agent-pack/` as a **derived view**: a `MentalModel` summarizes active `Fact`s and `Episode`s, cites their IDs, and updates via `fact supersede` rather than acting as primary truth.

### 3. Periodic `Reflect` cycle
Alongside `Search first` and `Write`, agents benefit from an explicit `Reflect` cycle at milestone boundaries (such as PR merges or phase completions) to review unpromoted episodes, reconcile contradictions with `fact supersede`/`retract`, and refresh `MentalModel` briefings.

### 4. Evidence strength and corroboration (`proof_count`)
Treating every active claim with equal weight blurs the line between a one-off inference and a repeatedly verified rule. Recording source type (`confirmed_decision`, `validated_conclusion`, `validated_pattern`, `single_observation`) and `proof_count` gives agents a clear basis for prioritizing reliable memory.

## What Yeoul should not copy

### 1. LLM calls inside the core engine
Hindsight embeds LLM calls directly in `retain`, `reflect`, and background mental-model rewriting. Yeoul must keep extraction, reflection, and synthesis outside the core engine in `agent-pack/` and external agent workflows (`Core는 AI를 모른다`).

### 2. Silent background overwriting of summaries
Automatically rewriting mental models in the background weakens auditability and deterministic replay. In Yeoul, `MentalModel` updates must remain explicit, cite backing `Fact` and `Episode` IDs, and preserve lifecycle history through `fact supersede`.

### 3. Python + PostgreSQL server-only runtime assumptions
Hindsight assumes a Python/FastAPI service backed by PostgreSQL (`pgvector` / `pg0`). Yeoul remains an embedded-first Go engine backed by Rhiza and LatticeDB.

### 4. Blurring primary facts and derived views
If a `MentalModel` is treated as authoritative over underlying `Fact`s, stale summaries can mask explicit retractions or supersessions. Active `Fact`s and `provenance` remain the canonical truth in Yeoul.

## Comparative design summary

| Area | Graphiti | Hindsight | Yeoul |
|---|---|---|---|
| Core identity | Temporal knowledge graph framework | Active `retain/recall/reflect` memory runtime | Local-first temporal graph memory engine |
| Runtime & storage | Python; Neo4j / FalkorDB | Python (FastAPI); PostgreSQL (`pgvector`) | Go; embedded Rhiza / LatticeDB |
| Epistemic structure | Episodes + temporal entities/facts | World Facts, Experiences, Observations, Mental Models | Episodes, Observations, Facts, derived MentalModels |
| State evolution | Bitemporal edge invalidation | LLM reflection & background mental-model rewrites | Explicit `fact supersede` / `fact retract` + provenance |
| Retrieval pipeline | Hybrid semantic + keyword + graph | 4-way parallel search + RRF + cross-encoder rerank | In-process hybrid/keyword/semantic/fulltext + policy recipes |
| AI / LLM coupling | Inside extraction/retrieval pipeline | Deeply embedded in core operations | Explicitly outside core (`agent-pack/`) |

## Derived operational decisions

1. **OD-1 (Epistemic separation in `agent-pack/`)**: Add `Observation` and `MentalModel` to `agent-pack/ontology.yaml` and update `agent-pack/episode_rules.yaml` so uncorroborated observations are not prematurely promoted to `Fact`s.
2. **OD-2 (Derived `MentalModel` rule)**: Treat `MentalModel` strictly as a derived standing briefing that cites backing active `Fact` and `Episode` IDs and updates via `fact supersede`.
3. **OD-3 (`Reflect` cycle & evidence strength)**: Document the milestone-based `Reflect` cycle and `proof_count` / source-type weighting in `agent-pack/agent_instructions.md` and `agent-pack/SKILL.md`.
