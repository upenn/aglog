package internal

// SchemaDocs is the canonical agentlog schema: the @context document (the
// store_indices gate for automatic indexing) plus 16 classes — the original
// 12 classes plus migration 008's four UuidV7-keyed shared-telemetry classes
// (Provider, Model, ModelUsage, AgentHarness). Caller-supplied @id is allowed
// on every UuidV7-keyed class (the server mints time-ordered ids when
// omitted); AglogQuery, Repository and MigrationRecord are Lexical-keyed.
// Required Set properties must be present on insert (empty array is legal).
//
// Actor (Task 18g): the Agent class renamed + generalized. Actor.actor_type
// is a PLAIN REQUIRED xsd:string — exactly the property shape the native
// migration (CreateClassProperty with default "agent") produces; the schema
// default itself lives in engine metadata, not the class doc, so a document
// PUT of this doc is the identical schema either way. The CLI always writes
// actor_type explicitly (provenance is never written by omission); the
// schema-level default only covers documents migrated from Agent.
//
// Search (TerminusDB 12.1 vectorlink): the @context carries
// @metadata.terminusdb.options ["store_indices"], and each searchable class
// carries an @metadata.embedding block — a GraphQL query that fetches the
// fields by full IRI ($id is the document's expanded IRI, e.g.
// terminusdb:///data/Knowledge/...) and a Handlebars template that renders
// them into the text that gets embedded. No commas between GraphQL fields
// (the parser rejects them).
//
// Embedding coverage (migration 003): the four PROSE classes embed —
// Activity (summary + detail), Knowledge (statement + detail), Concept
// (label + description) and Project (name + description). The thin
// Thin identifier classes — Actor, Session, Artifact, Repository — deliberately
// carry NO block: their embeddable text is names, locators and session ids
// that embed to near-arbitrary vectors carrying no semantic signal, and
// those vectors also degrade the PCA basis of the client's 3D projection
// (the accepted coverage analysis — plan Task 21, "Embedding coverage
// expansion"). Widening the coverage is a new migration + a spec §3.2
// amendment, never an edit here; TestSchemaEmbeddingCoverage pins this.
func SchemaDocs() []map[string]any {
	opt := func(class string) map[string]any { return map[string]any{"@type": "Optional", "@class": class} }
	set := func(class string) map[string]any { return map[string]any{"@type": "Set", "@class": class} }
	key := map[string]any{"@type": "UuidV7"}
	embedding := func(query, template string) map[string]any {
		return map[string]any{"embedding": map[string]any{"query": query, "template": template}}
	}

	return []map[string]any{
		// The @context document always exists in the schema graph (CreateDB
		// mints it); rc3 rejects POSTing it ("Inserting contexts is not
		// allowed without a 'full replace'"), so ApplySchema PUTs it.
		{"@type": "@context",
			"@base":   "terminusdb:///data/",
			"@schema": "terminusdb:///schema#",
			"@metadata": map[string]any{
				"terminusdb": map[string]any{"options": []string{"store_indices"}}}},

		{"@type": "Class", "@id": "Actor", "@key": key,
			"name":        "xsd:string",
			"description": opt("xsd:string"),
			// human|agent|automation — CLI-whitelisted; required so
			// provenance can never be written by omission.
			"actor_type": "xsd:string",
			// identities (migration 006): the identity-handle set — one
			// IdentityEntry per handle the actor is known by in one
			// development context (GitHub login, local username, PennKey,
			// model name, ...). `name` stays the display label; this set is
			// the RESOLUTION surface — a write declaring ANY known handle
			// attaches to the same actor node (one node per person).
			// Plain Set (the rc3 Optional(Set) rule, above).
			"identities": set("IdentityEntry"),
			// operated_by (migration 006): agent tenancy — the human
			// actor whose context this agent runs in ("agent X of user A"
			// ≠ "agent X of user B"). Optional (humans and tenant-less
			// agents carry none); owned agent ids are owner-qualified
			// (Actor/<owner-slug>/<agent-slug>, normalize.go).
			"operated_by": opt("Actor"),
			// instance_of (migration 008): the AgentHarness this agent
			// actor runs. Optional (humans MUST NOT carry it); harness
			// identity is shared across users, not tenancy.
			"instance_of": opt("AgentHarness")},

		// IdentityEntry (migration 006): one handle + the context it
		// belongs to. Deliberately the NameEntry SHAPE (UuidV7 key, a
		// required string + an optional string, no embedding —
		// identifier-shaped identity data, not prose) WITHOUT
		// NameEntry's valid_from/valid_to: a handle is a context-labeled
		// alias, not a historical interval — a handle is current
		// whenever the actor uses it, and retiring one is a delete edge,
		// not an interval close. Don't force fields that have no meaning.
		{"@type": "Class", "@id": "IdentityEntry", "@key": key,
			"handle":  "xsd:string",
			"context": opt("xsd:string")},

		{"@type": "Class", "@id": "Project", "@key": key,
			// repositories: plain Set — 12.1.0-rc3 rejects Optional(Set)
			// ("optional_has_no_class") but treats Set properties as
			// optional-on-insert, so absent stays legal for existing docs.
			"name":         "xsd:string",
			"description":  opt("xsd:string"),
			"status":       opt("xsd:string"),
			"started_at":   opt("xsd:dateTime"),
			"repositories": set("Repository"),
			// co_mention (migration 004): the Project↔Project provenance
			// edge — derived when one write mentions 2+ projects
			// (comention.go; the same Set-dedupe upsert semantics as every
			// Set edge: one canonical triple per unordered pair).
			"co_mention": set("Project"),
			// names (migration 005): the identity-history set — one
			// NameEntry per PAST name with its validity interval. The
			// CURRENT name stays the `name` property (the display label);
			// history entries are closed intervals only (valid_to always
			// set — the write path and the merge/rename commands keep
			// that convention). The write path RESOLVES declared names
			// against the entries (the aliases ARE the identity record),
			// so a merged-away or renamed-away name attaches new writes to
			// the surviving node instead of minting a fork.
			"names": set("NameEntry"),
			// Embedding coverage (migration 003): projects carry real prose
			// (name + description) and now cluster semantically in /cluster.
			"@metadata": embedding(
				"query($id: ID){ Project(id: $id) { name description } }",
				"{{name}}. {{description}}")},

		// NameEntry (migration 005): one PAST name of a project — the
		// shape is deliberately the general identity-history mechanism
		// (graph objects carry identity history as data; the planned Actor
		// identity set follows this exact shape). UuidV7-keyed so callers
		// may supply deterministic ids (NameEntryID); name is REQUIRED (an
		// entry without a name is meaningless); the interval is optional
		// (unknown bounds stay unset — honest over invented). NO embedding
		// block: identifier-shaped history data, not prose (the thin-type
		// rule, like Actor/Session/Artifact/Repository).
		{"@type": "Class", "@id": "NameEntry", "@key": key,
			"name":       "xsd:string",
			"valid_from": opt("xsd:dateTime"),
			"valid_to":   opt("xsd:dateTime")},

		{"@type": "Class", "@id": "Session", "@key": key,
			// The session's primary actor (Task 18g: renamed from agent) +
			// telemetry anchor: actor+model+provider describe the primary
			// actor's run.
			"actor":      "Actor",
			"project":    opt("Project"),
			"repository": opt("Repository"),
			"started_at": opt("xsd:dateTime"),
			"ended_at":   opt("xsd:dateTime"),
			"summary":    opt("xsd:string"),
			"cwd":        opt("xsd:string"),
			// Research telemetry (Task 18f): which model/provider ran the
			// session, and which session delegated to it (bare or prefixed
			// id of an EXISTING session — existence-checked at the CLI).
			"model":    opt("xsd:string"),
			"provider": opt("xsd:string"),
			"parent":   opt("Session")},

		{"@type": "Class", "@id": "Activity", "@key": key,
			"kind":       "xsd:string",
			"summary":    "xsd:string",
			"detail":     opt("xsd:string"),
			"at":         "xsd:dateTime",
			"session":    "Session",
			"part_of":    opt("Activity"),
			"mentions":   set("Concept"),
			"produced":   set("Artifact"),
			"related_to": set("Activity"),
			// references (migration 007): the external-object artifacts this
			// activity is ABOUT — the flexible Artifact envelope's inbound
			// edge (AWS instance/role/account/AMI, future domains). Distinct
			// from `produced` (what the activity created).
			"references": set("Artifact"),
			// Structured outcome (Task 18f): ok|failed|blocked — the
			// queryable success/failure record (CLI-whitelisted).
			"outcome": opt("xsd:string"),
			// Activity-level attribution (Task 18g): who did this specific
			// piece of work. Plain Set (insert-optional on rc3, but the
			// CLI always writes it explicitly — never empty).
			"actors": set("Actor"),
			"@metadata": embedding(
				"query($id: ID){ Activity(id: $id) { summary detail } }",
				"{{summary}}. {{detail}}")},

		{"@type": "Class", "@id": "Concept", "@key": key,
			"label":       "xsd:string",
			"description": opt("xsd:string"),
			// Concept hierarchy (migration 009): the single-valued
			// parent edge — Concept→Concept, curated via
			// `aglog link parent` (replace semantics; the predicate is
			// shared with Session→Session delegation).
			"parent": opt("Concept"),
			// Embedding coverage (migration 003): concepts carry real prose
			// (label + description) and now cluster semantically in /cluster.
			"@metadata": embedding(
				"query($id: ID){ Concept(id: $id) { label description } }",
				"{{label}}. {{description}}")},

		{"@type": "Class", "@id": "Knowledge", "@key": key,
			"statement":     "xsd:string",
			"detail":        opt("xsd:string"),
			"at":            "xsd:dateTime",
			"discovered_in": opt("Activity"),
			"about":         set("Concept"),
			// references (migration 007): the external-object artifacts this
			// knowledge is about — the flexible Artifact envelope's inbound
			// edge (distinct from `about`, the Concept set).
			"references": set("Artifact"),
			"supersedes": opt("Knowledge"),
			"@metadata": embedding(
				"query($id: ID){ Knowledge(id: $id) { statement detail } }",
				"{{statement}}. {{detail}}")},

		{"@type": "Class", "@id": "Artifact", "@key": key,
			// locator (migration 007, renamed from `path` by native
			// MoveClassProperty): the stable address of the external object.
			// ArtifactID is sha256(locator)[:16], so ARNs and other stable
			// locators are stable ids by construction.
			"locator": "xsd:string",
			"kind":    opt("xsd:string"),
			// label (migration 007): optional human display name. The
			// namespaced `kind` stays the type discriminator.
			"label": opt("xsd:string"),
			// properties (migration 007): arbitrary JSON (sys:JSON) — the
			// engine's free-form JSON property type (v12), queryable with
			// WOQL dot(). Distinct from the class-shaped schema: the
			// envelope stays one class for every external domain.
			"properties": opt("sys:JSON"),
			// references (migration 007): Set of related external objects
			// (instance -> AMI/role); part_of: single containment edge
			// (instance -> account). The graph's object closure walks
			// references|part_of transitively.
			"references": set("Artifact"),
			"part_of":    opt("Artifact"),
			"at":         "xsd:dateTime",
			"repository": opt("Repository"),
			// Commit pinning (Task 18f): the repo state this artifact
			// captures (locator = path, commit = hash for commit artifacts).
			"commit": opt("xsd:string")},

		// --- migration 008: shared Provider/Model/AgentHarness + ModelUsage ---
		//
		// All four are UuidV7-keyed (caller-supplied deterministic ids are
		// accepted, the Artifact/NameEntry/IdentityEntry pattern). They are
		// deliberately UNEMBEDDED thin identifier/telemetry classes (spec
		// §3.2 embedding coverage): Provider/Model/AgentHarness are shared
		// identifier nodes, and ModelUsage is a per-use join record whose
		// telemetry is explicitly unembedded.
		{"@type": "Class", "@id": "Provider", "@key": key,
			"name":     "xsd:string",
			"endpoint": opt("xsd:string"),
			"kind":     opt("xsd:string")},

		{"@type": "Class", "@id": "Model", "@key": key,
			"name":     "xsd:string",
			"provider": "Provider"},

		{"@type": "Class", "@id": "ModelUsage", "@key": key,
			"model":           "Model",
			"session":         "Session",
			"at":              "xsd:dateTime",
			"reasoning_level": opt("xsd:string"),
			"activity":        opt("Activity"),
			"telemetry":       opt("sys:JSON")},

		{"@type": "Class", "@id": "AgentHarness", "@key": key,
			"name": "xsd:string"},

		// Repository is the first-class repository node (plan Task 18e): the
		// canonical slug name is the join key (Lexical), so repo@hash string
		// conventions become referential edges. remote is the stable identity
		// across machines; path is a machine-specific convenience.
		{"@type": "Class", "@id": "Repository",
			"@key":   map[string]any{"@type": "Lexical", "@fields": []string{"name"}},
			"name":   "xsd:string",
			"remote": opt("xsd:string"),
			"path":   opt("xsd:string")},

		// AglogQuery pins versioned reference WOQL queries (plan Task 18c):
		// the decision rules of the review computation exist exactly once as
		// a committed query document, so any implementation can execute them
		// and callers can pin a commit for repeatable reads. The Lexical key
		// over name gives stable ids (AglogQuery/<name>). The ast property
		// holds the SERIALIZED JSON of the parametric query bundle — a plain
		// string, not sys:JSONDocument: schema-typed classes store raw JSON
		// only via the sys:JSON escape hatch (id/JSON-LD escaping rules),
		// while a string round-trips verbatim through the document API and
		// stays diffable; robustness beats cleverness here. The repo embeds
		// the same AST (findings.go) and stays the source of truth — the
		// stored document is the pinned copy for other implementations.
		{"@type": "Class", "@id": "AglogQuery",
			"@key":    map[string]any{"@type": "Lexical", "@fields": []string{"name"}},
			"name":    "xsd:string",
			"version": "xsd:integer",
			"ast":     "xsd:string"},

		// MigrationRecord is the aglog-level migration ledger (Task 18g):
		// one document per applied migration, Lexical-keyed on id so records
		// address as MigrationRecord/<id>. It is the convergence ground
		// truth between a fresh init (which seeds the registry's records —
		// fresh DBs carry no migration commits) and a migrated database, so
		// init ≡ migrate-to-head is checkable. The FIRST migration
		// bootstraps this class; the engine's ValidCommit migration field
		// remains the native ledger.
		{"@type": "Class", "@id": "MigrationRecord",
			"@key":        map[string]any{"@type": "Lexical", "@fields": []string{"id"}},
			"id":          "xsd:string",
			"description": "xsd:string",
			"applied_at":  "xsd:dateTime"},
	}
}
