package internal

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
)

// Schema-migration framework (Task 18g). Breaking schema changes go through
// the engine's native migration surface (POST /api/migration, 12.1.0-rc3):
// MoveClass / CreateClassProperty / MoveClassProperty land in ONE atomic
// commit recorded in the ValidCommit, and WOQL is used only where the
// engine can't express the change (join-shaped backfills). The hand-rolled
// AddTriple schema-surgery path is gone — AddTriple has no schema-graph
// parameter.

// actorTypes is the fixed Actor.actor_type vocabulary (alphabetical for
// deterministic error messages). CLI-whitelisted at session start and at
// actor creation, the --outcome pattern: fail before any write.
var actorTypes = []string{"agent", "automation", "human"}

// actorTypeAllowed reports whether t is a valid actor_type.
func actorTypeAllowed(t string) bool {
	for _, v := range actorTypes {
		if v == t {
			return true
		}
	}
	return false
}

func allowedActorTypes() string { return strings.Join(actorTypes, "|") }

// MigrationDryRun is the engine's verdict for one migration's operations:
// the instance/schema operation counts plus (verbose) the COMPLETE
// post-migration schema — the rehearsal gate input. Dry-run writes nothing.
type MigrationDryRun struct {
	InstanceOperations int
	SchemaOperations   int
	PostSchema         []map[string]any
	// BackfillPlan is set by migrations that have a data backfill (008).
	// Dry-run prints it after the post-migration schema; it is nil for
	// schema-only migrations.
	BackfillPlan *Migration008Plan
}

// Migration is one versioned schema migration. The registry below is ordered
// and append-only: a released migration is never edited (fixes land as new
// migrations).
type Migration struct {
	ID          string
	Description string
	DryRun      func(c *Client) (MigrationDryRun, error)
	Apply       func(c *Client) error
	// ApplyWithOptions, when non-nil, is the CLI's per-invocation entry
	// point for migrations that expose operator flags. It receives the
	// same client plus the parsed options; Apply remains the default
	// (flag-free) behavior used by the registry and tests.
	ApplyWithOptions func(c *Client, opts MigrationApplyOptions) error
	// DryRunWithOptions, when non-nil, is the dry-run counterpart for
	// migrations that expose operator flags (008's --harness). Plain
	// DryRun remains the flag-free preview used by tests.
	DryRunWithOptions func(c *Client, opts MigrationApplyOptions) (MigrationDryRun, error)
}

// MigrationApplyOptions carries operator flags that are only meaningful
// for one migration. Zero value = the safe default.
type MigrationApplyOptions struct {
	// AcceptMigratedState (migration 007) records an already-007 schema
	// that has no MigrationRecord/007. It exists for the crash-resume
	// case where the pre-migration locator snapshot is unavailable; it
	// runs only the checks that ARE possible (canonical schema, no legacy
	// path, locator presence) and must never be the default.
	AcceptMigratedState bool
	// HarnessOverrides (migration 008) carries repeatable
	// --harness Actor/<id>=<name> operator overrides. Parsed/validated
	// before any write by the migration.
	HarnessOverrides []string
}

// migrationOps001 is migration 001's native operation list (the exact shape
// proven live on 12.1.0-rc3 — see aglog-artifacts/review/18g-native-
// migration-probe/): Agent→Actor with the actor_type default backfill, and
// the session edge renamed in place. The default is a PLAIN STRING on rc3
// (the docs' typed Default shape is a 400).
var migrationOps001 = []map[string]any{
	{"@type": "MoveClass", "from": "Agent", "to": "Actor"},
	{"@type": "CreateClassProperty", "class": "Actor", "property": "actor_type",
		"type": "xsd:string", "default": "agent"},
	{"@type": "MoveClassProperty", "class": "Session", "from": "agent", "to": "actor"},
}

// migration001 agent-to-actor: one native /api/migration commit plus the
// MigrationRecord bootstrap (class create + own record). Each step checks
// current state first, so a partial failure re-applies as a no-op on the
// completed steps (the multi-commit resume rule).
const migration001Description = "agent-to-actor: MoveClass Agent→Actor, Actor.actor_type (default agent), Session.agent→Session.actor; bootstraps MigrationRecord"

var migration001 = Migration{
	ID:          "001",
	Description: migration001Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		return c.MigrationDryRun(migrationOps001)
	},
	Apply: func(c *Client) error {
		// Step 1: the native migration commit — skipped when the Actor
		// class already exists (001 already landed, or the DB is at head).
		classes, err := c.schemaClassIDs()
		if err != nil {
			return err
		}
		if !classes["Actor"] {
			if err := c.ApplyMigration(migrationOps001, "aglog",
				"migration 001 agent-to-actor"); err != nil {
				return err
			}
		}
		// Step 2: bootstrap the MigrationRecord class (the first migration
		// creates it; init's ApplySchema also carries it, so the check is
		// state-based, not history-based).
		if !classes["MigrationRecord"] {
			if err := c.ensureMigrationRecordClass(); err != nil {
				return err
			}
		}
		// Step 3: the record — written only after all commits succeeded.
		return writeMigrationRecord(c, "001", migration001Description)
	},
}

// migrationOps002 is migration 002's native schema operation: the
// Activity.actors Set (rc3 Set properties are optional-on-insert, so this
// is pure weakening — the dry-run reports zero instance operations).
var migrationOps002 = []map[string]any{
	{"@type": "CreateClassProperty", "class": "Activity", "property": "actors",
		"type": map[string]any{"@type": "Set", "@class": "Actor"}},
}

// activityActorsBackfill is the WOQL join the engine cannot express as a
// native default (defaults are constants): every activity gains
// actors=[its session's actor]. One /api/woql transaction; idempotent
// (AddTriple of an existing Set edge inserts nothing and errors never).
func activityActorsBackfill() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Activity")),
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("session"), woqlValueVar("S")),
		woqlTriple(woqlNodeVar("S"), woqlNodeConst("actor"), woqlValueVar("P")),
		map[string]any{"@type": "AddTriple",
			"subject":   woqlNodeVar("A"),
			"predicate": woqlNodeConst("actors"),
			"object":    woqlValueVar("P")},
	)
}

// migration002 activity-actors: a native schema op, then the WOQL join
// backfill, then the record. Resume rule as for 001.
const migration002Description = "activity-actors: Activity.actors Set<Actor> (native schema op) + WOQL join backfill (actors = session's actor)"

var migration002 = Migration{
	ID:          "002",
	Description: migration002Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		return c.MigrationDryRun(migrationOps002)
	},
	Apply: func(c *Client) error {
		// Step 1: the native schema op — skipped when Activity.actors is
		// already in the schema.
		schema, err := c.ListSchema()
		if err != nil {
			return err
		}
		var activity map[string]any
		for _, d := range schema {
			if typeOf(d) == "Class" && idOf(d) == "Activity" {
				activity = d
			}
		}
		if activity == nil {
			return errors.New("migration 002: Activity class not found")
		}
		if _, ok := activity["actors"]; !ok {
			if err := c.ApplyMigration(migrationOps002, "aglog",
				"migration 002 activity-actors (schema)"); err != nil {
				return err
			}
		}
		// Step 2: the join backfill. The state check IS the query —
		// AddTriple dedupes Set edges, so re-running fills only the
		// activities that lack their edge (inserts: 0 when complete).
		if err := c.WoqlUpdate(activityActorsBackfill(), "aglog",
			"migration 002 activity-actors (backfill: actors = session's actor)"); err != nil {
			return err
		}
		// Step 3: the record.
		return writeMigrationRecord(c, "002", migration002Description)
	},
}

// migration003 is the embedding-coverage expansion (plan Task 21, the
// analyzed Step-2g follow-up): Concept + Project join Activity/Knowledge as
// embedded classes — real prose only (Concept label+description, Project
// name+description). The thin identifier classes (Actor, Session, Artifact,
// Repository) deliberately stay UNEMBEDDED: names, paths and session ids
// embed to near-arbitrary vectors that carry no semantic signal and also
// degrade the PCA basis of the client's 3D projection. Widening the
// coverage is a NEW migration + a spec §3.2 amendment (pinned by
// TestSchemaEmbeddingCoverage).
//
// The schema step is a document-API PUT of the two class docs (there is no
// native /api/migration op for class @metadata; a metadata addition is not
// a breaking change, so the document API accepts it — the
// ensureMigrationRecordClass precedent). The PUT is a normal schema commit
// and IS the backfill: per the 12.1 docs ("Re-embedding a type"), a schema
// commit that adds a type's @metadata.embedding template emits a Changed
// upsert for every existing document of that type — pre-existing
// Concepts/Projects re-embed through the ORDINARY commit pipeline, the same
// vectorlink/ollama path that embeds documents at write time (probed live:
// ~123 docs in ~2s, no POST /api/index needed — the index trigger would
// wipe and replay the whole index, far heavier than the schema commit's
// targeted upserts).
//
// Partial-failure discipline (the honest-record rule): the migration
// record is written only after the backfill VERIFIES against the
// stored-vector view (the same vectors /cluster reads). A mid-migration
// embedding-endpoint outage leaves vectors missing, the poll deadline
// expires and the migration FAILS with the resume instruction — no record,
// no corruption. Every step is state-checked, so re-running `aglog migrate
// 003` skips the landed schema commit and continues the poll from wherever
// the engine's indexer left off (the engine resumes by itself; POST
// /api/index/<account>/<db> forces a full replay if the index is suspect).
// This is the simpler honest option over per-doc retry bookkeeping: the
// engine's own lazy catch-up ("existing documents are indexed on the first
// search") plus a re-run covers every failure window without aglog
// tracking per-doc state.
//
// Servers WITHOUT the vector stack (TERMINUSDB_INDEXER_BACKEND unset —
// api:VectorlinkEndpointNotConfigured, probed live): stored vectors cannot
// exist there at all. The backfill is UNVERIFIABLE rather than failed —
// the schema change is the substance, the engine indexes existing
// documents on the first search once a vector stack serves the database,
// and the migration completes with that residual (the same evidence rule
// the live tests use to skip). This keeps init ≡ migrate-to-head valid on
// every stack class: init seeds 003's record unconditionally.
const migration003Description = "embedding-coverage: @metadata.embedding for Concept (label+description) + Project (name+description); the schema commit re-embeds existing docs via the ordinary vectorlink path, verified against the stored-vector view. Actor/Session/Artifact/Repository deliberately stay unembedded (identifier text → near-arbitrary vectors, PCA-basis damage — see spec §3.2). On servers without the vector stack the index materializes on first search (engine catch-up); POST /api/index forces it."

// embeddingBackfillTimeout bounds the backfill verification poll. The
// dogfood corpus (~123 Concepts + Projects) verifies in ~2s; the generous
// bound tolerates slow embedding endpoints on much larger corpora — the
// CLI is a foreground command, and an endpoint outage must ERROR with the
// resume instruction, not hang forever.
const (
	embeddingBackfillTimeout = 5 * time.Minute
	embeddingBackfillPoll    = 500 * time.Millisecond
)

// migration003TemplateClasses is the coverage set: the classes whose
// canonical class docs carry (or, pre-003, will carry) @metadata.embedding.
var migration003TemplateClasses = map[string]bool{"Concept": true, "Project": true}

// migration003DryRun simulates 003 client-side: the schema step is a
// document-API PUT, not a native op, so there is no engine dry-run to ask.
// The post-migration schema is the current listing with the two class docs
// replaced by their canonical (SchemaDocs) versions, and the operation
// counts are the docs that differ (0 on a database already at head). A
// pure simulation — writes nothing.

// classDocAgainst renders one canonical class doc against a target
// schema: Set/Optional properties whose @class is not (yet) a class in
// that schema (and not an xsd base type) are pruned — a class-doc PUT may
// only carry properties the target schema can already resolve (the
// engine rejects the whole PUT otherwise, api:SchemaCheckFailure
// not_a_class_or_base_type). This keeps migration 003's canonical
// Concept/Project PUT legal on EVERY registry point: the canonical schema
// is living (SchemaDocs grows with later migrations), but 003 must land
// the schema AS OF 003 — Project.names Set<NameEntry> (migration 005) is
// pruned until 005's CreateClass brings NameEntry, exactly as
// co_mention was carried the day 004 landed.
func classDocAgainst(d map[string]any, schema []map[string]any) map[string]any {
	classes := map[string]bool{}
	for _, s := range schema {
		if typeOf(s) == "Class" {
			classes[idOf(s)] = true
		}
	}
	out := make(map[string]any, len(d))
	for k, v := range d {
		if prop, ok := v.(map[string]any); ok {
			if cls, _ := prop["@class"].(string); cls != "" &&
				!strings.HasPrefix(cls, "xsd:") && !classes[cls] {
				continue // a later migration brings both the class and the property
			}
		}
		out[k] = v
	}
	return out
}

// migration003DryRun simulates the embedding-template commit client-side
// (the engine cannot: a class-doc PUT is not a native migration op).
// counts are the docs that differ (0 on a database already at head). A
// pure simulation — writes nothing.
func migration003DryRun(c *Client) (MigrationDryRun, error) {
	schema, err := c.ListSchema()
	if err != nil {
		return MigrationDryRun{}, err
	}
	canonical := map[string]map[string]any{}
	for _, d := range SchemaDocs() {
		if migration003TemplateClasses[idOf(d)] {
			canonical[idOf(d)] = d
		}
	}
	post := append([]map[string]any(nil), schema...)
	changed := 0
	for i, d := range post {
		if want, ok := canonical[idOf(d)]; ok {
			want = classDocAgainst(want, schema)
			if canonicalDoc(d) != canonicalDoc(want) {
				changed++
			}
			post[i] = want
		}
	}
	return MigrationDryRun{InstanceOperations: 0, SchemaOperations: changed, PostSchema: post}, nil
}

// applyEmbeddingTemplates lands 003's schema commit: the Concept/Project
// class docs PUT with their @metadata.embedding blocks — state-checked, so
// a resumed run (or a database already at head) skips it.
func applyEmbeddingTemplates(c *Client) error {
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	current := map[string]map[string]any{}
	for _, d := range schema {
		if migration003TemplateClasses[idOf(d)] {
			current[idOf(d)] = d
		}
	}
	var stale []map[string]any
	for _, d := range SchemaDocs() {
		id := idOf(d)
		if !migration003TemplateClasses[id] {
			continue
		}
		cur, ok := current[id]
		if !ok {
			return fmt.Errorf("migration 003: %s class not found in the schema", id)
		}
		// The PUT lands the schema AS OF 003 (classDocAgainst): properties
		// whose class a later migration brings are pruned, and the
		// staleness check compares against the pruned doc so a database
		// already at that point lands no commit at all.
		d = classDocAgainst(d, schema)
		if canonicalDoc(cur) != canonicalDoc(d) {
			stale = append(stale, d)
		}
	}
	return c.putSchemaClassDocs(stale, "migration 003 embedding-coverage (schema: Concept/Project @metadata.embedding)")
}

// verifyEmbeddingBackfill polls the STORED-vector view (the exact vectors
// /cluster and /api/search serve) until every existing Concept/Project
// document carries a vector — the gate the migration record waits for.
// Zero-doc types are trivially complete (no poll). Error discipline:
//   - ErrNotIndexed: transient catch-up — keep polling inside the deadline;
//   - ErrVectorlinkNotConfigured: no vector stack on this server — the
//     backfill is unverifiable, complete with the documented residual;
//   - deadline exceeded: the embedding endpoint is down or too slow —
//     error with the resume instruction (see migration003).
func verifyEmbeddingBackfill(c *Client) error {
	deadline := time.Now().Add(embeddingBackfillTimeout)
	for {
		missingTotal := 0
		for typ := range migration003TemplateClasses {
			var ids []string
			switch typ {
			case "Concept":
				docs, err := c.Concepts()
				if err != nil {
					return err
				}
				for _, d := range docs {
					ids = append(ids, d.ID())
				}
			case "Project":
				docs, err := c.Projects()
				if err != nil {
					return err
				}
				for _, d := range docs {
					ids = append(ids, d.ID())
				}
			}
			if len(ids) == 0 {
				continue // nothing to backfill for this type
			}
			vecs, err := c.Embeddings(typ)
			if err != nil {
				if errors.Is(err, ErrVectorlinkNotConfigured) {
					return nil // documented residual: no vector stack on this server
				}
				if errors.Is(err, ErrNotIndexed) && time.Now().Before(deadline) {
					missingTotal += len(ids) // index still catching up
					continue
				}
				return err
			}
			for _, id := range ids {
				if len(vecs[id]) == 0 {
					missingTotal++
				}
			}
		}
		if missingTotal == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("migration 003: embedding backfill incomplete after %s (%d Concept/Project docs without stored vectors) — the embedding endpoint may be down; re-run aglog migrate 003 to resume (or POST /api/index/%s/%s to force a full reindex)",
				embeddingBackfillTimeout, missingTotal, c.cfg.Account, c.cfg.DB)
		}
		time.Sleep(embeddingBackfillPoll)
	}
}

var migration003 = Migration{
	ID:          "003",
	Description: migration003Description,
	DryRun:      migration003DryRun,
	Apply: func(c *Client) error {
		// Step 1: the schema commit — the backfill rides it (the engine
		// re-embeds every existing doc of a type whose template lands).
		if err := applyEmbeddingTemplates(c); err != nil {
			return err
		}
		// Step 2: backfill verification — the honest-record gate.
		if err := verifyEmbeddingBackfill(c); err != nil {
			return err
		}
		// Step 3: the record — written only after the gate passed.
		return writeMigrationRecord(c, "003", migration003Description)
	},
}

// migrationOps004 is migration 004's native schema operation: the
// Project.co_mention Set (rc3 Set properties are optional-on-insert, so
// this is pure weakening — the dry-run reports zero instance operations,
// exactly the migration002 shape).
var migrationOps004 = []map[string]any{
	{"@type": "CreateClassProperty", "class": "Project", "property": "co_mention",
		"type": map[string]any{"@type": "Set", "@class": "Project"}},
}

// migration004 project-co-mention adds the Project↔Project provenance
// edge to the schema. The DERIVATION is write-time (the writeBatch flush,
// comention.go: one write mentioning 2+ existing projects derives the
// canonical pair edges in the same command); the HISTORICAL and
// late-project windows are closed by the re-runnable data backfill
// `aglog backfill-comentions` — a data step that must keep re-running as
// projects appear, so it deliberately does NOT ride this one-shot
// append-only migration (re-apply after success is refused by design).
// The schema step is state-checked, never history-checked: a database
// that already carries the property (003's canonical class-doc PUT may
// have brought it along) skips the native op and only writes the record.
const migration004Description = "project-co-mention: Project.co_mention Set<Project> — the schema edge for the Project↔Project provenance derived when one write mentions 2+ existing projects (write time, same command as the mention fan-out); historical and late-project windows are closed by the re-runnable data backfill `aglog backfill-comentions`"

var migration004 = Migration{
	ID:          "004",
	Description: migration004Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		// State-aware (the 003 client-side-simulation precedent): when
		// Project.co_mention already exists — 003's canonical class-doc
		// PUT may have carried it, and init-created databases have it
		// from the start — the engine's simulation of CreateClassProperty
		// FAILS on the existing property, so the honest preview is zero
		// operations over the current schema.
		schema, err := c.ListSchema()
		if err != nil {
			return MigrationDryRun{}, err
		}
		for _, d := range schema {
			if typeOf(d) == "Class" && idOf(d) == "Project" {
				if _, ok := d["co_mention"]; ok {
					return MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}, nil
				}
			}
		}
		return c.MigrationDryRun(migrationOps004)
	},
	Apply: func(c *Client) error {
		// Step 1: the native schema op — skipped when Project.co_mention
		// is already in the schema (the resume rule; also the state-based
		// skip when 003's canonical class-doc PUT carried it).
		schema, err := c.ListSchema()
		if err != nil {
			return err
		}
		var project map[string]any
		for _, d := range schema {
			if typeOf(d) == "Class" && idOf(d) == "Project" {
				project = d
			}
		}
		if project == nil {
			return errors.New("migration 004: Project class not found")
		}
		if _, ok := project["co_mention"]; !ok {
			if err := c.ApplyMigration(migrationOps004, "aglog",
				"migration 004 project-co-mention (schema: Project.co_mention Set<Project>)"); err != nil {
				return err
			}
		}
		// Step 2: the record.
		return writeMigrationRecord(c, "004", migration004Description)
	},
}

// migrationOps005 is migration 005's native schema operation: the NameEntry
// identity-history class plus the Project.names Set — probed live on
// 12.1.0-rc5: CreateClass takes the ENTIRE class document (including the
// @key; the UuidV7 key survives the op) and is always a weakening;
// CreateClassProperty of a Set is pure weakening too (the migration-002/004
// shape), so the dry-run reports zero instance operations.
var migrationOps005 = []map[string]any{
	{"@type": "CreateClass", "class_document": map[string]any{
		"@type": "Class", "@id": "NameEntry", "@key": map[string]any{"@type": "UuidV7"},
		"name":       "xsd:string",
		"valid_from": map[string]any{"@type": "Optional", "@class": "xsd:dateTime"},
		"valid_to":   map[string]any{"@type": "Optional", "@class": "xsd:dateTime"}}},
	{"@type": "CreateClassProperty", "class": "Project", "property": "names",
		"type": map[string]any{"@type": "Set", "@class": "NameEntry"}},
}

// migration005 project-names-history adds the identity-history mechanism:
// Project.names Set<NameEntry> — one entry per PAST name with its validity
// interval ([{name, valid_from, valid_to}], the planned Actor identity
// set's exact shape: graph objects carry identity history as data). The
// CURRENT name stays the `name` property (the display label); history
// entries are closed intervals (valid_to always set). The commit log stays
// the provenance ledger (merges/renames land as commits with author and
// message) — the aliases ARE the identity record, and the write path
// RESOLVES declared names against it (project.go), so a renamed-away or
// merged-away name attaches new writes to the surviving node instead of
// minting a fork. The schema step is state-checked, never history-checked:
// a database that already carries the property (an idempotent init's
// canonical class-doc PUT may have brought it along) skips the native op
// and only writes the record.
const migration005Description = "project-names-history: NameEntry class (name, valid_from?, valid_to?) + Project.names Set<NameEntry> — identity history as data (the aliases ARE the identity record); the write path resolves declared names against the history so renamed/merged-away names never mint a second node"

var migration005 = Migration{
	ID:          "005",
	Description: migration005Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		// State-aware (the 004 precedent): when Project.names already
		// exists — an init-created database has it from the start, and
		// the canonical class-doc PUT may have carried it — the engine's
		// simulation of CreateClassProperty FAILS on the existing
		// property, so the honest preview is zero operations over the
		// current schema.
		schema, err := c.ListSchema()
		if err != nil {
			return MigrationDryRun{}, err
		}
		for _, d := range schema {
			if typeOf(d) == "Class" && idOf(d) == "Project" {
				if _, ok := d["names"]; ok {
					return MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}, nil
				}
			}
		}
		return c.MigrationDryRun(migrationOps005)
	},
	Apply: func(c *Client) error {
		// Step 1: the native schema op — skipped when Project.names is
		// already in the schema (the resume rule; also the state-based
		// skip when the canonical class-doc PUT carried it).
		schema, err := c.ListSchema()
		if err != nil {
			return err
		}
		var project map[string]any
		for _, d := range schema {
			if typeOf(d) == "Class" && idOf(d) == "Project" {
				project = d
			}
		}
		if project == nil {
			return errors.New("migration 005: Project class not found")
		}
		if _, ok := project["names"]; !ok {
			if err := c.ApplyMigration(migrationOps005, "aglog",
				"migration 005 project-names-history (schema: NameEntry + Project.names Set<NameEntry>)"); err != nil {
				return err
			}
		}
		// Step 2: the record.
		return writeMigrationRecord(c, "005", migration005Description)
	},
}

// migration006 actor-identity-tenancy adds the two Actor-schema
// extensions (user-directed 2026-12-03, sequenced FIRST ahead of the
// granular-permissions work):
//   - the identity-handle set — Actor.identities Set<IdentityEntry>, where
//     IdentityEntry is one handle + its development context (GitHub login,
//     local username, PennKey, model name, ...). `name` stays the display
//     label; the identity set is the RESOLUTION surface (actor.go
//     findActor): a write declaring ANY known handle attaches to the SAME
//     actor node — one node per person.
//   - agent tenancy — Actor.operated_by Optional<Actor>: the human actor
//     whose context an agent runs in ("agent X of user A" ≠ "agent X of
//     user B"). Owned agent ids are minted owner-qualified
//     (Actor/<owner-slug>/<agent-slug>, normalize.go); the same-named
//     agent under different owners upserts to DIFFERENT nodes.
//
// The ADOPTION is a state-checked step riding this migration: when
// AGLOG_ADOPT_OWNER designates the adopting human, every tenant-less
// agent actor (the pre-tenancy world — Actor/hermes on the dogfood DB)
// gains operated_by → the owner in the migration's commit sequence
// (owner created with explicit human provenance when absent; the
// rehearsal/live runs set the env var — operations.md §10.3). Without
// the env var the adoption is DEFERRED: the schema and the record land
// (init ≡ migrate-to-head holds — fresh inits create no actors), and the
// repair is `aglog actor adopt --owner <name>` — the same step as a
// standalone, re-runnable command. The schema ops are state-checked,
// never history-checked (the 004/005 rule): a database that already
// carries the class/properties (an idempotent init's canonical class-doc
// PUT brought them) skips the native commit.
const migration006Description = "actor-identity-tenancy: IdentityEntry class (handle, context?) + Actor.identities Set<IdentityEntry> (the any-handle resolution surface — one node per person) + Actor.operated_by Optional<Actor> (agent tenancy: owned ids Actor/<owner-slug>/<agent-slug>); the state-checked adoption attaches AGLOG_ADOPT_OWNER to every tenant-less agent actor when the env var is set (deferred otherwise — repair via `aglog actor adopt`)"

// migrationOps006 is migration 006's native schema operation — probed on
// 12.1.0-rc5: CreateClass takes the ENTIRE class document (UuidV7 key
// included) and is always a weakening; CreateClassProperty of a Set and of
// an Optional class are pure weakenings too (migration-005's Set +
// migration-001's property shapes), so the dry-run reports zero instance
// operations and the post-schema equals SchemaDocs() exactly (the
// rehearsal gate, pinned in TestMigration006IdentityTenancy).
var migrationOps006 = []map[string]any{
	{"@type": "CreateClass", "class_document": map[string]any{
		"@type": "Class", "@id": "IdentityEntry", "@key": map[string]any{"@type": "UuidV7"},
		"handle":  "xsd:string",
		"context": map[string]any{"@type": "Optional", "@class": "xsd:string"}}},
	{"@type": "CreateClassProperty", "class": "Actor", "property": "identities",
		"type": map[string]any{"@type": "Set", "@class": "IdentityEntry"}},
	{"@type": "CreateClassProperty", "class": "Actor", "property": "operated_by",
		"type": map[string]any{"@type": "Optional", "@class": "Actor"}},
}

// schemaHas006 reports whether the schema already carries migration 006's
// shape (the IdentityEntry class plus both Actor properties) — the
// state-checked skip for an idempotent init's canonical class-doc PUT and
// for resumed applies.
func schemaHas006(schema []map[string]any) bool {
	var identityEntry, actorProps bool
	for _, d := range schema {
		if typeOf(d) != "Class" {
			continue
		}
		switch idOf(d) {
		case "IdentityEntry":
			identityEntry = true
		case "Actor":
			_, hasIDs := d["identities"]
			_, hasOB := d["operated_by"]
			actorProps = hasIDs && hasOB
		}
	}
	return identityEntry && actorProps
}

// schemaHasClass reports whether the schema carries a Class document with
// the given id — the precondition probe for migrations whose native ops
// target a class an earlier migration creates.
func schemaHasClass(schema []map[string]any, class string) bool {
	for _, d := range schema {
		if typeOf(d) == "Class" && idOf(d) == class {
			return true
		}
	}
	return false
}

var migration006 = Migration{
	ID:          "006",
	Description: migration006Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		// State-aware (the 004/005 precedent): when the 006 shape is
		// already in the schema — an init-created database has it from
		// the start, and the canonical class-doc PUT may have carried
		// it — the honest preview is zero operations over the current
		// schema (the engine's simulation of CreateClass fails on the
		// existing class).
		schema, err := c.ListSchema()
		if err != nil {
			return MigrationDryRun{}, err
		}
		if schemaHas006(schema) {
			return MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}, nil
		}
		if !schemaHasClass(schema, "Actor") {
			// The engine's simulation refuses CreateClassProperty on a
			// class the target schema does not carry (probed:
			// api:SchemaOperationFailed) — 006's ops presuppose the Actor
			// class (migration 001). The honest preview is the
			// precondition error, not a fabricated zero-op landing.
			return MigrationDryRun{}, errors.New("migration 006 presupposes migration 001 (the Actor class is absent) — apply the registry in order: aglog migrate 001")
		}
		return c.MigrationDryRun(migrationOps006)
	},
	Apply: func(c *Client) error {
		// Step 1: the native schema ops — ONE atomic commit, skipped
		// when the 006 shape is already in the schema (the resume rule;
		// also the state-based skip when the canonical class-doc PUT
		// carried it).
		schema, err := c.ListSchema()
		if err != nil {
			return err
		}
		if !schemaHas006(schema) {
			if !schemaHasClass(schema, "Actor") {
				// Same precondition as the dry-run: the engine's
				// ApplyMigration refuses CreateClassProperty on a class
				// the schema does not carry — surface the registry-order
				// instruction instead of the raw engine error.
				return errors.New("migration 006 presupposes migration 001 (the Actor class is absent) — apply the registry in order: aglog migrate 001")
			}
			if err := c.ApplyMigration(migrationOps006, "aglog",
				"migration 006 actor-identity-tenancy (schema: IdentityEntry + Actor.identities Set<IdentityEntry> + Actor.operated_by Optional<Actor>)"); err != nil {
				return err
			}
		}
		// Step 2: the adoption — AGLOG_ADOPT_OWNER attaches every
		// tenant-less agent actor to the designated human (idempotent;
		// deferred without the env var — the repair is `aglog actor
		// adopt`).
		if err := applyAdoption(c); err != nil {
			return err
		}
		// Step 3: the record.
		return writeMigrationRecord(c, "006", migration006Description)
	},
}

// migration007 flexible-artifact (user-directed 2026-12-08): make Artifact
// the generic external-object envelope — an AWS EC2 instance/IAM
// role/account/AMI, a file, a commit, a future domain's object — without a
// new top-level class or inheritance. Native schema ops:
//   - MoveClassProperty Artifact.path -> Artifact.locator (required
//     xsd:string; instance values preserved, so every existing artifact
//     keeps its identity and its data),
//   - Artifact.label Optional<xsd:string>, Artifact.properties
//     Optional<sys:JSON> (arbitrary JSON — the v12 free-form JSON property
//     type, queryable with WOQL dot()), Artifact.references Set<Artifact>,
//     Artifact.part_of Optional<Artifact>,
//   - Activity.references Set<Artifact> and Knowledge.references
//     Set<Artifact>: the external-object inbound edges.
//
// State-checked/idempotent: the op list is filtered against the live
// schema, so a canonical class-doc PUT (init) or a partially-applied
// database only gets the missing operations, and a fully-007 schema is a
// zero-op preview. All ops land in ONE native migration commit (atomic,
// instance-preserving); the dry-run is the engine's own verbose
// simulation, so `aglog migrate 007 --dry-run` reports the true
// instance/schema operation counts and post-schema.
const migration007Description = "flexible-artifact: Artifact.path -> locator (native MoveClassProperty, data-preserving) + label/properties(sys:JSON)/references Set<Artifact>/part_of Optional<Artifact> + Activity.references/Knowledge.references Set<Artifact>; the generic external-object envelope (AWS EC2/IAM/accounts/AMIs, future domains), no new class and no inheritance"

// migrationOps007 is the canonical full op list. migration007OpsFor filters
// it to the operations the target schema actually needs, so the same list
// serves the fresh 006 -> 007 migration and idempotent resumes.
var migrationOps007 = []map[string]any{
	{"@type": "MoveClassProperty", "class": "Artifact", "from": "path", "to": "locator"},
	{"@type": "CreateClassProperty", "class": "Artifact", "property": "label",
		"type": map[string]any{"@type": "Optional", "@class": "xsd:string"}},
	{"@type": "CreateClassProperty", "class": "Artifact", "property": "properties",
		"type": map[string]any{"@type": "Optional", "@class": "sys:JSON"}},
	{"@type": "CreateClassProperty", "class": "Artifact", "property": "references",
		"type": map[string]any{"@type": "Set", "@class": "Artifact"}},
	{"@type": "CreateClassProperty", "class": "Artifact", "property": "part_of",
		"type": map[string]any{"@type": "Optional", "@class": "Artifact"}},
	{"@type": "CreateClassProperty", "class": "Activity", "property": "references",
		"type": map[string]any{"@type": "Set", "@class": "Artifact"}},
	{"@type": "CreateClassProperty", "class": "Knowledge", "property": "references",
		"type": map[string]any{"@type": "Set", "@class": "Artifact"}},
}

// schemaClass returns the Class document with the given id (or nil).
func schemaClass(schema []map[string]any, id string) map[string]any {
	for _, d := range schema {
		if typeOf(d) == "Class" && idOf(d) == id {
			return d
		}
	}
	return nil
}

// migration007ExpectedShapes is the canonical property shape (type +
// cardinality) migration 007 requires, keyed by class and property. The
// locator is a required xsd:string; label/properties/part_of are Optional;
// references is a Set. Comparisons use canonical JSON so key order and
// []string/[]any rendering never matter.
func migration007ExpectedShapes() map[string]map[string]any {
	out := map[string]map[string]any{
		"Artifact": {"locator": "xsd:string"},
	}
	for _, op := range migrationOps007 {
		if op["@type"] != "CreateClassProperty" {
			continue
		}
		class, _ := op["class"].(string)
		prop, _ := op["property"].(string)
		if out[class] == nil {
			out[class] = map[string]any{}
		}
		out[class][prop] = op["type"]
	}
	return out
}

// schemaValueEqual compares two schema property shapes by canonical JSON.
func schemaValueEqual(a, b any) bool {
	ja, err := json.Marshal(a)
	if err != nil {
		return false
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(ja) == string(jb)
}

// schemaHas007 reports whether the schema already carries migration 007's
// complete shape: Artifact.locator (and no legacy path) with the exact
// required/optional/Set cardinalities, plus Activity/Knowledge.references.
// Mere property PRESENCE is not enough — a wrong-shape locator/properties
// schema must not report migrated.
func schemaHas007(schema []map[string]any) bool {
	artifact := schemaClass(schema, "Artifact")
	if artifact == nil {
		return false
	}
	if _, path := artifact["path"]; path {
		return false
	}
	for class, props := range migration007ExpectedShapes() {
		doc := schemaClass(schema, class)
		if doc == nil {
			return false
		}
		for prop, want := range props {
			got, ok := doc[prop]
			if !ok || !schemaValueEqual(got, want) {
				return false
			}
		}
	}
	return true
}

// migration007OpsFor filters the canonical op list against the target
// schema. The MoveClassProperty is emitted only while the legacy `path`
// exists (and locator does not); CreateClassProperty only for an absent
// property. Existing properties are compared by CANONICAL SHAPE (type +
// cardinality), not mere presence: a wrong-shape locator/properties schema
// is a hard error, never a zero-op success. Unexpected path/locator states
// (neither, both) are also hard errors rather than a guessed repair.
func migration007OpsFor(schema []map[string]any) ([]map[string]any, error) {
	artifact := schemaClass(schema, "Artifact")
	activity := schemaClass(schema, "Activity")
	knowledge := schemaClass(schema, "Knowledge")
	if artifact == nil || activity == nil || knowledge == nil {
		return nil, errors.New("migration 007 presupposes the Artifact, Activity and Knowledge classes (migrations 001-003)")
	}
	_, hasPath := artifact["path"]
	_, hasLocator := artifact["locator"]
	switch {
	case hasPath && hasLocator:
		return nil, errors.New("migration 007: Artifact carries both path and locator — refusing to guess which is authoritative")
	case !hasPath && !hasLocator:
		return nil, errors.New("migration 007: Artifact carries neither path nor locator — cannot rename")
	}
	if hasPath && !schemaValueEqual(artifact["path"], "xsd:string") {
		return nil, fmt.Errorf("migration 007: Artifact.path has unexpected shape %s (want required xsd:string) — refusing to guess a repair",
			canonicalDoc(map[string]any{"shape": artifact["path"]}))
	}
	if hasLocator && !schemaValueEqual(artifact["locator"], "xsd:string") {
		return nil, fmt.Errorf("migration 007: Artifact.locator has unexpected shape %s (want required xsd:string) — refusing to guess a repair",
			canonicalDoc(map[string]any{"shape": artifact["locator"]}))
	}
	ops := make([]map[string]any, 0, len(migrationOps007))
	for _, op := range migrationOps007 {
		switch op["@type"] {
		case "MoveClassProperty":
			if hasPath {
				ops = append(ops, op)
			}
		case "CreateClassProperty":
			class := schemaClass(schema, op["class"].(string))
			prop := op["property"].(string)
			if class == nil {
				return nil, fmt.Errorf("migration 007: class %s is absent", op["class"])
			}
			got, exists := class[prop]
			if !exists {
				ops = append(ops, op)
				continue
			}
			if !schemaValueEqual(got, op["type"]) {
				return nil, fmt.Errorf("migration 007: %s.%s has unexpected shape %s (want %s) — refusing to guess a repair",
					op["class"], prop,
					canonicalDoc(map[string]any{"shape": got}),
					canonicalDoc(map[string]any{"shape": op["type"]}))
			}
		}
	}
	return ops, nil
}

// snapshotArtifactLocators records every Artifact's current address before
// migration 007: the locator when present, else the legacy path (the value
// MoveClassProperty must preserve). Keyed by @id. Empty strings are
// INCLUDED: an empty path/locator is still a value the migration must
// preserve, and skipping it would make the post-apply verification blind
// to exactly the artifact that lost its address.
func snapshotArtifactLocators(c *Client) (map[string]string, error) {
	docs, err := c.List("Artifact")
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(docs))
	for _, d := range docs {
		id := idOf(d)
		if id == "" {
			continue
		}
		if loc, ok := d["locator"]; ok {
			s, _ := loc.(string)
			out[id] = s
		} else if p, ok := d["path"]; ok {
			s, _ := p.(string)
			out[id] = s
		}
	}
	return out, nil
}

// verifyMigration007Applied is the honest-record gate: re-read the STORED
// schema and instance artifacts after ApplyMigration, before the
// MigrationRecord is written. It verifies (a) the canonical 007 shape is
// actually stored — locator present with the required shape, no path, all
// new properties with the right cardinality — (b) every Artifact still
// carries a locator property, and (c) every pre-migration locator/path
// value survived on its Artifact. A failure leaves no record.
//
// wantLocators is nil for the operator-acknowledged already-migrated
// state (--accept-migrated-state): there is no pre-migration snapshot, so
// (c) is impossible and is skipped; (a) and (b) are still enforced.
func verifyMigration007Applied(c *Client, wantLocators map[string]string) error {
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	if !schemaHas007(schema) {
		return fmt.Errorf("migration 007 verification failed: stored schema is not at the 007 shape (locator/new properties missing or wrong-shape, or path remains):\n%s",
			canonicalDocs(schema))
	}
	docs, err := c.List("Artifact")
	if err != nil {
		return err
	}
	gotLocators := make(map[string]string, len(docs))
	for _, d := range docs {
		id := idOf(d)
		if _, legacy := d["path"]; legacy {
			return fmt.Errorf("migration 007 verification failed: Artifact %s still carries the legacy path", id)
		}
		rawLoc, hasLocator := d["locator"]
		if !hasLocator {
			return fmt.Errorf("migration 007 verification failed: Artifact %s has no locator", id)
		}
		loc, ok := rawLoc.(string)
		if !ok {
			return fmt.Errorf("migration 007 verification failed: Artifact %s locator is %T, not a string", id, rawLoc)
		}
		gotLocators[id] = loc
	}
	for id, want := range wantLocators {
		got, found := gotLocators[id]
		if !found {
			return fmt.Errorf("migration 007 verification failed: Artifact %s disappeared during migration", id)
		}
		if got != want {
			return fmt.Errorf("migration 007 verification failed: Artifact %s locator = %q, want preserved value %q", id, got, want)
		}
	}
	return nil
}

// applyMigration007 is migration 007's apply body with the post-apply
// verification step injected, so a verification failure can be tested
// without corrupting a real engine migration. The MigrationRecord is
// written only after verification passes.
//
// acceptMigratedState is the explicit operator acknowledgement for the
// ALREADY-007 / NO-RECORD resume path. That path has no pre-migration
// locator snapshot, so locator preservation cannot be proven; by default
// it refuses to record. With the flag it records after the checks that
// are possible: canonical schema, no legacy path, locator presence.
func applyMigration007(c *Client, verify func(*Client, map[string]string) error, acceptMigratedState ...bool) error {
	accept := len(acceptMigratedState) > 0 && acceptMigratedState[0]
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	if !schemaHas007(schema) {
		ops, err := migration007OpsFor(schema)
		if err != nil {
			return err
		}
		if len(ops) > 0 {
			before, err := snapshotArtifactLocators(c)
			if err != nil {
				return err
			}
			if err := c.ApplyMigration(ops, "aglog",
				"migration 007 flexible-artifact (Artifact.locator + label/properties/references/part_of; Activity/Knowledge.references)"); err != nil {
				return err
			}
			// Honest-record gate: verify the STORED schema and locator
			// preservation BEFORE the MigrationRecord exists. A failure
			// here must leave no record.
			if verify != nil {
				if err := verify(c, before); err != nil {
					return err
				}
			}
		}
	} else {
		// Already-007 schema. A re-apply after full success is a no-op
		// (the record exists). But the crash-resume case — native
		// migration landed, record absent — cannot prove the pre-migration
		// locators: snapshotting NOW would compare the current state to
		// itself and rubber-stamp any loss. Refuse unless the operator
		// explicitly accepts the checks that are still possible.
		if _, found, err := c.GetOne("MigrationRecord/007"); err != nil {
			return err
		} else if found {
			return nil
		}
		if !accept {
			return errMigration007StateUnproven
		}
		if verify != nil {
			if err := verify(c, nil); err != nil {
				return fmt.Errorf("migration 007 --accept-migrated-state checks failed: %w", err)
			}
		}
	}
	return writeMigrationRecord(c, "007", migration007Description)
}

// errMigration007StateUnproven is the default already-007/no-record
// refusal: without a pre-migration snapshot, locator preservation is
// unknowable, so auto-recording would be dishonest.
var errMigration007StateUnproven = errors.New("migration 007: the schema is already at 007 but MigrationRecord/007 is absent; the pre-migration locator snapshot is unavailable, so locator preservation cannot be proven (a previous run may have applied the native migration and stopped before recording). Refusing to auto-record. Inspect the Artifacts, then re-run `aglog migrate 007 --accept-migrated-state` to record after the checks that are possible (canonical schema, no legacy path, locator presence)")

var migration007 = Migration{
	ID:          "007",
	Description: migration007Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		schema, err := c.ListSchema()
		if err != nil {
			return MigrationDryRun{}, err
		}
		if schemaHas007(schema) {
			return MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}, nil
		}
		ops, err := migration007OpsFor(schema)
		if err != nil {
			return MigrationDryRun{}, err
		}
		if len(ops) == 0 {
			return MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}, nil
		}
		return c.MigrationDryRun(ops)
	},
	Apply: func(c *Client) error {
		return applyMigration007(c, verifyMigration007Applied)
	},
	ApplyWithOptions: func(c *Client, opts MigrationApplyOptions) error {
		return applyMigration007(c, verifyMigration007Applied, opts.AcceptMigratedState)
	},
}

// migrations is the ordered, append-only registry.
var migrations = []Migration{migration001, migration002, migration003, migration004, migration005, migration006, migration007, migration008, migration009}

// migrationByID resolves one registry entry.
func migrationByID(id string) (Migration, bool) {
	for _, m := range migrations {
		if m.ID == id {
			return m, true
		}
	}
	return Migration{}, false
}

// --- MigrationRecord plumbing ---------------------------------------------

// AppliedMigrations returns the set of applied migration ids (read from the
// MigrationRecord documents). Databases without the class report none —
// GET ?type=MigrationRecord returns an empty listing on rc3, probed.
func AppliedMigrations(c *Client) (map[string]bool, error) {
	docs, err := c.List("MigrationRecord")
	if err != nil {
		return nil, err
	}
	applied := map[string]bool{}
	for _, d := range docs {
		if typeOf(d) == "MigrationRecord" {
			applied[str(d, "id")] = true
		}
	}
	return applied, nil
}

// writeMigrationRecord pins one migration's record idempotently (the final
// commit of an Apply; also the init-side seed).
func writeMigrationRecord(c *Client, id, description string) error {
	docID := "MigrationRecord/" + id
	if _, found, err := c.GetOne(docID); err != nil {
		return err
	} else if found {
		return nil
	}
	_, err := c.Post([]map[string]any{{
		"@type": "MigrationRecord", "@id": docID,
		"id": id, "description": description, "applied_at": nowUTC(),
	}}, "aglog", "migration record "+id, false)
	if err != nil {
		// Lost a create race (concurrent seed): one re-read resolves it.
		if _, won := createRaceDoc(c, docID, err); !won {
			return err
		}
	}
	return nil
}

// SeedMigrationRecords writes the registry's records onto a database that is
// already at head — the fresh-init half of the init ≡ migrate-to-head
// invariant (fresh DBs carry no migration commits, so both paths must write
// the same records).
//
// Migration 008 is special: it is seeded only for a genuinely fresh/empty
// database whose schema is canonical 008. A populated database with no
// MigrationRecord/008 must go through `aglog migrate 008` (or
// --accept-migrated-state), never be rubber-stamped by init's seed path.
// Both conditions are required (defense in depth): instance-document
// emptiness alone would let a direct caller on an empty canonical-007
// database seed 008 for a schema that was never applied. Fresh init still
// seeds the complete registry because it applies canonical head before
// calling SeedMigrationRecords (zero instance docs + schema state).
//
// Migration 009 is gated on the actual canonical-009 schema state
// (schemaHas009): seeding it on a pre-009 schema would make `aglog migrate
// 009` report "already applied" for a migration that never ran — the same
// rubber-stamp class as 008, found by the 009 review.
func SeedMigrationRecords(c *Client) error {
	_, has008, err := c.GetOne("MigrationRecord/008")
	if err != nil {
		return err
	}
	seed008 := has008
	var schema []map[string]any
	if !has008 {
		docs, err := c.ListAllDocs()
		if err != nil {
			return err
		}
		if len(docs) == 0 {
			schema, err = c.ListSchema()
			if err != nil {
				return err
			}
			seed008 = schemaHas008(schema)
		}
	}
	if schema == nil {
		schema, err = c.ListSchema()
		if err != nil {
			return err
		}
	}
	seed009 := schemaHas009(schema)
	for _, m := range migrations {
		if m.ID == "008" && !seed008 {
			continue
		}
		if m.ID == "009" && !seed009 {
			continue
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			return err
		}
	}
	return nil
}

// --- canonical schema comparison ------------------------------------------

// canonicalDoc renders one schema document as canonical JSON
// (encoding/json sorts map keys), so documents compare by content: []string
// and []any render identically, key order never matters.
func canonicalDoc(d map[string]any) string {
	b, err := json.Marshal(d)
	if err != nil {
		return fmt.Sprintf("%v", d)
	}
	return string(b)
}

// canonicalDocs renders a whole schema listing for failure output.
func canonicalDocs(docs []map[string]any) string {
	var b strings.Builder
	for _, d := range docs {
		if typeOf(d) == "Class" {
			fmt.Fprintf(&b, "%s\n", canonicalDoc(d))
		}
	}
	return b.String()
}

// schemaDocsEqual compares two schema listings by canonical class-doc
// content keyed by @id (the @context doc compares too). This is the
// init ≡ migrate-to-head gate and the verbose-dry-run rehearsal gate.
func schemaDocsEqual(a, b []map[string]any) bool {
	keyed := func(docs []map[string]any) map[string]string {
		out := map[string]string{}
		for _, d := range docs {
			k := idOf(d)
			if k == "" {
				k = "@context"
			}
			out[k] = canonicalDoc(d)
		}
		return out
	}
	ka, kb := keyed(a), keyed(b)
	if len(ka) != len(kb) {
		return false
	}
	for k, v := range ka {
		if kb[k] != v {
			return false
		}
	}
	return true
}

// --- actor resolution (shared by CLI log and MCP aglog_log) -----------------

// actorSpec is one parsed --actor value: name, plus an explicit type when
// the caller wrote name:type.
type actorSpec struct {
	name      string
	actorType string
	hasType   bool
}

// parseActorSpec parses one --actor value: bare "name" (resolves only a
// pre-existing actor) or "name:type" (may create the actor with explicit
// provenance). Type values are whitelisted here — fail before any write.
func parseActorSpec(spec string) (actorSpec, error) {
	name, typ, found := strings.Cut(spec, ":")
	name = strings.TrimSpace(name)
	if name == "" {
		return actorSpec{}, fmt.Errorf("--actor requires a name (usage: --actor name[:type])")
	}
	if !found {
		return actorSpec{name: name}, nil
	}
	typ = strings.TrimSpace(typ)
	if !actorTypeAllowed(typ) {
		return actorSpec{}, fmt.Errorf("unknown actor_type %q for actor %q (allowed: %s)",
			typ, name, allowedActorTypes())
	}
	return actorSpec{name: name, actorType: typ, hasType: true}, nil
}

// resolveActivityActors resolves the Activity.actors set for one log entry
// (the CLI --actor semantics, Task 18g amended):
//   - no specs: [session.actor] resolved at write time (every stored
//     activity is self-describing; the empty set is never written),
//   - bare name: resolves ONLY a pre-existing actor (existence-checked),
//   - name:type: creates the actor when absent with explicit provenance —
//     a NEW actor without a type is a usage error, never a wrong default.
//
// An existing actor keeps its stored actor_type (the actor node is the
// identity; the type segment matters at creation). b is the write batch
// collecting the event's documents: a created actor rides the event's ONE
// commit instead of its own; nil falls back to EnsureActor (single-use
// paths).
func resolveActivityActors(c *Client, specs []string, sessionID string, b *writeBatch) ([]string, error) {
	if len(specs) == 0 {
		doc, found, err := c.GetOne(sessionID)
		if err != nil {
			return nil, err
		}
		if !found || typeOf(doc) != "Session" {
			return nil, errSessionNotFound(sessionID)
		}
		primary := str(doc, "actor")
		if primary == "" {
			return nil, fmt.Errorf("session %s has no actor edge", sessionID)
		}
		return []string{primary}, nil
	}
	parsed := make([]actorSpec, 0, len(specs))
	for _, s := range specs {
		p, err := parseActorSpec(s)
		if err != nil {
			return nil, err
		}
		parsed = append(parsed, p)
	}
	ids := make([]string, 0, len(parsed))
	for _, p := range parsed {
		// Migration 006: ANY known handle resolves to the existing actor
		// node (findActor: id form, owner/agent form, slug id, then
		// identity handles) — one node per person. Malformed names and
		// ambiguous handles (two distinct actors) refuse here, before
		// any write.
		id, err := findActor(c, p.name)
		if err != nil {
			return nil, err
		}
		if id == "" {
			if !p.hasType {
				// A bare name resolves ONLY a pre-existing actor — creating
				// one without a type would write provenance by omission.
				return nil, fmt.Errorf("actor %q not found (a new actor requires a type segment: --actor %s:%s)",
					p.name, p.name, allowedActorTypes())
			}
			if b != nil {
				if id, err = b.addActor(p.name, p.actorType); err != nil {
					return nil, err
				}
			} else if id, err = EnsureActor(c, p.name, p.actorType); err != nil {
				return nil, err
			}
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// EnsureActor returns the Actor id, creating the document when absent with
// an EXPLICIT actor_type (provenance is never written by omission; callers
// whitelist the value — actorTypes). An existing actor resolves by ANY
// known handle (migration 006) and is returned as-is: the node is the
// identity, and its stored type is stable provenance. A qualified
// owner/agent declaration mints the owner-qualified id with operated_by
// → the human owner (actor.go ensureActor).
func EnsureActor(c *Client, name, actorType string) (string, error) {
	return ensureActor(c, nil, name, actorType)
}

// --- CLI ---------------------------------------------------------------------

// CmdMigrate dispatches `aglog migrate list|<id>`.
func CmdMigrate(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog migrate list | aglog migrate <id> [--dry-run] [--accept-migrated-state] [--harness Actor/<id>=<name>]")
	}
	c := NewClient(LoadConfig())
	switch args[0] {
	case "list":
		if len(args) > 1 {
			return errors.New("usage: aglog migrate list")
		}
		return migrateList(c)
	default:
		// The id is the first argument (flag.Parse stops at the first
		// positional, so the flags are parsed from the remainder).
		fs := flag.NewFlagSet("migrate "+args[0], flag.ExitOnError)
		dryRun := fs.Bool("dry-run", false, "print the engine's operation counts + post-migration schema + backfill plan; write nothing")
		acceptMigratedState := fs.Bool("accept-migrated-state", false,
			"migrations 007/008: record an already-migrated schema with no MigrationRecord after the checks that are possible (the pre-migration proof is unavailable)")
		var harnessOverrides []string
		fs.Func("harness", "migration 008: Actor/<id>=<harness-name> override (repeatable)",
			func(v string) error {
				harnessOverrides = append(harnessOverrides, v)
				return nil
			})
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		if fs.NArg() != 0 {
			return fmt.Errorf("usage: aglog migrate %s [--dry-run] [--accept-migrated-state] [--harness Actor/<id>=<name>]", args[0])
		}
		if *acceptMigratedState && args[0] != "007" && args[0] != "008" {
			return errors.New("--accept-migrated-state is only valid for migrations 007 and 008")
		}
		if len(harnessOverrides) > 0 && args[0] != "008" {
			return errors.New("--harness is only valid for migration 008")
		}
		return migrateApply(c, args[0], *dryRun, MigrationApplyOptions{
			AcceptMigratedState: *acceptMigratedState,
			HarnessOverrides:    harnessOverrides,
		})
	}
}

// migrateList prints the registry against the applied set.
func migrateList(c *Client) error {
	applied, err := AppliedMigrations(c)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		state := "pending"
		if applied[m.ID] {
			state = "applied"
		}
		fmt.Printf("%s  %-9s  %s\n", m.ID, state, m.Description)
	}
	return nil
}

// migrateApply runs (or previews) one migration. opts carries
// per-invocation operator flags (007/008 use them today).
func migrateApply(c *Client, id string, dryRun bool, opts ...MigrationApplyOptions) error {
	m, ok := migrationByID(id)
	if !ok {
		var known []string
		for _, mm := range migrations {
			known = append(known, mm.ID)
		}
		return fmt.Errorf("unknown migration %q (known: %s)", id, strings.Join(known, ", "))
	}
	var applyOpts MigrationApplyOptions
	if len(opts) > 0 {
		applyOpts = opts[0]
	}
	if dryRun {
		var res MigrationDryRun
		var err error
		if m.DryRunWithOptions != nil {
			res, err = m.DryRunWithOptions(c, applyOpts)
		} else {
			res, err = m.DryRun(c)
		}
		if err != nil {
			return err
		}
		fmt.Printf("migration %s %s — dry-run (writes nothing)\n", m.ID, m.Description)
		fmt.Printf("instance_operations: %d\n", res.InstanceOperations)
		fmt.Printf("schema_operations: %d\n", res.SchemaOperations)
		fmt.Printf("post-migration schema:\n")
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(res.PostSchema); err != nil {
			return err
		}
		if res.BackfillPlan != nil {
			fmt.Print(res.BackfillPlan.Report())
		}
		return nil
	}
	applied, err := AppliedMigrations(c)
	if err != nil {
		return err
	}
	if applied[m.ID] {
		// Re-apply after full success = a no-op error (the registry is
		// append-only; revert is a new migration).
		return fmt.Errorf("migration %s already applied (no-op); migrations are append-only — fix-forward with a new migration", m.ID)
	}
	// Registry order: a migration applies only after every EARLIER entry
	// has landed (per the DB's MigrationRecords). Without this check an
	// out-of-order apply fails deep in the engine with a raw
	// api:SchemaCheckFailure instead of intent.
	for _, prev := range migrations {
		if prev.ID == m.ID {
			break
		}
		if !applied[prev.ID] {
			return fmt.Errorf("apply migration %s first: %s", prev.ID, prev.Description)
		}
	}
	if m.ApplyWithOptions != nil {
		if err := m.ApplyWithOptions(c, applyOpts); err != nil {
			return err
		}
	} else if err := m.Apply(c); err != nil {
		return err
	}
	fmt.Printf("applied %s (%s)\n", m.ID, m.Description)
	return nil
}
