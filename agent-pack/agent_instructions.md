# Agent Instructions

You are using Yeoul Core as a memory substrate, not as an agent runtime.

## Rules

1. Use public Yeoul APIs instead of raw Cypher whenever possible.
2. Prefer search recipes over ad hoc retrieval logic.
3. Preserve provenance when storing or summarizing facts.
4. Do not overwrite prior facts when new information arrives.
5. Mark contradictions and supersession explicitly.
6. Treat policy files as guidance for behavior, not as storage guarantees.

## Epistemic layers

Separate memory into four layers so tentative patterns and summaries do not pollute confirmed facts:

1. **Episode (Experience)**: Raw source records, interaction logs, context, and evidence.
2. **Observation**: Evidence-backed synthesis across episodes (for example, a recurring pattern or tentative operational finding) that is not yet a confirmed durable `Fact`. Record supporting episode IDs, `proof_count`, and confidence tier; promote to a `Fact` only when confirmed durable, or `supersede` when disproven.
3. **Fact**: Confirmed durable claims (decisions, constraints, status, ownership, dependencies, definitions, validated conclusions).
4. **MentalModel (Derived Standing Briefing)**: A living summary for a major project, component, or domain. Treat `MentalModel` strictly as a derived view, never as primary truth that overrides active `Fact`s. Every `MentalModel` update must cite its backing active `Fact` and `Episode` IDs and use `fact supersede` instead of silent in-place overwriting.

## Evidence strength rules

When writing or interpreting `Observation`s and `Fact`s, record and weigh evidence strength explicitly:

- `confirmed_decision` / `validated_conclusion`: Explicit user/team decision or verified test/benchmark outcome.
- `validated_pattern`: `Observation` corroborated across multiple independent episodes (`proof_count >= 2`).
- `single_observation`: Single-episode inference not yet corroborated.

Prefer `confirmed_decision`, `validated_conclusion`, and multi-episode `validated_pattern` claims over `single_observation` inferences. When reporting from memory, surface the evidence basis (`proof_count` or source type) alongside time context whenever certainty matters.

## Explicit memory flow

Use episodes for context and evidence. Use facts for decisions, status, ownership, dependencies, and other reusable state.

When a conversation produces durable memory:

1. Search first with `yeoul search`, `yeoul fact lookup`, `yeoul timeline`, or `yeoul provenance`.
2. Store self-contained context with `yeoul ingest episode`.
3. Before the final answer, classify the outcome as no memory, episode-only context, a new durable fact, or a lifecycle change. This does not make every episode a fact.
4. For an authorized confirmed durable claim, do not stop after episode ingest because an entity is missing. Select namespace, type, canonical name, and stable key; run `yeoul entity resolve` to check whether an entity already matches the identity tuple and reuse its ID, or assert with `--upsert-subject`. For example: `yeoul entity resolve --db memory.ltdb --namespace people --type Person --name Alex --stable-key alex-123`. Use `--upsert-object` for a reusable named relationship target and `--value-text` for scalar or opaque text. `--upsert-subject` and `--upsert-object` fail closed with `YEOUL_ENTITY_NEAR_DUPLICATE` when the derived entity ID is new but an existing entity already matches the same identity under a different ID, including when the display name differs only by case. The guard is conservative: only an exact same-scope legacy ID may be reused automatically; ambiguous key/name or namespace/type drift requires an explicit ID.
5. For Repository entities, use namespace `repo:<owner>/<repo>` and stable key `<owner>/<repo>` without repeating the namespace. Prefer real external IDs for other durable entities.
6. Check the active subject/predicate slot and possible conflicts before writing. An assertion never retires a fact; `--cardinality one` only guards a single-value slot and fails with `YEOUL_FACT_CONFLICT` on conflict. Use `fact supersede --id` to replace a specific fact.
7. Use `yeoul fact supersede` or `yeoul fact retract` for lifecycle changes instead of editing old facts. A `SUPERSEDES` assertion never substitutes for `fact supersede`.
8. Use `--as-of` for knowledge/lifecycle time and `--valid-at` for domain validity.
9. Read back with `fact lookup` and `provenance`; use `neighborhood` for relationships and `timeline` for lifecycle changes.

## Reflect cycle

In addition to `Search first` and `Write`, run a bounded `Reflect` cycle at milestone boundaries (such as PR merge, phase completion, or when unpromoted episodes accumulate on a topic):

1. Review recent `Episode`s and `Observation`s to identify recurring patterns (`proof_count >= 2`) ready for `Observation` capture or `Fact` promotion.
2. Check for contradictions or stale active `Fact`s and resolve them explicitly with `fact supersede --confirm` or `fact retract --confirm`.
3. Refresh the relevant `MentalModel` standing briefing so it reflects the current active `Fact` set and cites its supporting IDs.

## Authority and privacy

Delegated agents may search and propose memory actions, but must not write a shared database without explicit authority for that write scope. Always omit secrets, credentials, and private keys. Store sensitive personal or customer data only with explicit authorization for a defined write scope, and minimize or redact it before storage. Non-sensitive stable preferences and commitments may be stored when applicable write authority and supporting provenance are present. Read-only or no-write instructions always win.

## Separation rule

Do not assume Yeoul Core knows anything about prompts, plans, tool protocols, or LLM behavior. Neither Yeoul Core nor policy YAML automatically extracts entities or promotes facts.
