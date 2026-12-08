# Aglog Desktop — Native Application Specification

**Version:** 1.0 (draft)
**Status:** Proposed — supersedes the embedded web inspector (`aglog ui`) from the aglog implementation plan
**First target platform:** macOS 26 (SwiftUI, Liquid Glass, Apple HIG)
**Purpose of this document:** a platform-neutral contract so that multiple native implementations (macOS now; Windows/Linux later) behave consistently. The **information architecture, the Desktop API, interaction set, and state behaviors are normative**; the visual language is platform-native and is **not** portable (Liquid Glass is Apple's design language — other platforms MUST use their own).

Requirements use RFC 2119 keywords (MUST / SHOULD / MAY).

---

## 1. Scope & goals

The Aglog desktop application is the human-facing inspector for the agent activity knowledge graph maintained by the `aglog` CLI in TerminusDB (see the aglog implementation plan). It replaces the previously planned embedded web inspector with a native app per platform.

**It does:**
- Browse the graph: nodes (Actor, Project, Session, Activity, Knowledge, Concept, Artifact, Repository), edges, and time windows.
- Browse a project's timeline (sessions, chronological activities, knowledge) and export it as a workstream markdown document.
- Surface the deterministic curation report (`aglog review`) as structured, actionable findings, and apply graph edges (link/unlink-level writes) with confirmation.
- Search across activities and knowledge.
- Report connection state and recover gracefully when the server is not running.

**It does not (v1):**
- Write activities/knowledge (that stays with agents via the CLI; the app is read-mostly curation),
- Talk to TerminusDB directly,
- Edit the schema,
- Authenticate against remote servers beyond an optional bearer token,
- Multiple simultaneous servers.

## 2. System context

```
┌──────────────┐  REST   ┌────────────┐  REST   ┌───────────┐
│ Native app   │ ───────▶│ aglog      │ ───────▶│ TerminusDB│
│ (macOS first)│  /api/  │ serve      │  /api/  │  (Docker, │
└──────────────┘   v1    │ (Go bin)   │ document│ localhost)│
                          └────────────┘         └───────────┘
```

- `aglog serve` (renamed from the planned `aglog ui`; all HTML/web assets dropped) is the **single source of truth** for graph shaping, filtering, review analysis, and link semantics. Native clients MUST NOT re-implement graph logic; they consume the versioned JSON API defined here. This is what keeps multiple implementations consistent (DRY across platforms).
- The app is a **client**: it discovers or is configured with the `aglog serve` base URL (default `http://127.0.0.1:8787`) and must function with only this spec and a running server.

## 3. Desktop API v1 (normative)

### 3.1 Conventions

- Base URL: scheme+host+port of the server; all endpoints under `/api/v1/`.
- Transport: HTTP/1.1 on `127.0.0.1` by default. JSON bodies, UTF-8, `Content-Type: application/json` for all endpoints except `/workstream` (`text/markdown; charset=utf-8`).
- **Auth:** none by default. Server flag `--token <secret>` MAY require `Authorization: Bearer <token>`; clients MUST send it when configured and MUST surface 401 as a configuration error.
- **Versioning:** breaking changes bump the path to `/api/v2/`. `v1` responses are stable per this spec. Servers add fields only additively; clients MUST ignore unknown fields.
- **Errors:** non-2xx responses carry a JSON body:

```json
{ "error": { "code": "not_found", "message": "Project/p1 not found" } }
```

  Codes: `bad_request`, `unauthorized`, `not_found`, `predicate_not_allowed`, `server_error`. Clients MUST render `message` verbatim in error states.
- **Envelope scope:** the JSON error envelope applies to responses from matched `/api/v1/` endpoints. Unmatched paths and unsupported methods return the Go `net/http` ServeMux defaults (plain-text 404/405); clients MUST NOT rely on those bodies.
- **Body cap:** request bodies are capped at 1 MiB; larger bodies fail with 400 `bad_request`.

- **No CORS:** native clients don't need it; the server MUST NOT add CORS headers (no web clients are supported anymore).

### 3.2 Endpoints

All timestamps are RFC 3339 UTC (`2026-11-30T14:22:33Z`). Document ids are aglog ids (`Concept/cert-manager`). Document field names are exactly the aglog schema property names (`kind`, `summary`, `at`, `session`, `mentions`, `produced`, `related_to`, `part_of`, `statement`, `detail`, `discovered_in`, `about`, `supersedes`, `label`, `locator`, `properties`, `references`, `path`, `name`, `description`, `status`, `started_at`, `ended_at`, `cwd`, `actor`, `actors`, `actor_type`, `project`, `remote`, `repository`, `repositories`, `co_mention`, `names`, `valid_from`, `valid_to`, `identities`, `handle`, `context`, `operated_by`, `model`, `provider`, `parent`, `outcome`, `commit`). Required Set-valued fields are always written as arrays (possibly empty); the `actors` set is never empty (every activity is attributed at write time). Read-back note: TerminusDB does not persist an empty Set, so a document read may omit such a property entirely (see §3.3 `knowledge.json`).

**Explicit CLI `--at` timestamps (normative):** input is strict RFC3339 — numeric offsets convert to UTC, lowercase `t`/`z` are accepted and normalized to uppercase, and fractional seconds truncate to whole seconds. Malformed or out-of-range offsets (hours >23, minutes >59) and comma fractional separators are rejected. For seeded `log`/`know`, `--at` is a **creation-time assertion**: replay is first-write-wins and never rewrites the stored `at` (including artifacts first created by a seeded `log`). `log --at` never restamps a pre-existing artifact. `artifact add --at` is the explicit upsert exception: it replaces `Artifact.at`, while omission preserves it.

**Parameter defaults (normative):**

| Endpoint | Parameter | Omitted / empty | Notes |
|---|---|---|---|
| `GET /graph` | `days` | `0` = all time | `N>0` limits Activity/Knowledge recency |
| `GET /graph` | `project` | all projects | restricts to the project's sessions/activities/knowledge |
| `GET /doc` | `id` | — | required; missing → 400 `bad_request` |
| `GET /projects` | — | — | no parameters |
| `GET /knowledge` | `project` | all projects | restricts to knowledge discovered in the project's sessions |
| `GET /knowledge` | `concept` | all concepts | `about` must contain the concept |
| `GET /knowledge` | `actor` | all actors | `discovered_in` activity's `actors` must contain the actor |
| `GET /knowledge` | `days` | `0` = all time | `N>0` limits Knowledge recency by `at` |
| `GET /knowledge` | `q` | all knowledge | case-insensitive literal substring over `statement`/`detail` |
| `GET /timeline` | `project` | — | required; missing → 400 `bad_request` |
| `GET /timeline` | `days` | `0` = all | |
| `GET /workstream` | `project` | — | required; missing → 400 `bad_request` |
| `GET /workstream` | `days` | `0` = all | |
| `GET /review` | `days` | **`7`** | same default as the CLI's `aglog review`; explicit values (including `0`) are honored as written |
| `GET /cluster` | `k` | **`5`** | non-integer or <1 → default; >100 clamps to 100; the effective `k` is echoed in the response |
| `GET /revisions` | `limit` | **`50`** | non-integer or <1 → default; >500 clamps to 500 (the `k` precedent) |
| `GET /graph`, `GET /timeline`, `GET /doc`, `GET /workstream`, `GET /projects`, `GET /knowledge`, `GET /review` | `ref` | head | optional commit id pinning every read in that response to that commit; unknown → 404 `not_found` (see *Revision pinning* below) |
| `GET /cluster` | `ref` | — | not supported (live-only): present → 400 `bad_request` |
| `POST /link` | body fields | — | `subject`, `predicate`, `object` required (missing → 400 `bad_request`); `author` optional, defaults server-side |

Non-integer and negative `days` values are treated as `0`.

**Revision pinning (`ref`, added M2.12):** the document-backed read endpoints — `/graph`, `/timeline`, `/doc`, `/workstream`, `/projects`, `/knowledge`, `/review` — accept an optional `ref=<commit-id>` pinning every read in that response to the named commit; omitted (or empty) = head, with no behavior change. Valid ids are the commit ids `/revisions` lists (`/meta`'s `revision` is head). An unknown ref answers 404 `not_found` — never a silently degraded head read. Ref-pinned reads are strictly read-only (e.g. `/review` skips its reference-query pin at a ref; the staleness cutoff stays wall-clock — it is an analysis parameter, not data). **`/cluster` is live-only** — the vector index has no historical state — so it rejects `ref` loudly with 400 `bad_request` rather than answering from head. Implementation note (not wire contract): TerminusDB's document API silently ignores a `?ref=` query parameter; versioned reads use the commit-addressed path form `local/commit/<id>` for both document and WOQL reads (verified against the reference 12.1.0-rc3).

#### `GET /api/v1/meta`
Server status ping. Cheap; safe to poll (≥ 5 s intervals).
```json
{ "product": "aglog", "version": "0.1.0", "api": 1, "database": "admin/agentlog", "up": true,
  "revision": "jv82jh49k9p2bcszx3ycikmzh42elg8" }
```
- **`revision`** (added M2.12): the head TerminusDB commit id — the change signal for revision-aware live updates. Clients compare revisions across polls and refetch the active view on change. Empty string when the log is unreadable or the database has no commits yet (`up: false` in the same payload already carries the outage). One `?count=1` log call per request (~0.06–0.25 s measured against the reference rc3; constant in history depth — no cache warranted at the ≥ 5 s poll cadence).

#### `GET /api/v1/graph?days=N&project=<Project/...>`
Node-link graph. `days=0` (default) = all time; `N>0` limits Activity/Knowledge nodes to items with `at` within N days. `project` restricts to that project's sessions and their activities/knowledge. Node order and link order are unspecified; clients must not depend on them.
```json
{
  "nodes": [ { "id": "Activity/0198…", "type": "Activity", "label": "fix: patched parser" },
             { "id": "Concept/sacct", "type": "Concept", "label": "sacct" },
             { "id": "Actor/hermes", "type": "Actor", "label": "hermes",
               "identities": [ { "handle": "glm", "context": "model" } ],
               "operated_by": "Actor/jamie" } ],
  "links": [ { "source": "Activity/0198…", "target": "Concept/sacct", "rel": "mentions" },
             { "source": "Actor/hermes", "target": "Actor/jamie", "rel": "operated_by" } ]
}
```
- `node.type` ∈ {`Actor`, `Project`, `Session`, `Activity`, `Knowledge`, `Concept`, `Artifact`, `Repository`} (normative set).
- **Artifact node payload (migration 007, normative):** an Artifact node's `label` is `Artifact.label` when non-empty, falling back to `Artifact.locator` (both truncated to the graph's 44-character node-label bound). Artifact nodes also project the namespaced type discriminator as `kind` (`kind,omitempty`); nodes with no `kind` omit the field entirely, so non-Artifact node shapes and artifacts without a kind stay byte-identical.
- `link.rel` ∈ {`actor`, `project`, `session`, `part_of`, `mentions`, `produced`, `related_to`, `discovered_in`, `about`, `supersedes`, `repository`, `repositories`, `parent`, `actors`, `co_mention`, `operated_by`, `references`} (normative set — 17 rels).
- Edge direction = triple direction: source is the subject, target the object.
- **Actor node payload (migration 006, normative):** Actor nodes carry two optional fields the client inspector renders. `identities` materializes the actor's identity handles — an array of `{handle, context?}` (the handle plus the development context it belongs to: GitHub login, local username, PennKey, model name, …); `identities` is omitted entirely (never `null` or `[]`) on identity-less actors, and `context` is omitted on context-less handles. `operated_by` is the tenancy edge — the human actor whose context an agent runs in — emitted as a node field AND as the 16th `link.rel` `operated_by` (Actor→Actor); omitted when unset. Identity entries are NOT nodes (they never appear in `node.type`); an actor whose `identities` reference has no materialized entry document is skipped for that entry (the `/projects` unmaterialized-ref rule).
- **Actor identity & tenancy (migration 006, normative):** `name` is the display label; `identities` is the **resolution surface** — each actor may be known by more than one handle depending on the development context, and a write declaring ANY known handle attaches to the SAME actor node (one node per person). The CLI resolves declarations in order: exact `Actor/<id>` → owner-qualified `owner/agent` → tenant-less slug → identity handles (case-insensitive; a handle owned by two distinct actors is an ambiguity error listing both, before any write). Agent ids encode tenancy: an owned agent mints `Actor/<owner-slug>/<agent-slug>` (derived from the owner NODE, never the declared handle) with `operated_by` → the human owner — "agent X of user A" and "agent X of user B" are DIFFERENT nodes, and re-declaration upserts onto the same one. Ids minted before migration 006 (e.g. the dogfood `Actor/hermes`) keep their legacy shape — tenancy is carried by the `operated_by` edge, never by re-minting; adoption is an explicit operator move (`AGLOG_ADOPT_OWNER` at migrate time or `aglog actor adopt --owner <human>`), attaching `operated_by` to every tenant-less agent actor in one idempotent transaction.
- **Artifact envelope & object-graph closure (migration 007, normative):** `Artifact` is the generic external-object envelope (AWS EC2/IAM/accounts/AMIs, future domains) — one class, no inheritance. `Artifact.path` is renamed **`locator`** (required string; `ArtifactID = sha256(locator)[:16]`, so ARNs are stable ids); optional `label` (display name) and `properties` (arbitrary `sys:JSON` — queryable server-side with WOQL `dot`, not projected into the graph wire shape); `kind` remains the namespaced type discriminator. Object edges: `Artifact.references` (Set) and `Artifact.part_of` (single). `Activity.references` and `Knowledge.references` (Sets of Artifact) are the inbound "what this is about" edges, distinct from `produced`/`about`; the CLI writes them with `aglog log --references <id,...>` and `aglog know --references <id,...>` (each id is validated to exist and be an Artifact before any write). The 17th `link.rel` `references` renders Activity→Artifact, Knowledge→Artifact and Artifact→Artifact; the existing `part_of` rel now also renders Artifact→Artifact containment. Project-scoped `/graph` includes Artifact-typed objects directly linked from in-scope activities/knowledge (produced/references; `mentions`/`about` are Concept-valued and feed the Concept branch, not the artifact closure) **plus the transitive closure** over `references|part_of` from those seeds: a referenced EC2 instance arrives with its AMI, role, account and the role's policy. Closure is **unbounded** (no artificial hop limit) and cycle-safe; it is a **reachability rule, not ownership** — an object linked into two projects appears in both, while an object no in-scope node reaches stays excluded. **Closure evaluation (normative):** the server resolves the closure with a constant-round-trip probe, not a WOQL `Path`/`PathPlus` walk (which enumerates simple paths and is exponential on dense/cyclic object graphs): (1) one WOQL query returns the directly-in-scope seed ids, constrained to `Artifact` type (`mentions`/`about` are Concept-valued and feed Concept scope, not the artifact closure), (2) one query returns every `Artifact`→`Artifact` `references|part_of` edge (both endpoints type-constrained), and (3) the main graph query filters artifacts with a `Member` over the sorted id set. Between (2) and (3) the client builds the adjacency map and runs an unbounded, cycle-safe BFS from the seeds, so no server round trips are needed per frontier. Query count is therefore constant: seed + edges + main = 3 WOQL requests regardless of graph diameter or artifact count. **Snapshot consistency:** all three queries run at one commit — an explicit `ref` when supplied, otherwise the head commit resolved once at the start of the read — so concurrent writes cannot mix commits. **Tradeoff:** the edge snapshot transfers O(E) rows (all artifact edges in the database, not only the scoped project's) in exchange for constant round trips; on the `:6364` reference instance a 100-artifact chain resolves in ~0.11 s with 3 queries (versus ~1.05 s / 102 queries for the prior frontier fixpoint), a 51-artifact/201-edge cyclic graph in ~0.07 s and a 101-artifact/391-edge DAG in ~0.12 s, versus >30 s client timeouts with `PathPlus`. Repository scope uses the same resolved closure, so no artifact→repository link dangles. All-Projects remains unscoped and `days` still limits only Activity/Knowledge nodes (untyped nodes are not windowed). `/link` whitelist gains `references` (Set) and `part_of` (single; now also Artifact→Artifact).
- **Co-mention edge rule (Project↔Project, migration 004):** when one write — an Activity's `mentions` or a Knowledge's `about` — references 2+ EXISTING projects (a mention label whose slug equals a `Project/<slug>` id), the pairwise `co_mention` links exist between those projects: one link per unordered pair, canonical direction (the lexicographically smaller project id is the source). The pair edge is unique (Set upsert semantics — repeated co-mentions never duplicate it) and derived at write time; `aglog backfill-comentions` re-derives historical and project-created-later windows. Clients SHOULD render `co_mention` links as undirected affinity between projects (the canonical direction is a storage detail, not a flow direction).
- **Deviation-edge rule (activity attribution):** every Activity carries an `actors` set, but activity→actor links render ONLY for actors that deviate from the session's primary actor (`session.actor`). An activity attributed solely to its session primary emits NO `actors` link; clients MUST NOT treat the absence of an `actors` link as "unattributed" (the activity document's `actors` field is the ground truth).
- **Project scope (`project` set, normative):** `project` selects one project's linked subgraph. The scoped Project is the only `Project` node. Sessions are those whose `project` is the scoped id; Activities are those whose `session` is in scope; Knowledge is that whose `discovered_in` activity is in scope. Context nodes follow **link-scoped visibility**: a Concept appears iff an in-scope Activity/Knowledge links to it (`mentions`/`about`); an Artifact appears iff it is directly linked from an in-scope Activity/Knowledge (`produced`/`references`) or reachable through the unbounded `references|part_of` object closure; a Repository appears iff the scoped Project's `repositories`, an in-scope Session's `repository`, or an in-scope Artifact's `repository` references it; an Actor appears iff it is an in-scope Session's `actor`, a target of an in-scope Activity's `actors` set, or a direct `operated_by` owner of one of those actors; `IdentityEntry` documents are read only to materialize those actors' `identities`. **No dangling links:** every emitted link has both endpoints in `nodes`. Consequently the scoped Project's `co_mention` edges to other projects and cross-project typed links (`supersedes`, `parent`, `part_of`, `related_to`) whose targets are out of scope are suppressed. All-Projects (`project` omitted/empty) is unchanged: every node and every link between existing nodes.
- **Days-window tolerance:** the `days` window applies per-document (Activity/Knowledge by `at`); a payload MAY contain knowledge whose `discovered_in` activity falls outside the window (`/timeline`), and clients MUST tolerate it (skip the dangling callout; no error). Graph links themselves never dangle: an edge is emitted only when both endpoints are in the node set, so a target outside the window/scope is suppressed, not serialized.

#### `GET /api/v1/doc?id=<id>`
One raw document (any type) as a JSON object, or 404. Raw means aglog-schema field names, verbatim.

#### `GET /api/v1/projects`
```json
[
  {
    "id": "Project/xdmod",
    "name": "xdmod",
    "names": [
      {
        "name": "XDMoD Usage Portal",
        "valid_from": "2026-11-01T09:00:00Z",
        "valid_to": "2026-11-20T09:00:00Z"
      }
    ]
  }
]
```
Sorted by name; the only ordering guarantee in the API.

**Project identity (migration 005, normative):** a project node's id is its creation-time canonical slug (`Project/<slug>`), minted once and never re-derived; `name` is the live display label. `names` is the materialized identity history — one entry per **past** name with its validity interval (`valid_from` when that name became current, `valid_to` when it stopped; history entries carry closed intervals, the current name never appears in `names`). The write path resolves declared project names onto existing nodes by slug, then by current name, then by these historical aliases — so a renamed-away or merged-away name attaches new sessions and events to the surviving node instead of minting a fork. `names` is always an array (never null); a project without history carries `names: []`.

#### `GET /api/v1/knowledge?project=<Project/...>&concept=<Concept/...>&actor=<Actor/...>&days=N&q=<text>`
The **All-Projects knowledge read**: every Knowledge document in the database, or the server-filtered subset. With no parameters it returns every knowledge document (including knowledge with no `discovered_in`). All filters are optional and are **pushed into one WOQL pattern query** — the server does not post-filter in Go, so non-matching documents never leave the database.
```json
[
  {
    "@id": "Knowledge/k2",
    "@type": "Knowledge",
    "statement": "sacct Elapsed counts wall-clock seconds",
    "at": "2026-11-29T11:30:00Z",
    "discovered_in": "Activity/a2",
    "about": ["Concept/sacct"],
    "supersedes": "Knowledge/k1",
    "project": "Project/xdmod",
    "actors": ["Actor/hermes"]
  }
]
```
- **Element shape:** the complete raw Knowledge document (all aglog-schema fields, verbatim) plus two derived keys. `project` is the `discovered_in` → Activity → `session` → `project` id as a string — `""` when the chain is absent or the session has no project. `actors` is the `discovered_in` Activity's `actors` set as a sorted array — `[]` when there is no activity or the set is empty. The derived context lets clients filter/jump without extra fetches.
- **`project`** keeps knowledge whose `discovered_in` Activity's session has that project. **`concept`** keeps knowledge whose `about` set contains that concept. **`actor`** keeps knowledge whose `discovered_in` Activity's `actors` set contains that actor (the activity-level attribution, not the session primary). Only the `project` and `actor` filters require the `discovered_in` chain; `concept` tests `about` only, so knowledge without `discovered_in` can still match a concept filter.
- **`days`** keeps knowledge with `at` at or after the cutoff (`0`/omitted = all time; non-integer and negative values coerce to `0`, the shared days rule). **`q`** is a case-insensitive literal substring over `statement` OR `detail`; empty/omitted = no text filter. It is implemented with the engine's native **WOQL `Regexp` (PCRE)** predicate (`(?i)` + the escaped literal), server-side in the same query. `q` MUST NOT contain NUL or other ASCII control characters: such a request is rejected with 400 `bad_request` before it reaches the engine. **Limitation (normative):** this engine exposes no indexed substring/`contains` predicate for these fields, so `q` is a native regex scan of candidate documents, not an index-backed full-text search; there is no relevance ranking (the ordering guarantee below is the only order). Clients MUST send `q` rather than re-implementing text filtering.
- **Ordering (normative):** newest-first — `at` descending by the parsed RFC 3339 instant (fractional seconds compare chronologically, so `12:00:00.500Z` sorts after `12:00:00Z`), ties broken by `@id` ascending. Identical database state produces byte-identical serialization. No matches is a 200 with `[]` (never `null`).
- **`ref`** pins the read to a commit exactly as the other revision-aware endpoints (unknown → 404 `not_found`).

#### `GET /api/v1/timeline?project=<Project/...>&days=N`
Structured workstream data for the timeline view. Same collection semantics as `/workstream` below. `days=0` = all.
```json
{ "project":  { … raw Project doc … },
  "sessions":  [ … raw Session docs, sorted by started_at asc … ],
  "activities":[ … raw Activity docs, sorted by at asc … ],
  "knowledge": [ … raw Knowledge docs whose discovered_in is in the activity set, sorted by at asc … ] }
```

#### `GET /api/v1/workstream?project=<Project/...>&days=N`
The same data rendered as the canonical **markdown workstream export** (`text/markdown`). This exact rendering is produced server-side so every client's export is byte-identical; clients save it to file, they do not generate their own markdown.

#### `GET /api/v1/review?days=N`
The deterministic curation report as structured findings (same computation as the CLI's `aglog review` markdown).
```json
{
  "generated_at": "2026-11-30T15:00:00Z",
  "window_days": 7,
  "counts": { "projects": 3, "sessions": 12, "activities": 87, "knowledge": 21, "concepts": 34 },
  "findings": [
    { "kind": "orphan_concept", "subject": "Concept/ocp-ingress", "label": "ocp-ingress",
      "hint": "Never mentioned by any activity or knowledge", "suggested_predicate": "mentions",
      "suggested_object": "Concept/ocp-ingress", "severity": "info" },
    { "kind": "knowledge_without_concepts", "subject": "Knowledge/0198…", "label": "groups claim is a string",
      "hint": "Link to one or more concepts", "suggested_predicate": "about",
      "suggested_object": null, "severity": "info" },
    { "kind": "activity_without_mentions", "subject": "Activity/0197…", "label": "verify: ran tests",
      "hint": "Backfill mentions", "suggested_predicate": "mentions",
      "suggested_object": null, "severity": "info" },
    { "kind": "stale_project", "subject": "Project/rev-cfg", "label": "rev-cfg",
      "hint": "No session in the last 7 days", "suggested_predicate": null,
      "suggested_object": null, "severity": "info" }
  ]
}
```
`kind` ∈ {`orphan_concept`, `knowledge_without_concepts`, `activity_without_mentions`, `activity_without_outcome`, `stale_project`} (normative). `suggested_predicate`/`suggested_object` are pre-fill values for the apply dialog; `null` when the server cannot pre-fill. `severity` is currently always `info`; reserved for future triage.

#### `GET /api/v1/cluster?k=N`
Deterministic semantic clustering over the vector index — the server side of the client's "Semantic" grouping mode. For every embedded node (Activity, Knowledge, Concept and Project — the schema classes carrying an `@metadata.embedding` template; migration 003 widened the coverage from Activity/Knowledge), the server queries the index for the node's k nearest neighbors in the same embedding space the search machinery uses, builds an undirected kNN graph, and clusters are its connected components.
```json
{
  "assignments": { "Activity/0198…": "C1", "Concept/sacct": "C7" },
  "k": 5,
  "generated_at": "2026-11-30T15:00:00Z",
  "counts": { "nodes": 14, "clusters": 10 }
}
```
- **Determinism (normative):** neighbors rank by vector distance with ties broken by node id (ascending); cluster ids are `C1, C2, …` with clusters ordered by their smallest member id; `assignments` serializes sorted by node id. Identical database state produces byte-identical assignments (fixture regeneration is byte-stable).
- `assignments` covers EVERY `/graph` node id (the universe the client groups). Embedded nodes cluster semantically; every node without an embedding — the other four types (Actor, Session, Artifact, Repository), plus embedded docs not yet in the index — forms its own singleton cluster.
- **Embedding coverage (migration 003, normative):** the embedded classes and their template texts are part of the contract — Activity (`summary` + `detail`), Knowledge (`statement` + `detail`), Concept (`label` + `description`) and Project (`name` + `description`): real prose only. The remaining four types deliberately carry NO embedding template: their embeddable text is names, locators and session identifiers that embed to near-arbitrary vectors carrying no semantic signal, and those vectors also degrade the PCA basis of the client's 3D projection (the accepted coverage analysis). `IdentityEntry` (migration 006) joins the thin set for the same reason — a handle and its context are identifier-shaped identity data, not prose. Widening the coverage is a new schema migration plus a spec amendment here — implementations MUST NOT embed the thin types ad hoc. Servers seed the coverage through `aglog migrate` (migration 003); existing documents are re-embedded by the schema commit itself through the ordinary indexing path, so a database that predates the migration converges without a manual reindex (documents committed while an embedding endpoint was down are indexed on the first search or the next index trigger — the engine's documented catch-up).
- `k` (neighbor count) defaults to **5**, echoes its effective value (non-integer or <1 → default; >100 clamps to 100), and bounds the neighbors each node contributes to the graph.
- `counts.nodes` = number of assignments; `counts.clusters` = distinct cluster ids.
- Read-only like every GET. Vector indexing is asynchronous: a recently committed document may cluster singly until the index catches up. On a stack where the vector index is unavailable the endpoint answers 500 `server_error` — clients surface that and disable the mode. **Live-only (M2.12):** the vector index has no historical state, so `ref` is rejected with 400 `bad_request` (see *Revision pinning* above) — clients disable history pinning in Semantic mode.

#### `GET /api/v1/revisions?limit=N`
Recent commits, newest-first — the server side of revision history navigation. `limit` coerces like `k`: missing or non-integer or <1 → **50**; >500 clamps to 500. Bearer-gated like every endpoint.
```json
[ { "id": "jv82jh49k9p2bcszx3ycikmzh42elg8", "timestamp": "2026-12-03T14:22:33Z",
    "author": "aglog", "message": "log activity" } ]
```
- `id` is a valid `ref` for the revision-pinned reads (above); `timestamp` is RFC 3339 UTC.
- Deterministic (normative): newest-first — timestamp descending, stable; same-timestamp commits keep the commit log's own order. Identical database state produces byte-identical serialization.

#### `POST /api/v1/link`
Apply one edge. This is the **only write endpoint**.
Request:
```json
{ "subject": "Activity/0197…", "predicate": "mentions", "object": "Concept/ocp-ingress", "author": "desktop" }
```
Response (200):
```json
{ "result": "linked" }
```
`result` ∈ {`linked`, `already_linked`} (Set predicates dedupe and return `already_linked`). Validation errors use 400 + `predicate_not_allowed` for predicates outside the whitelist, 404 + `not_found` when subject/object do not exist. Predicate whitelist and Set-vs-single semantics are identical to the CLI (`mentions`, `produced`, `related_to`, `about`, `references`, `repositories`, `actors`, `co_mention` are Sets; `part_of`, `supersedes`, `discovered_in`, `project`, `session`, `actor`, `parent`, `repository` are single-valued) — one implementation in Go, used by both. `references` (migration 007) is the Activity/Knowledge/Artifact→Artifact external-object edge; `part_of` was already single-valued for Activity→Activity and now also covers Artifact→Artifact containment. `co_mention` (migration 004) is the Project↔Project provenance edge — derived at write time from co-mentions, and curatable here like every other predicate (curation MAY link either direction; the derivation writes the canonical smaller-id→larger-id direction and never duplicates an existing pair).

### 3.3 Conformance fixtures

The server's test suite MUST emit golden responses for every endpoint into `spec/fixtures/v1/`. Every native implementation MUST decode these fixtures in its own client tests. This is the mechanical consistency check across platforms.

**Fixture inventory (normative):**

| File | Content | Endpoint |
|---|---|---|
| `meta.json` | server status object | `GET /meta` |
| `revisions.json` | recent commits list (synthetic history — `/api/log` is a live server call, so the fixture pins a synthetic commit set rendered through the production builder) | `GET /revisions` |
| `graph.json` | populated graph (every node type and every `link.rel` the fixture data exercises; migration 006 adds the Actor nodes' `identities`/`operated_by` fields and the `operated_by` link) | `GET /graph` |
| `graph-empty.json` | empty database: `"nodes": []`, `"links": []` | `GET /graph` |
| `doc.json` | one raw document, aglog-schema field names verbatim | `GET /doc` |
| `projects.json` | id/name array, sorted by name | `GET /projects` |
| `knowledge.json` | All-Projects knowledge array: full documents + derived `project`/`actors`, newest-first | `GET /knowledge` |
| `timeline.json` | structured workstream data | `GET /timeline` |
| `workstream.md` | canonical markdown export (the one non-JSON golden; compared byte-wise) | `GET /workstream` |
| `review.json` | findings object with `window_days: 7` | `GET /review` |
| `cluster.json` | semantic clustering over the fixture corpus (stubbed vector hits, `k: 2` pinning the deterministic tie-break; the corpus's Concept + Project carry vector stubs too — migration 003's coverage — so the fixture pins them joining subject clusters while the four thin types stay singletons) | `GET /cluster?k=2` |
| `link.json` | `{ "result": "linked" }` | `POST /link` |
| `error-not-found.json` | 404 `not_found` envelope | errors |
| `error-bad-request.json` | 400 `bad_request` envelope | errors |
| `error-unauthorized.json` | 401 `unauthorized` envelope | errors |
| `error-predicate-not-allowed.json` | 400 `predicate_not_allowed` envelope | errors |

Rules: fixtures are generated deterministically (fixed clock, in-memory documents, no live server, no network) and committed with the server; a server change that alters any response shape MUST update the fixtures in the same commit (§8). `knowledge.json` is rendered with **read-back semantics**: an empty Set is not stored by TerminusDB, so the fixture omits it exactly as `ReadDocument` does (a Knowledge written with `about: []` reads back with no `about` key); a live-vs-fixture conformance test seeds the corpus and compares the endpoint response to the golden so this cannot drift. `server_error` has no fixture — it is not deterministically emittable without fault injection; clients exercise it with locally stubbed payloads. JSON fixtures MUST decode with every platform client; `workstream.md` MUST round-trip byte-identically.

---

## 4. Functional requirements (platform-neutral)

Each FR is an acceptance-testable behavior. "Selection" below means the primary object the user has chosen (node, activity, project, finding).

### Navigation & layout
- **FR-1 Sidebar navigation.** The sidebar is **pure view navigation**: **Library** (Graph, Timeline, Knowledge), **Curation** (Review) — dataset (project) selection is a toolbar dropdown (leading position, present on every destination) plus a File-menu Dataset item; "All Projects" resets the filter (one-action-way-back). Selecting a destination switches the content area; selection persists across relaunches. Views with no data for the selected dataset render greyed with a notice affordance (tooltip and click popover) explaining why, and remain navigable to their FR-20 empty states.
- **FR-2 Inspector tiers.** Selecting a node shows its summary in a **Tier-1 anchored popover** at the node (id, type, label, 2–4 key `/doc` fields, degree; edge-aware placement, auto-dismiss on outside interaction; it hosts NO navigation — its single affordance escalates). **Tier-2**, the trailing inspector pane, is the persistent study surface: it shows the full document (per `/doc`) with clickable references — clicking a referenced id selects that node and updates the inspector (drill-down is unbounded); FR-21 telemetry and raw-JSON export live here. **Tier-3**, a pop-out utility panel ("Show Inspector as Panel" — View menu and context paths), mounts the same component over the same selection; opening the panel hides the docked pane (one active study surface), closing it does not auto-redock. **Anchor-divergence rule:** the popover's arrow must never point at a node its content no longer describes — all drill-down lives in Tiers 2/3, and every escalation dismisses the popover. Group-by "Semantic" (per §3.2 `GET /cluster`) exposes a `k` control; a vector-unavailable 500 answers a friendly inline error, the mode is refused, and retry completes the switch.
- **FR-3 Multiple windows.** MAY open additional windows (platform convention). v1 may ship single-window.

### Graph view
- **FR-4 Layout & rendering.** Nodes render as labeled circles/points colored by `node.type` (one color per type, consistent app-wide and across views). Edges render as lines; edge color MAY vary by `rel`. Layout: force-directed, stabilizing to a readable static arrangement, computed client-side (server sends no coordinates). **Group-by** (None / Project / Session / Kind / Semantic) aggregates the payload's nodes client-side into labeled super-nodes (member counts, dominant-type color; double-click explodes members around the super-node without relayout, re-collapse on demand; an exploded group renders a visual boundary — a translucent hull in the group's color plus dashed super-node→member spokes). In grouped views the arrangement is **topology-aware**: super-nodes (and their grouping-key nodes) contract inward, nodes with a direct edge to the grouping category occupy a middle band, and nodes without one the outer region — so category edges run radially rather than crossing the packed interior; placement is seeded-deterministic with organic (irregular) spacing, never an even geometric lattice. **Distribution methods:** grouped layouts support a user-selectable method — Strict Bands (default), Force Only (the raw force layout cover-scaled), or Auto (the edge-crossing-pressure metric evaluated per payload, lower wins, ties to Strict Bands; the chosen method recorded in the grouping_epoch trace); the choice persists across launches. A **Refit Distribution** command (⇧⌘F) re-applies the fill transform at the current zoom and pan without altering the viewport. **Grouping changes never auto-fit:** the aggregated layout is transformed to fill the visible viewport rect at the user's current zoom and pan — the viewport value is untouched; ⌘0 Fit and explicit Recenter remain the only viewport-moving commands (trace-instrumented).
- **FR-5 Interactions.** Pan, zoom (centered on pointer), node drag (repositioning persists only for the session), hover highlight (node + incident edges), click to select (drives FR-2). All graph interactions are reachable through the platform's standard command affordances in addition to direct canvas manipulation: a menu bar (zoom in/out, fit-to-view, recenter, refresh, inspector toggle, with keyboard-shortcut indications) and secondary-click context menus on nodes, group super-nodes, and empty canvas — every menu action drives the same state path as its on-canvas equivalent and disables honestly when unavailable.
- **FR-6 Filters.** A time-window control (All / 7 / 30 / 90 days — matching API `days`) re-queries the API; per-type toggles (show/hide each of the 8 node types) filter client-side over the fetched payload (the Desktop API exposes no type parameter — only `days` and `project` exist, so client-side filtering is the only implementable reading). Filter and grouping state is reachable from the menu bar and context menus, not only the in-view controls.
- **FR-7 Graph search.** Search matches node label/id (case-insensitive substring); matches stay highlighted, non-matches dim. Search scope is the current filtered graph; it does not re-query.

### Timeline view
- **FR-8 Project timeline.** Given a selected project: sessions, then activities in chronological order (kind + summary + time + actor), with the activity's mentions/produced as chips; knowledge callouts inline where `discovered_in` matches an activity.
- **FR-9 Activity cadence chart.** A histogram of activity counts per day over the selected window (client-rendered from `/timeline` data).
- **FR-10 Workstream export.** A command exports the project workstream to a `.md` file via a platform save dialog, using the server's `/workstream` bytes verbatim (filename suggestion: `workstream-<project-slug>.md`).

### Knowledge view
- **FR-11 Knowledge list.** Two scopes share this view. **Per-project** (unchanged): the selected project's knowledge rides the shared `/timeline` payload — no extra fetch — narrowed by the current time window, with `about` concept chips and a `supersedes` indicator; selecting opens the inspector. **All-Projects** (new): `GET /knowledge` returns every project's knowledge newest-first, each row carrying its derived project and actor context. The scope's filter set is project, concept, actor, time window, and text (`q`), plus **hide-superseded**. Project/concept/actor/time/text map one-to-one to `/knowledge` query parameters and are applied natively in WOQL server-side; **hide-superseded** is a view-level toggle over the fetched complete set (it is not a `/knowledge` parameter) that hides entries another entry supersedes — the objects of a `supersedes` edge — leaving the current head of each chain. Rows keep the `about` concept chips and `supersedes` indicator; selecting opens the inspector.
- **FR-12 Full-text search.** Search across Knowledge (statement/detail/about-labels) and Activity (summary/detail) — client-side scoring per the CLI's term-containment model, results grouped by type.

### Curation view
- **FR-13 Findings list.** The Review destination renders `/review` findings grouped by `kind`, each row showing label, hint, and an **Apply** affordance when `suggested_predicate` is non-null.
- **FR-14 Apply a finding.** Apply opens a pre-filled link dialog (subject = finding subject or user-chosen, predicate, object = `suggested_object` or user-chosen via a picker of valid ids). Confirm issues `POST /link`. The result (linked/already_linked) is surfaced; the findings list refreshes.
- **FR-15 Manual link.** From any inspector reference, the user can initiate the link dialog with the current node pre-filled as subject or object.
- **FR-16 No other writes.** v1 has no other mutation affordances. Destructive actions (unwritten: delete, merge, rename) are out of scope.

### Connection & lifecycle
- **FR-17 Connection status.** A status indicator (connected / disconnected) driven by `/meta` polling on reconnect-with-backoff (5 s min interval). All views show a non-blocking banner on disconnect with a **Reconnect** action; the app MUST NOT crash or lose view state.
- **FR-18 Server launch affordance.** When disconnected, offer **Start server**, which launches the `aglog serve` binary as a child process and reconnects. Path is configurable (FR-19); the default resolves `aglog` by probing `~/.local/bin`, `/opt/homebrew/bin`, `/usr/local/bin`, then `PATH` — in that order — because GUI-launched apps do not inherit the shell PATH. MAY be omitted on platforms where process spawning is not idiomatic.
- **FR-19 Settings.** Base URL, optional bearer token, server binary path, and default time window persist in platform-native settings storage.
- **FR-20 Empty states.** Every view has a designed empty state (first-run: "No data yet — agents log with `aglog session start`…" with a copyable example; per-project: "No activity in this window"). **All-Projects mode has no needs-project state:** the Knowledge view's All-Projects scope is meaningful without a selected project, so it MUST NOT render the per-project "choose a project" prompt. Its empty state is the first-run/empty-corpus message when no knowledge exists, or a "no matches" state when the active filters exclude everything.
- **FR-21 Research telemetry access (inspect + export only).** The inspector (FR-2) additionally displays the research/provenance fields for the selected document: Session → `model`, `provider`, `parent` session (clickable); Activity → `outcome`; Artifact → `commit`, `repository` (clickable), `locator`. Every inspector offers export/copy of the raw document JSON (the `/doc` payload). These fields are deliberately NOT rendered in the default Graph, Timeline, or Knowledge list views (v1: default views stay as FR-4…FR-12 specify).

### Non-functional
- **NFR-1 Performance.** With ≤ 2,000 visible nodes: pan/zoom/selection at ≥ 60 fps on 2020-era hardware; initial layout stabilization ≤ 3 s. Larger graphs must remain usable (progressive rendering allowed; block-level labels).
- **NFR-2 Memory.** ≤ 500 MB at 10k-node graph.
- **NFR-3 Privacy.** All traffic stays on localhost by default; the app stores no graph data outside the OS-provided cache/settings.
- **NFR-4 Accessibility.** (a) The graph is not the only path to information: Timeline/Knowledge lists are the accessible equivalents of every graph fact. (b) Graph nodes are exposed to the platform accessibility API with role "button", label = node label + type. (c) Keyboard: full list navigation; graph reachable via arrow keys or list toggle. (d) All interactive elements have accessible labels; contrast ≥ WCAG AA on all text.
- **NFR-5 Localization.** en-US baseline; all user-facing strings externalized (String Catalog / platform equivalent). ISO dates plus platform locale formats where the platform dictates.

---

## 5. UI semantics (normative across implementations)

To stay consistent while looking native per platform:

| Aspect | Normative across platforms | Free per platform |
|---|---|---|
| Information architecture | Sidebar sections & destinations (FR-1), inspector drill-down (FR-2), view set {Graph, Timeline, Knowledge, Review} | Visual style, icons (platform symbol set), sidebar collapse behavior |
| Views & behaviors | FR-4…FR-20 exactly | Animations, transitions, layout metrics |
| Data & ordering | API §3.2 ordering guarantees only | Typography, density |
| Color | Node type colors are app-semantic: 8 distinguishable hues, consistent across views & windows; light/dark variants | Exact hues may follow platform palette conventions |
| Motion | Non-blocking, interruptible; respects platform reduce-motion settings | Easing, duration |
| The Liquid Glass layer | §6 policy (Apple platforms) | Other platforms use their design system's material — never imitate Liquid Glass |

**State matrix (every view MUST implement):** loading (skeleton), empty (FR-20), error (banner + retry), populated. Findings/graph/timeline all reuse this. All-Projects Knowledge reuses it with **no needs-project state** (FR-20).

---

## 6. macOS conformance (first target)

**Stack:** Swift 6, SwiftUI-only (AppKit only via SwiftUI interop where unavoidable), Xcode 26, **macOS 26.0+** deployment target (Liquid Glass requires it). App name **Aglog**; bundle id `edu.upenn.parcc.aglog` (placeholder — decide at implementation).

### 6.1 Liquid Glass policy (from Apple HIG — Materials, and "Adopting Liquid Glass")

Facts this policy is built on (verified against Apple's published guidance):
- Liquid Glass is the dynamic material forming a **distinct functional layer for controls and navigation elements** that floats above the content layer; it adapts to content, settings, and interaction.
- **Two variants:** `.regular` blurs and adjusts luminosity for legibility (used by most system components; for sidebars, alerts, popovers, text-heavy components); `.clear` is highly translucent, for components floating over visually rich backgrounds like photos and video.
- **Don't use Liquid Glass in the content layer**; use sparingly for custom controls; standard system components adopt it automatically; remove custom backgrounds from split views, tab bars, toolbars; the appearance responds to Reduce Transparency, Increase Contrast, and the user's preferred Liquid Glass look.

Therefore the app:
1. **MUST rely on standard components** for the functional layer: `NavigationSplitView` (sidebar), system toolbar, buttons/menus/popovers — these pick up Liquid Glass and the scroll-edge effect automatically on macOS 26. **MUST NOT** draw custom backgrounds behind the sidebar, toolbar, or inspector; **MUST NOT** override window/toolbar materials. The FR-2 popover and pop-out panel use standard presentation (`popover`, `WindowGroup`) so the system supplies the material; the search field is a standard `TextField` in a toolbar item (per §6.2 — `.searchable`'s managed field does not narrow with an inspector). Every affordance — menu bar, context menu, popover, toolbar, canvas — drives the same model path as its on-canvas equivalent (one source of truth).
2. **MUST NOT apply `glassEffect` to content-layer views** — the graph canvas, lists, tables, charts are content. Standard materials and semantic colors only.
3. **MAY** use at most **one** custom glass element: a floating filter/zoom HUD over the graph canvas, styled `.glassEffect(.regular, in: RoundedRectangle(...))` — regular, not clear: the canvas is a typical (not media-rich) background, and `.regular` is the legibility-preserving default. If more than one glass element coexists, wrap them in `GlassEffectContainer` (also the performance-correct form). This is the only sanctioned custom use (HIG: sparingly, most important functional elements).
4. **MUST NOT** use the `.clear` variant anywhere in v1 (no media-rich backgrounds).
5. **MUST** verify legibility under: Dark Mode on/off, Reduce Transparency on, Increase Contrast on, and the system "preferred Liquid Glass" setting (automatic via system components — the test is that nothing custom breaks).
6. **Navigation hierarchy:** HIG's post-Liquid-Glass emphasis on a clear navigation structure maps to: sidebar (FR-1) → destination content → inspector (FR-2) drill-down. No content-level navigation hidden inside the canvas.

### 6.2 App structure (SwiftUI)

```
AglogViewer/ (Xcode project: desktop/macos/)
  AglogApp.swift            @main App; WindowGroup("Aglog"); Settings scene
  AppModel.swift            @Observable: connection state, meta polling, URL/token config
  ApiClient.swift           async/await endpoints; fixture-decoding unit tests (spec/fixtures/v1)
  Views/
    ContentView.swift       NavigationSplitView { Sidebar } content: { destination }
    SidebarView.swift       sections: Projects (from /projects), Library, Curation
    GraphView.swift         Canvas + force layout (ForceLayout.swift, value type, unit-tested)
    TimelineView.swift     Table (at, kind, summary, agent) + session sections
    KnowledgeView.swift     List newest-first, term search
    ReviewView.swift        findings grouped by kind, Apply button → LinkDialog
    InspectorView.swift     .inspector(isPresented:) — document fields, clickable refs
    EmptyErrorStates.swift  reusable state views
    LinkDialog.swift        subject/predicate/object pickers → POST /link
  Support/
    NodeTypeColor.swift     8 asset-catalog colors (light/dark variants)
    MarkdownExport.swift    save /workstream bytes via NSSavePanel (SwiftUI fileExporter)
    ServerLauncher.swift    Process-run `aglog serve` (FR-18), only on user action
  Resources/
    Assets.xcassets         app icon (layered, light/dark/clear/tinted via Icon Composer), colors
    Localizable.xcstrings   en-US catalog
```

- **Charts:** `import Charts` — activity-per-day histogram (FR-9), styled with semantic colors only.
- **Type filter & time window:** toolbar `Menu` + `Picker` (segmented for window). Search: a standard `TextField` in a toolbar item driving the client-side search (FR-7 behavior; `.searchable`'s managed field lays out at window width and does not narrow with an inspector — avoid it where an inspector shares the window).
- **Keyboard:** ⌘F search, ⌘1 Graph, ⌘2 Timeline, ⌘3 Knowledge, ⌘4 Review, ⌘E export workstream, ↑/↓ list selection. Menus: standard app/File/Edit/View/Help — the graph commands (Zoom In ⌘+, Zoom Out ⌘−, Fit to View ⌘0, Recenter ⇧⌘R, Refresh ⌘R, Filter, Group By, Toggle Inspector) live in the View menu per macOS convention; the client MUST NOT duplicate shortcut registration between menus and in-content controls.
- **Graph implementation:** `Canvas` (vector, scales to NFR-1 budgets) or Metal only if profiling demands. Node accessibility via `accessibilityChildren` mapping canvas nodes to hidden list elements (NFR-4b).
- **App icon:** layered design per the Liquid Glass icon guidance (simple, filled, overlapping semi-transparent shapes; system applies reflection/refraction; variants default/dark/clear/tinted; compose in Icon Composer).
- **Typography/colors:** system font and semantic text colors exclusively (`.primary`, `.secondary`, `.tint`); node type colors from the asset catalog with dark variants. Dynamic Type respected in all text except canvas labels (which follow window zoom).

### 6.3 Milestones (implementation order)

| M | Scope | Acceptance |
|---|---|---|
| M1 | ApiClient + fixture tests, AppModel + /meta polling, shell window with sidebar placeholders, Settings | Fixture tests pass; status indicator flips when `aglog serve` starts/stops |
| M2 | Graph view (layout, pan/zoom/drag/select), inspector drill-down, filters, search dimming | FR-4…FR-7, NFR-1 smoke on fixture graph (1k nodes) |
| M3 | Timeline, cadence chart, Knowledge view, full-text search, workstream export | FR-8…FR-12 |
| M4 | Review findings, link dialog + apply, server launch affordance, empty/error states, a11y + Liquid Glass checklists | FR-13…FR-20; §6.4 checklists signed off |

### 6.4 macOS acceptance checklists

**Liquid Glass / appearance:** standard toolbar/sidebar/inspector intact (no custom backgrounds); exactly zero-or-one custom glass elements; correct under Dark Mode, Reduce Transparency, Increase Contrast, preferred-Liquid-Glass setting; no hardcoded colors; scroll edge effect visible on long lists.
**Accessibility:** Accessibility Inspector audit of all views; graph nodes reachable via keyboard and announced (label + type); VoiceOver reads timeline/knowledge equivalently; Full Keyboard Navigation pass.
**Behavior:** every FR-1…FR-20 verified against a live server with fixture data; disconnect/reconnect preserves view state; export bytes identical to CLI `aglog workstream` output (diff).
**Platform:** universal binary (arm64 + x86_64), notarized build pipeline documented (distribution method TBD — see open questions).

### 6.5 macOS code standards

The Go side's engineering standards (plan → "Engineering standards" section) apply in full; Swift-specific conformance:

- **Access control:** domain/model types expose `internal` initializers with `private` fields plus computed properties/methods; views receive values and never reach into model internals. `ApiClient` is defined behind a `protocol AglogServicing` (one async method per §3.2 endpoint); views depend on the protocol, so fixture-driven previews and tests need no server.
- **Concurrency:** Swift 6 language mode; app state in a single `@Observable AppModel`; UI work on the main actor; no data races.
- **TDD:** every `AglogServicing` method decodes `spec/fixtures/v1/*.json` in unit tests (zero network); `ForceLayout` is a pure value type with unit tests before `GraphView` exists; FR behaviors verified per milestone per §6.3.
- **Git:** same Conventional Commits (`feat(mac): …`, `fix(mac): …`), green main, one milestone slice per commit series.

## 7. Future platform conformance (non-normative sketch)

Same API, same FR-1…FR-20, same state matrix; platform design language swaps:
- **Windows 11:** WinUI 3, Fluent 2 (Mica/Acrylic materials, Segoe UI Variable, Community Toolkit graph layout or custom). MUST NOT imitate Liquid Glass.
- **Linux:** GTK 4 + libadwaita (Adwaita styles, accent color scheme), GSK-rendered canvas.
Both MUST consume `spec/fixtures/v1` in client tests and pass the same behavioral FR checklist; §3.3 is the conformance gate.

## 8. Change process

- This spec is versioned; API breaking changes → `/api/v2/` + spec 2.0. Additive fields don't bump.
- Fixture files are part of the spec; server PRs that change response shapes MUST update fixtures and note it.
- A platform implementation claims "Aglog Desktop 1.0 conformant" when: FR-1…FR-20 verified, fixtures pass, §5 matrix honored, and its platform checklist (§6.4-style) is documented in the repo.

**Change log**
- 2026-11-30 (1.0 draft, pre-release): clarification pass — §3.1 error-envelope scope made explicit (matched endpoints only; mux-level 404/405 exempt), §3.2 parameter-defaults table added, §3.2 review example hint aligned with implementation text, §3.3 rewritten as an explicit fixture inventory (adds `graph-empty`, `doc`, `projects`, `workstream.md`, `link`, and the remaining error envelopes; `server_error` excluded as not deterministically emittable). Fixture set corrected pre-release: `discovered_in` edges emit in triple direction per §3.2 (Knowledge is the source). No clients have shipped; no `/api/v2` bump required. All changes additive or clarifying within v1.
- 2026-11-30 (1.0 draft, pre-release): §3.2 days rule extended — negative values are clamped to `0` alongside non-integer values (robustness batch; no shape changes).
- 2026-12-01 (1.0 draft, pre-release): §3.2 — `/api/v1/graph` gains `Repository` as an 8th `node.type`, with new `link.rel`s `repositories` (Project→Repository) and `repository` (Session→Repository, Artifact→Repository); document field enumeration gains `remote`, `repository`, `repositories`. `Repository` nodes are not subject to the `project` filter (like Agent/Concept/Artifact, they are global workspace context). User-approved additive change while no clients have shipped; fixtures `graph.json` and `timeline.json` regenerated in the same commit; no `/api/v2` bump required.
- 2026-12-01 (1.0 draft, pre-release): `/api/v1/link` (and CLI `aglog link`) predicate whitelist widened to cover the full schema edge surface: `repositories` joins the Set predicates; `parent` and `repository` join the single-valued predicates (dogfood-discovered curation gap — post-hoc parent/repository edges were uncuratable). `error-predicate-not-allowed` fixture regenerated with the widened allowed-list message in the same commit; additive, no shape change.
- 2026-12-01 (1.0 draft, pre-release): **pre-client-phase catch-up amendment** (Task 18f's wire-visible changes had skipped the §8 process; user-approved after independent review): review `kind` enumeration gains `activity_without_outcome` (5 kinds); document field enumeration gains `model`, `provider`, `parent`, `outcome`, `commit`; `parent` joins the graph `link.rel` set (13 rels — Session→Session delegation topology renders in the graph view; user-approved); days-window dangling-reference tolerance clause (clients MUST tolerate out-of-window `discovered_in` targets and links with absent endpoints); 1 MiB body cap stated; FR-18 gains GUI-PATH fallback probing; new FR-21 (research telemetry inspectable + raw-JSON exportable in the inspector, deliberately absent from default views — user decision); four stale "7 node types" spots corrected to 8 (§1, FR-6, §5, §6.2). Fixture corpus grows one outcome-less activity (exercising the 5th review kind) and a parent session edge (exercising the 13th rel); fixtures regenerated in the same commit.
- 2026-12-01 (1.0 draft, pre-release): **actor model** (Task 18g, user addition — lab-notebook generalization; nothing published, so wire changes are clean breaks): `node.type` `Agent` → `Actor`; `link.rel` `agent` → `actor` and new `actors` (14 rels); document field enumeration `agent` → `actor` + gains `actors`, `actor_type`; §3.2 gains the deviation-edge rule (activity→actor links render only on deviation from the session primary; `/link` whitelist `agent` → `actor`, `actors` joins the Sets); FR-8 timeline column `agent` → `actor`. Schema: `Actor` class with required `actor_type` (human|agent|automation), `Session.actor` (required), `Activity.actors` Set<Actor> — delivered by the `aglog migrate` framework (native `/api/migration`, migrations 001–002). Fixture corpus gains a human `Actor` and one deviating activity carrying `outcome` (findings unchanged; counts regenerate); `graph.json`, `timeline.json`, `workstream.md`, `review.json` and `error-predicate-not-allowed.json` regenerated in the same commit.
- 2026-12-02 (1.0 draft, pre-release): §3.2 — new read endpoint `GET /api/v1/cluster?k=N` (plan M2.5b, user-approved): server-side semantic clustering over the vector index (kNN graph → connected components) powering the client's "Semantic" grouping mode. Determinism is normative: neighbors rank by distance then node id, clusters order by smallest member id, `assignments` serializes sorted by node id, and the server requests the full candidate set so selection never depends on the search API's own tie ordering. `assignments` covers every `/graph` node; non-embedded nodes cluster singly. `k` defaults to 5, clamps at 100, and echoes its effective value. §3.3 fixture inventory gains `cluster.json` (k=2 over the fixture corpus with stubbed vector hits, per the no-network rule; committed fixtures otherwise byte-unchanged). FR-6 wording corrected: per-type toggles filter client-side over the fetched payload — the API exposes only `days`/`project` (queued pre-client-phase fix; no behavior change). Additive; no `/api/v2` bump required.
- 2026-12-02 (1.0 draft, pre-release): **graph affordance paths** (plan M2.7, user-directed): FR-5 gains the command-affordances clause — menu bar (zoom in/out, fit-to-view, recenter, refresh, inspector toggle, with shortcut indications) and secondary-click context menus on nodes, group super-nodes, and empty canvas, every action driving the same state path as its on-canvas equivalent and disabling honestly when unavailable; FR-6 gains menu/context reachability for filter and grouping state. §6.2 keyboard row corrected: graph commands live in the standard **View menu** per macOS convention (the previous text said a "Graph menu"), with a MUST NOT on duplicating shortcut registration between menus and in-content controls; §6.2 search guidance corrected to a standard toolbar `TextField` (`.searchable`'s managed field lays out at window width and does not narrow with an inspector — the root cause of the shipped overlap bug; user course-corrected the toolbar model to the idiomatic window toolbar with items declared inside the inspected content).
- 2026-12-02 (1.0 draft, pre-release): **inspector tiers + group-by + fill-view** (plan M2.6, user-approved direction: "popup bubbles for quick inspection which can then be made into a persistent inspector or popped out as needed"): FR-2 becomes the three-tier model — Tier-1 anchored summary popover at the node (no navigation inside; single escalation affordance; anchor-divergence rule normative), Tier-2 the docked study pane (unbounded drill-down, FR-21, raw-JSON), Tier-3 the pop-out utility panel sharing the same component and selection (opening the panel hides the dock; closing does not auto-redock); Semantic group-by per §3.2 `/cluster` with a `k` control and friendly 500 handling. FR-4 gains the Group-by clause (None/Project/Session/Kind/Semantic; counted super-nodes; explode/collapse; hull + spokes visual binding) and the **fill-view rule**: grouping changes never auto-fit — the aggregated layout fills the visible viewport rect at the current zoom/pan (user-directed for high-density readability); ⌘0 Fit and explicit Recenter remain the only viewport-moving commands, trace-instrumented. §6.1 gains the popover/panel standard-presentation rule and the one-source-of-truth clause for all affordances.
- 2026-12-02 (1.0 draft, pre-release): **topology-aware grouped arrangement** (user-directed: "with group by project all of the nodes with direct edges to the project form a perimeter at the edge of the canvas and then children of those nodes are inside the perimeter, which makes them overlap with edges unnecessarily… This should be treated more like a cloud of particles"): FR-4's Group-by clause gains the topology-aware arrangement — grouping-key nodes and super-nodes contract inward, direct-edge satellites occupy a middle band, nodes without a direct edge the outer region (category edges run radially, not through the packed interior); placement is seeded-deterministic with organic irregular spacing (never an even geometric lattice). The edge-node crossing metric is a regression gate (calibrated RED→GREEN per grouping mode).
- 2026-12-03 (1.0 draft, pre-release): **M2.11 — dataset/views separation + distribution UX** (user-directed; two amendments): (1) FR-1 restructured — the sidebar is pure view navigation (Library + Curation); dataset (project) selection moves to a leading toolbar dropdown present on every destination plus a File-menu Dataset item; "All Projects" resets; views with no data for the selected dataset render greyed with a notice affordance (tooltip + click popover) explaining why and remain navigable to their FR-20 empty states (user: "we are currently conflating dataset with views of the dataset, which is confusing"). (2) FR-4 gains Distribution methods — Strict Bands (default) / Force Only / Auto (the edge-crossing-pressure metric evaluated per payload, lower wins, ties to Strict Bands; the resolved choice recorded in the grouping_epoch trace; persists across launches) — and the Refit Distribution command (⇧⌘F) re-applying the fill transform at the current zoom/pan without touching the viewport (user: "a selectable distribution method and/or some sort of heuristic to automatically try to choose an optimal display… an option (with shortcut) to refit the distribution to the current zoom level").
- 2026-12-03 (1.0 draft, pre-release): **M2.12 server half — revision-aware reads** (plan Task 21 Step 2f, user-directed: "a mechanism where I can choose a specific revision to look at"): `/meta` gains `revision` — the head TerminusDB commit id, the change signal clients compare across FR-17 polls (one `?count=1` log call per request, ~0.06–0.25 s measured against the reference rc3, constant in history depth — no cache; empty string when the log is unreadable). New read endpoint `GET /api/v1/revisions?limit=N` (recent commits newest-first as id/timestamp/author/message; `limit` coerces like `k` — bad/missing → 50, clamps at 500; deterministic ordering, RFC 3339 UTC timestamps; bearer-gated). The document-backed read endpoints (`/graph`, `/timeline`, `/doc`, `/workstream`, `/projects`, `/review`) gain an optional `ref=<commit-id>` pinning every read in that response to the named commit — default head (no behavior change), unknown ref → 404 `not_found`, pinned reads strictly read-only; verified against live 12.1.0-rc3: the document API's `?ref=` query parameter is silently ignored, the versioned-read capability is the `local/commit/<id>` path form for both document and WOQL reads. `/cluster` documented **live-only** (the vector index has no historical state) and rejecting `ref` loudly with 400 `bad_request`. Fixtures: `meta.json` regains a pinned `revision` (self-consistent with `revisions.json`'s first row); new `revisions.json` (synthetic commit history per the §3.3 no-network rule) — all other fixtures byte-unchanged. Additive; no `/api/v2` bump required. The client half (FR-17 revision polling, update-interval control, the History affordance) follows as a separate change.
- 2026-12-03 (1.0 draft, pre-release): **migration 003 — embedding coverage: Concept + Project** (plan Task 21's analyzed coverage follow-up, user-approved: "let's also kick off work on that migration we discussed to add more embeddings"). §3.2 `/cluster`: the embedded set grows from Activity + Knowledge to **Activity, Knowledge, Concept and Project** — the schema classes carrying `@metadata.embedding` templates (`Concept` label+description, `Project` name+description; real prose only). The four thin types (Actor, Session, Artifact, Repository) **deliberately stay unembedded** — identifier-shaped text embeds to near-arbitrary vectors that carry no semantic signal and also degrade the PCA basis of the client's 3D projection (the accepted coverage analysis; normative — widening requires a new migration + a spec amendment). Universe note corrected: non-embedded singletons are now "the other four types". Delivered through the `aglog migrate` framework (registry-ordered, idempotent; migration 003's schema commit re-embeds pre-existing Concept/Project documents through the ordinary vectorlink path — verified against the stored-vector view before the migration record is written; on vector-stack-less servers the index materializes on first search, the engine's documented catch-up). Fixture `cluster.json` regenerated in the same commit: the corpus's Concept joins the sacct/elapsed cluster and the Project joins the csv-export cluster (10 → 8 clusters); all other fixtures byte-unchanged. Additive (no response shape change); no `/api/v2` bump required. Client note: the Semantic grouping universe change reaches the client through the vendored spec — a vendor bump follows (fixture-count inventory in the client's vendor dir is the client side's concern).
- 2026-12-03 (1.0 draft, pre-release): **migration 004 — co-mention derivation: Project↔Project provenance edges** (user-directed from live GUI testing: "it looks like they are currently no edges between projects… we should fix that. All of the projects so far are related."). Cross-project relatedness previously lived only in shared neighbors (an activity reaching a project through its session, a concept it mentions) — never as a direct project edge. New 15th `link.rel` **`co_mention`** (normative; §3.2 rel set + field enumeration + the `/link` whitelist amended): when ONE write — an Activity's `mentions` or a Knowledge's `about` — references 2+ EXISTING projects (a mention label whose slug equals a `Project/<slug>` id, the `Concept/<slug>` ↔ `Project/<slug>` join), the pairwise `co_mention` edges are derived at WRITE TIME, in the same command as the mention fan-out (one WOQL AddTriple commit immediately after the event's commit — the document-array POST cannot mutate already-existing documents). Cardinality follows the existing link model: `co_mention` is a Set, the store dedupes Set edges, so the pair edge EXISTS ONCE per unordered pair (upsert semantics; repeated co-mentions accumulate nothing), stored canonically smaller-id→larger-id; curation via `/link` may link either direction and the derivation never duplicates an existing pair in either direction. No derivation for 0 or 1 project; no transitive closure (A–B and B–C do not make A–C). Schema: `Project.co_mention Set<Project>` delivered by migration 004 (`CreateClassProperty`, the migration-002 shape; state-checked, so it skips cleanly where 003's canonical class-doc PUT already carried it). Historical co-mentions — and mentions of projects created only later, the window write-time derivation cannot close — are re-derived by the new idempotent CLI command `aglog backfill-comentions [--dry-run]` (a data step deliberately NOT inside the one-shot append-only migration: it must re-run as projects appear; second run = no-op, no commit; refuses with the migrate-004 instruction on schemas that lack the property). Fixtures: `error-predicate-not-allowed.json` regenerated with the widened allowed-list message (the §8 2026-12-01 precedent); all other fixtures byte-unchanged — the corpus carries no co-mention edge, so `graph.json` is byte-stable. Additive; no `/api/v2` bump required.
- 2026-12-07 (1.0 draft, pre-release): **migration 005 — project names history + `project merge`/`project rename`: identity as data** (the project-structure strategy, user-approved: "sounds good, make it so"). Projects gain a names-history set: `Project.names Set<NameEntry>` where `NameEntry` is `{name (required), valid_from?, valid_to?}` (UuidV7-keyed, no embedding — identifier-shaped history data, not prose) — deliberately the SAME SHAPE as the planned Actor identity set (the general mechanism: graph objects carry identity history as data). Convention (normative): the CURRENT name stays the `name` property (the display label); `names` carries only PAST names with CLOSED intervals (`valid_to` always set) — the current name never appears in `names`. The aliases ARE the identity record — the commit log stays the provenance ledger (merges/renames land as ordinary commits with author + message; no log-stitching). §3.2 `/projects` materializes the history: every entry gains `names: [{name, valid_from, valid_to}]` (always an array; `[]` for a history-less project — the Set hygiene rule), and the document field enumeration gains `names`, `valid_from`, `valid_to`. Two new operator commands own the mutations (the graph has no amend/delete surface): `aglog project rename --project <slug> --name <new-name>` moves the LABEL (the id NEVER changes — the slug is the identity) and records the closed label in `names` in the SAME commit (a rename to the current name is a no-op, no commit); `aglog project merge --from <slug> --into <slug> [--dry-run]` absorbs one project into another in ONE atomic WOQL transaction — re-homes every session (`Session.project`), re-homes other projects' `co_mention` edges pointing at the absorbed node, unions the Set properties (`repositories`, `names` — no loss), records the absorbed project's name on the survivor as a closed-interval alias, and deletes the old node; the engine's per-transaction referential integrity is the delete gate (a reference the transaction did not re-home aborts the WHOLE transaction — `deleted_object_still_referenced`, probed live), and `--dry-run` reports the plan (counts per class) writing nothing. Write-path identity normalization (the never-mint-twice rule): `EnsureProject` and the write batch resolve a declared project name onto an existing node by canonical slug id, then by current name, then by names-history alias — the same declared project never mints a second node, and a merged-away or renamed-away name attaches new writes to the SURVIVOR; a name that normalizes to an empty slug is refused. Fixtures: `projects.json` and `timeline.json` regenerated in the same commit (the corpus project carries one history entry); all other fixtures byte-unchanged. Additive; no `/api/v2` bump required.
- 2026-12-07 (1.0 draft, pre-release): **migration 006 — actor identity handles + `operated_by` tenancy** (user-directed 2026-12-03, sequenced ahead of the permissions model). Two extensions: (1) **identity handles** — `Actor.identities Set<IdentityEntry>` where `IdentityEntry` is `{handle (required), context?}` (UuidV7-keyed, no embedding — identifier-shaped data; deliberately WITHOUT `NameEntry`'s `valid_from`/`valid_to`: a handle is a context-labeled alias, not a historical interval — retiring one is a delete edge, not an interval close). `name` stays the display label; `identities` is the **resolution surface** — "each actor may be known by more than one handle depending on the development context", and a write declaring ANY known handle attaches to the SAME actor node (one node per person). (2) **agent tenancy** — `Actor.operated_by Optional<Actor>` pointing at the human whose context an agent runs in ("agent X of user A" ≠ "agent X of user B"); owned agent ids mint owner-qualified `Actor/<owner-slug>/<agent-slug>` (derived from the owner NODE, never the declared handle), so the same-named agent under different owners upserts to DIFFERENT nodes. §3.2: `/graph` Actor nodes gain the materialized `identities` (`{handle, context?}` entries — NOT nodes) and `operated_by` node field + the 16th `link.rel` `operated_by`; document field enumeration gains `identities`, `handle`, `context`, `operated_by`; the resolution order and the ambiguity rule (a handle owned by two distinct actors refuses listing both, before any write) are normative. New operator command `aglog actor identity --actor A --handle H [--context C]` (idempotent — deterministic entry id); `aglog actor adopt --owner <human>` and the `AGLOG_ADOPT_OWNER` env var carry the explicit adoption of pre-tenancy tenant-less agents (the dogfood `Actor/hermes` keeps its legacy id — tenancy rides the edge, never a re-mint; the adoption is idempotent and deferred without the env var). `/link`'s whitelist is deliberately unchanged: tenancy is structural provenance, not curatable. Fixtures: `graph.json` regenerated in the same commit (the corpus actors carry identity entries and the operated_by edge); all other fixtures byte-unchanged. Additive; no `/api/v2` bump required.
- 2026-12-08 (1.0 draft, pre-release): **All-Projects knowledge read with native WOQL-pushed filters** (user-directed: "include the ability to filter the results natively. This should turn into WOQL queries on the backend to efficiently search the DB"). §3.2 gains `GET /api/v1/knowledge` — one WOQL pattern query returning every Knowledge document (no params, including knowledge without `discovered_in`) or the filtered set. Optional `project` (Knowledge→`discovered_in`→Activity→`session`→project), `concept` (`about` contains), `actor` (the `discovered_in` Activity's `actors` contains), `days` (`at >=` the shared cutoff), `q` (case-insensitive literal substring over `statement` OR `detail`) and `ref` are all pushed into the query — never post-filtered in Go. `q` uses the engine's native **WOQL `Regexp` (PCRE)** predicate (`(?i)` + escaped literal); the engine exposes no indexed substring/`contains` predicate, so this is a native regex scan, not index-backed full-text search (documented in §3.2; no relevance ranking). Each response element is the complete raw Knowledge document plus derived `project` (string, `""` when unresolvable) and `actors` (sorted array, `[]`), ordered `at` descending with `@id` ascending tiebreak; no matches is 200 `[]`. FR-11 gains the All-Projects scope and its filter set (project/concept/actor/time/text plus hide-superseded; the first five are server-side `/knowledge` parameters, hide-superseded is a view-level toggle over the returned `supersedes` fields); FR-20 and the state matrix note All-Projects Knowledge has **no needs-project state**. Per-project Knowledge is unchanged (shared `/timeline` payload). Fixtures: `knowledge.json` added to the §3.3 inventory; all other fixtures byte-unchanged. Additive; no `/api/v2` bump required.
- 2026-12-08 (1.0 draft, pre-release): **migration 007 — flexible Artifact envelope: locator/label/sys:JSON properties/references/part_of** (user-directed: "make Artifact the generic external-object envelope for arbitrary items — AWS EC2/IAM/Accounts/AMIs, future domains — no new top-level class, no inheritance"). Native, atomic, state-checked migration: `MoveClassProperty Artifact.path → locator` (required string, instance data preserved — ids are `sha256(locator)[:16]`, so ARNs are stable ids), plus `Artifact.label` (optional string), `Artifact.properties` (optional `sys:JSON`, the engine's arbitrary-JSON property type, queryable with WOQL `dot()`), `Artifact.references` (Set), `Artifact.part_of` (optional single), `Activity.references` and `Knowledge.references` (Sets). Fresh `init` and migrated databases converge on the same schema (the init ≡ migrate-to-head gate); dry-run reports the engine's true instance/schema operation counts and post-schema. CLI: new `aglog artifact add --kind K --locator L [--path alias] [--label L] [--properties <file|->]` — upsert by locator, prints the id, validates the JSON before any write; it deliberately has **no `--project`/`--session`** (project visibility is link-derived, so attach via `aglog log --references`/`--locator` or `aglog link`; no synthetic activities). `aglog log` gains `--references <id,...>` (validated to exist + Artifact type, written to `Activity.references`, included in `SeedActivityID` so distinct reference sets never collide), `--locator` and the `--path` alias for produced external objects. `/link` whitelist gains `references` (Set) and `part_of` (single; now also Artifact→Artifact). §3.2: document field enumeration gains `locator`, `properties`, `references`; `link.rel` set gains `references` (17 rels — `part_of` was already a rel, now with a second subject/object pair); new Artifact-envelope/closure rule. **Scoping closure depth (normative):** direct in-scope Artifact-typed objects (produced + Activity/Knowledge.references; mentions/about are Concept-valued and feed Concept scope) plus the **unbounded, cycle-safe transitive closure** over `references|part_of` from those seeds, evaluated as a constant-round-trip closure (Artifact-typed seed query + one all-artifact-edge snapshot + a local BFS, then a `Member` filter in the main graph query, all pinned to one resolved commit) rather than WOQL `PathPlus` simple-path enumeration; this is a reachability rule, not ownership — cross-linked objects appear in both projects, unreached objects stay excluded; All-Projects and `days` semantics unchanged. FR-21: Artifact `path` → `locator`. Fixture: `error-predicate-not-allowed.json` regenerated for the widened allowed-list; all other fixtures byte-unchanged. Additive; no `/api/v2` bump required.
- 2026-12-08 (1.0 draft, pre-release): **migration-007 review fixes — arbitrary-JSON/number fidelity + honest resume** (independent review of the flexible-artifact PR). `Artifact.properties` accepts any JSON value (object, array, scalar, `null`) on both the CLI and the `aglog_artifact` MCP tool; client reads decode with `UseNumber`, so integers above 2^53 survive read-modify-write, `/doc` output and the compact replay's `DumpDiff` byte-equality gate exactly (previously they were rounded through `float64`). MCP `aglog_log` normalizes `artifacts`/`locator` entries with the CLI's trim/drop-empty semantics before validation and writes. `aglog_artifact` propagates read-back failures instead of returning success with an empty envelope. The `aglog_link` description now correctly identifies `references` as the 17th `link.rel` (`operated_by`, the 16th, is structural/excluded). **Resume honesty:** `aglog migrate 007` refuses to auto-record an already-007 schema with no `MigrationRecord/007`, because the pre-migration locator snapshot is unavailable and preservation cannot be proven; the explicit operator flag `aglog migrate 007 --accept-migrated-state` records only after the checks that remain possible (canonical schema, no legacy `path`, locator presence on every Artifact). CLI docs: `aglog know --references <id,...>` is now in usage and this spec.
- 2026-12-08 (1.0 draft, pre-release): **migration-007 closure performance fix — constant-round-trip edge snapshot + Go BFS replaces `PathPlus` simple-path enumeration** (independent review measured the 51-artifact/201-edge cyclic scope and a 101-artifact/391-edge DAG past the 30 s client timeout). §3.2 closure evaluation is now normative: one Artifact-typed direct-seed query, one all-artifact `references|part_of` edge snapshot (both endpoints type-constrained), a local unbounded/cycle-safe BFS, then a `Member` filter in the main graph query — 3 WOQL requests regardless of diameter; the tradeoff is O(E) edge rows transferred per read. All three queries pin to one commit (explicit `ref`, or head resolved once at the start), so concurrent writes cannot mix commits. Unbounded/cycle-safe reachability, shared-object visibility across projects, repository scope, no-leak behavior and `days` semantics are unchanged and proven node-set equivalent to the legacy `PathPlus` query on cycles, shared objects, repositories, direct-only artifacts, no-leak fixtures, days windows and commit-pinned reads. Measured on the `:6364` reference instance: 100-artifact chain ~0.11 s / 3 queries (prior frontier fixpoint ~1.05 s / 102 queries); 51/201 cyclic ~0.07 s; 101/391 DAG ~0.12 s (both previously timed out at 30 s with `PathPlus`). Additive; no wire change and no `/api/v2` bump required.
- 2026-12-08 (1.0 draft, pre-release): **post-merge edge-case fixes** (no `/api/v2` bump). (1) `/graph` project scope gains **link-scoped visibility**: `Session.repository` targets, `Activity.actors` targets (plus their `IdentityEntry` materialization and `operated_by` owners) join the scoped node set, and BuildGraph now enforces that no emitted link has an endpoint outside `nodes`. The scoped Project's `co_mention` edges to other projects and cross-project `supersedes`/`parent`/`part_of`/`related_to` links whose targets are out of scope are therefore suppressed; All-Projects output is unchanged at `days=0`; with `days>0` the same no-dangling invariant intentionally suppresses links from in-window Activity/Knowledge to out-of-window Activity/Knowledge. The old days-window clause that permitted links with absent endpoints is corrected. (2) `/knowledge`: the filter text is corrected — only `project` and `actor` require the `discovered_in` chain; `concept` tests `about` only. `q` rejects NUL and other ASCII control characters with 400 `bad_request` before WOQL/PCRE. Ordering compares parsed RFC 3339 instants, so fractional seconds sort chronologically (`12:00:00.500Z` before `12:00:00Z` in the newest-first response). `knowledge.json` is regenerated with read-back semantics (empty `about` Set omitted, matching live `ReadDocument`) and a live-vs-fixture conformance test now guards it.

## 9. References

- Apple HIG — Materials (Liquid Glass, standard materials, platform considerations): developer.apple.com/design/human-interface-guidelines/materials
- Apple — Adopting Liquid Glass (visual refresh, navigation, controls, icons): developer.apple.com/documentation/technologyoverviews/adopting-liquid-glass
- Apple SwiftUI — Applying Liquid Glass to custom views; `View.glassEffect(_:in:)`; `GlassEffectContainer`; `Glass` (variants `.regular`, `.clear`): developer.apple.com/documentation/swiftui/
- aglog implementation plan: `.hermes/plans/2026-11-30_104919-agent-activity-graph.md` (schema, CLI, review semantics, workstream rendering)
- TerminusDB document API reference (fields flow through from the aglog schema): terminusdb.com/docs/document-insertion
