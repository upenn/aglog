package internal

// Task 18g — Actor model + schema-migration framework. Red-first tests for
// the migration registry, migrations 001/002 (native /api/migration), the
// MigrationRecord convergence ground truth, the version-skew init guard,
// the Actor schema/model wire, and the actor CLI semantics live here.

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// --- legacy schema fixture -------------------------------------------------
//
// legacySchemaDocs is the PRE-18g canonical schema (the a264c76 SchemaDocs):
// the Agent class, Session.agent, no actor_type/actors/MigrationRecord.
// Migrations are tested against databases built on it — exactly the state
// the live admin/agentlog DB is in before its migration.

func legacySchemaDocs() []map[string]any {
	opt := func(class string) map[string]any { return map[string]any{"@type": "Optional", "@class": class} }
	set := func(class string) map[string]any { return map[string]any{"@type": "Set", "@class": class} }
	key := map[string]any{"@type": "UuidV7"}
	embedding := func(query, template string) map[string]any {
		return map[string]any{"embedding": map[string]any{"query": query, "template": template}}
	}
	return []map[string]any{
		{"@type": "@context",
			"@base":     "terminusdb:///data/",
			"@schema":   "terminusdb:///schema#",
			"@metadata": map[string]any{"terminusdb": map[string]any{"options": []string{"store_indices"}}}},
		{"@type": "Class", "@id": "Agent", "@key": key,
			"name":        "xsd:string",
			"description": opt("xsd:string")},
		{"@type": "Class", "@id": "Project", "@key": key,
			"name":         "xsd:string",
			"description":  opt("xsd:string"),
			"status":       opt("xsd:string"),
			"started_at":   opt("xsd:dateTime"),
			"repositories": set("Repository")},
		{"@type": "Class", "@id": "Session", "@key": key,
			"agent":      "Agent",
			"project":    opt("Project"),
			"repository": opt("Repository"),
			"started_at": opt("xsd:dateTime"),
			"ended_at":   opt("xsd:dateTime"),
			"summary":    opt("xsd:string"),
			"cwd":        opt("xsd:string"),
			"model":      opt("xsd:string"),
			"provider":   opt("xsd:string"),
			"parent":     opt("Session")},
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
			"outcome":    opt("xsd:string"),
			"@metadata": embedding(
				"query($id: ID){ Activity(id: $id) { summary detail } }",
				"{{summary}}. {{detail}}")},
		{"@type": "Class", "@id": "Concept", "@key": key,
			"label":       "xsd:string",
			"description": opt("xsd:string")},
		{"@type": "Class", "@id": "Knowledge", "@key": key,
			"statement":     "xsd:string",
			"detail":        opt("xsd:string"),
			"at":            "xsd:dateTime",
			"discovered_in": opt("Activity"),
			"about":         set("Concept"),
			"supersedes":    opt("Knowledge"),
			"@metadata": embedding(
				"query($id: ID){ Knowledge(id: $id) { statement detail } }",
				"{{statement}}. {{detail}}")},
		{"@type": "Class", "@id": "Artifact", "@key": key,
			"path":       "xsd:string",
			"kind":       opt("xsd:string"),
			"at":         "xsd:dateTime",
			"repository": opt("Repository"),
			"commit":     opt("xsd:string")},
		{"@type": "Class", "@id": "Repository",
			"@key":   map[string]any{"@type": "Lexical", "@fields": []string{"name"}},
			"name":   "xsd:string",
			"remote": opt("xsd:string"),
			"path":   opt("xsd:string")},
		{"@type": "Class", "@id": "AglogQuery",
			"@key":    map[string]any{"@type": "Lexical", "@fields": []string{"name"}},
			"name":    "xsd:string",
			"version": "xsd:integer",
			"ast":     "xsd:string"},
	}
}

// legacyTestDB builds a throwaway DB on the pre-18g schema with a controlled
// corpus: 2 Agents, 2 Sessions (one per agent), 3 Activities (2 on s1, 1 on
// s2), 1 Concept mentioned by one activity. This is the migration fixture —
// the exact state migrations 001/002 must transform.
func legacyTestDB(t *testing.T) *Client {
	t.Helper()
	c := testClient(t)
	if err := c.CreateDB("aglog legacy test", "pre-18g schema"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{
		{"@type": "Agent", "@id": "Agent/hermes", "name": "hermes"},
		{"@type": "Agent", "@id": "Agent/claude", "name": "claude"},
		{"@type": "Project", "@id": "Project/legacy", "name": "legacy"},
		{"@type": "Concept", "@id": "Concept/sacct", "label": "sacct"},
		{"@type": "Session", "@id": "Session/s1", "agent": "Agent/hermes",
			"project": "Project/legacy", "started_at": "2026-11-29T09:00:00Z"},
		{"@type": "Session", "@id": "Session/s2", "agent": "Agent/claude",
			"project": "Project/legacy", "started_at": "2026-11-29T12:00:00Z"},
		{"@type": "Activity", "@id": "Activity/a1", "kind": "fix", "summary": "fixed parser",
			"at": "2026-11-29T10:00:00Z", "session": "Session/s1",
			"mentions": []any{"Concept/sacct"}, "produced": []any{}},
		{"@type": "Activity", "@id": "Activity/a2", "kind": "implement", "summary": "built export",
			"at": "2026-11-29T11:00:00Z", "session": "Session/s1",
			"mentions": []any{}, "produced": []any{}, "outcome": "ok"},
		{"@type": "Activity", "@id": "Activity/a3", "kind": "verify", "summary": "acceptance smoke",
			"at": "2026-11-29T12:30:00Z", "session": "Session/s2",
			"mentions": []any{}, "produced": []any{}},
	}, "tester", "legacy corpus", false); err != nil {
		t.Fatal(err)
	}
	return c
}

// --- registry (pure) --------------------------------------------------------

// TestMigrationsOrdered pins the registry: ordered, append-only, complete.
func TestMigrationsOrdered(t *testing.T) {
	if len(migrations) < 8 {
		t.Fatalf("registry must carry migrations 001–008, got %d", len(migrations))
	}
	for i, m := range migrations {
		if m.ID == "" || m.Description == "" || m.DryRun == nil || m.Apply == nil {
			t.Fatalf("migration %d incomplete: %+v", i, m)
		}
		if i > 0 && migrations[i-1].ID >= m.ID {
			t.Fatalf("registry out of order: %s before %s", migrations[i-1].ID, m.ID)
		}
	}
	want := []string{"001", "002", "003", "004", "005", "006", "007", "008"}
	for i, id := range want {
		if migrations[i].ID != id {
			t.Fatalf("registry must be %v, got %v", want, []string{
				migrations[0].ID, migrations[1].ID, migrations[2].ID, migrations[3].ID,
				migrations[4].ID, migrations[5].ID, migrations[6].ID, migrations[7].ID})
		}
	}
	if _, ok := migrationByID("001"); !ok {
		t.Fatal("migrationByID(001) not found")
	}
	if _, ok := migrationByID("999"); ok {
		t.Fatal("migrationByID(999) must not resolve")
	}
}

// --- migration 005: project names history -----------------------------------

// TestSchemaNamesHistoryDocs pins the canonical schema shape of the
// names-history mechanism: the NameEntry class (UuidV7-keyed — caller
// ids allowed; name REQUIRED, valid_from/valid_to optional xsd:dateTime)
// and Project.names Set<NameEntry>. NameEntry carries NO embedding block
// (identifier-shaped history data, not prose — the thin-type rule).
func TestSchemaNamesHistoryDocs(t *testing.T) {
	var nameEntry, project map[string]any
	for _, d := range SchemaDocs() {
		switch idOf(d) {
		case "NameEntry":
			nameEntry = d
		case "Project":
			project = d
		}
	}
	if nameEntry == nil {
		t.Fatal("SchemaDocs must carry the NameEntry class")
	}
	if key, _ := nameEntry["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("NameEntry must be UuidV7-keyed (caller-supplied ids allowed): %v", nameEntry["@key"])
	}
	if nameEntry["name"] != "xsd:string" {
		t.Fatalf("NameEntry.name must be a REQUIRED xsd:string: %v", nameEntry["name"])
	}
	for _, f := range []string{"valid_from", "valid_to"} {
		typ, _ := nameEntry[f].(map[string]any)
		if typ["@type"] != "Optional" || typ["@class"] != "xsd:dateTime" {
			t.Fatalf("NameEntry.%s must be Optional xsd:dateTime, got %v", f, nameEntry[f])
		}
	}
	if _, ok := nameEntry["@metadata"]; ok {
		t.Fatal("NameEntry must carry no @metadata.embedding block (thin identifier data)")
	}
	names, _ := project["names"].(map[string]any)
	if names["@type"] != "Set" || names["@class"] != "NameEntry" {
		t.Fatalf("Project.names must be Set<NameEntry>, got %v", project["names"])
	}
}

// TestMigration005NamesHistory: a legacy-schema database migrated through
// the registry ends with the names-history schema (init ≡
// migrate-to-head), the native op is state-checked (re-apply is a no-op),
// the migration record exists, and the canonical Project class doc PUT
// (init) and the native op converge on the same schema.
func TestMigration005NamesHistory(t *testing.T) {
	db := fmt.Sprintf("aglog_m005_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", db)
	c := NewClient(LoadConfig())
	_ = c.DeleteDB()
	t.Cleanup(func() { _ = c.DeleteDB() })
	if err := c.CreateDB("legacy", "m005 source"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}

	for _, m := range migrations {
		if m.ID == "005" {
			continue
		}
		if err := m.Apply(c); err != nil {
			t.Fatalf("migrate %s: %v", m.ID, err)
		}
	}

	// Dry-run BEFORE apply: the engine's rehearsal gate — on a 004-head
	// database the returned post-migration schema must equal SchemaDocs.
	m005, ok := migrationByID("005")
	if !ok {
		t.Fatal("registry must carry migration 005")
	}
	res, err := m005.DryRun(c)
	if err != nil {
		t.Fatalf("005 dry-run: %v", err)
	}
	if !schemaDocsEqual(res.PostSchema, SchemaDocs()) {
		t.Fatalf("005 dry-run post-schema must equal SchemaDocs:\n%s", canonicalDocs(res.PostSchema))
	}

	if err := m005.Apply(c); err != nil {
		t.Fatalf("migrate 005: %v", err)
	}

	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	var nameEntry, project map[string]any
	for _, d := range schema {
		switch {
		case typeOf(d) == "Class" && idOf(d) == "NameEntry":
			nameEntry = d
		case typeOf(d) == "Class" && idOf(d) == "Project":
			project = d
		}
	}
	if nameEntry == nil {
		t.Fatal("migrated schema must carry the NameEntry class")
	}
	if key, _ := nameEntry["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("migrated NameEntry must keep its UuidV7 key: %v", nameEntry["@key"])
	}
	names, _ := project["names"].(map[string]any)
	if names["@type"] != "Set" || names["@class"] != "NameEntry" {
		t.Fatalf("migrated Project.names must be Set<NameEntry>, got %v", project["names"])
	}
	applied, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	if !applied["005"] {
		t.Fatal("migration 005 record missing after apply")
	}
	// The migrated schema IS the canonical schema (init ≡ migrate-to-head).
	if !schemaDocsEqual(schema, SchemaDocs()) {
		t.Fatalf("migrated schema must equal SchemaDocs:\n%s", canonicalDocs(schema))
	}
	// State-checked re-apply: no error (the multi-commit resume rule).
	if err := migrationByIDApply("005", c); err != nil {
		t.Fatalf("re-apply of landed 005 must be a no-op, got: %v", err)
	}
}

// --- canonical schema (pure) ------------------------------------------------

func TestSchemaActorModelDocs(t *testing.T) {
	docs := SchemaDocs()
	classes := 0
	for _, d := range docs {
		if typeOf(d) == "Class" {
			classes++
		}
	}
	if classes != 16 {
		t.Fatalf("schema must carry 16 classes (12 + migration 008's Provider/Model/ModelUsage/AgentHarness), got %d", classes)
	}

	actor := findClass(t, docs, "Actor")
	if actor["name"] != "xsd:string" {
		t.Fatalf("Actor.name must be xsd:string, got %v", actor["name"])
	}
	// actor_type: a PLAIN REQUIRED xsd:string — exactly the property shape
	// the native migration produces (verified live on rc3: the post-migration
	// schema listing shows "actor_type": "xsd:string"; the default lives in
	// engine metadata, not the class doc). init ≡ migrate-to-head requires
	// SchemaDocs to emit the identical doc.
	if got := actor["actor_type"]; got != "xsd:string" {
		t.Fatalf("Actor.actor_type must be plain xsd:string, got %v", got)
	}
	for _, d := range docs {
		if typeOf(d) == "Class" && idOf(d) == "Agent" {
			t.Fatal("the Agent class must be gone from the canonical schema (renamed to Actor)")
		}
	}

	sess := findClass(t, docs, "Session")
	if got := sess["actor"]; got != "Actor" {
		t.Fatalf("Session.actor must be a required Actor edge, got %v", got)
	}
	if _, ok := sess["agent"]; ok {
		t.Fatal("Session.agent must be gone from the canonical schema")
	}

	act := findClass(t, docs, "Activity")
	actors, ok := act["actors"].(map[string]any)
	if !ok || actors["@type"] != "Set" || actors["@class"] != "Actor" {
		t.Fatalf("Activity.actors must be Set<Actor>, got %v", act["actors"])
	}

	mr := findClass(t, docs, "MigrationRecord")
	key, ok := mr["@key"].(map[string]any)
	if !ok || key["@type"] != "Lexical" {
		t.Fatalf("MigrationRecord must be Lexical-keyed, got %v", mr["@key"])
	}
	if fields, ok := key["@fields"].([]string); !ok || len(fields) != 1 || fields[0] != "id" {
		t.Fatalf("MigrationRecord key must be Lexical over [id] (ids: MigrationRecord/001), got %v", key["@fields"])
	}
	if mr["id"] != "xsd:string" || mr["description"] != "xsd:string" || mr["applied_at"] != "xsd:dateTime" {
		t.Fatalf("MigrationRecord fields: %v", mr)
	}
}

// --- typed model wire (pure) ------------------------------------------------

func TestModelActorRoundTrip(t *testing.T) {
	a := parseActor(map[string]any{"@type": "Actor", "@id": "Actor/jamie",
		"name": "jamie", "actor_type": "human", "description": "the human"})
	if a.ID() != "Actor/jamie" || a.Type() != "Actor" || a.Name() != "jamie" ||
		a.ActorType() != "human" || a.Description() != "the human" {
		t.Fatalf("parseActor: %+v", a)
	}
	back, ok := a.Raw()["actor_type"]
	if !ok || back != "human" {
		t.Fatalf("Raw() must emit actor_type explicitly (the CLI always writes provenance): %v", a.Raw())
	}

	// Session wire: the actor edge (required) under the "actor" key.
	s := parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes"})
	if s.ActorID() != "Actor/hermes" {
		t.Fatalf("parseSession actor: %+v", s)
	}
	if str(s.Raw(), "actor") != "Actor/hermes" {
		t.Fatalf("Session.Raw() must emit actor: %v", s.Raw())
	}
	if _, ok := s.Raw()["agent"]; ok {
		t.Fatal("Session.Raw() must not emit the removed agent key")
	}

	// Activity wire: the actors set parses; Raw omits an EMPTY set (the
	// empty actors set is never written).
	act := parseActivity(map[string]any{"@id": "Activity/a1",
		"actors": []any{"Actor/hermes", "Actor/jamie"}})
	if len(act.Actors()) != 2 || act.Actors()[0] != "Actor/hermes" || act.Actors()[1] != "Actor/jamie" {
		t.Fatalf("parseActivity actors: %+v", act)
	}
	if got, ok := act.Raw()["actors"].([]string); !ok || len(got) != 2 || got[0] != "Actor/hermes" {
		t.Fatalf("Activity.Raw() must emit actors: %v", act.Raw())
	}
	empty := parseActivity(map[string]any{"@id": "Activity/a2"})
	if len(empty.Actors()) != 0 {
		t.Fatalf("missing actors parses empty: %+v", empty)
	}
	if _, ok := empty.Raw()["actors"]; ok {
		t.Fatal("Activity.Raw() must omit an empty actors set (never written)")
	}
}

// --- graph deviation rule (pure) ---------------------------------------------

func TestGraphDeviationRule(t *testing.T) {
	actors := []Actor{
		parseActor(map[string]any{"@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"}),
		parseActor(map[string]any{"@id": "Actor/jamie", "name": "jamie", "actor_type": "human"}),
	}
	sessions := []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes"})}
	activities := []Activity{
		// primary only: NO actors edge may render (this is the backfilled
		// shape every ordinary activity has after 002).
		parseActivity(map[string]any{"@id": "Activity/primary-only", "session": "Session/s1",
			"actors": []any{"Actor/hermes"}}),
		// pure deviation: one actors edge.
		parseActivity(map[string]any{"@id": "Activity/deviant", "session": "Session/s1",
			"actors": []any{"Actor/jamie"}}),
		// primary + deviator: only the deviating edge renders.
		parseActivity(map[string]any{"@id": "Activity/pair", "session": "Session/s1",
			"actors": []any{"Actor/hermes", "Actor/jamie"}}),
	}
	g := BuildGraph(actors, nil, sessions, activities, nil, nil, nil, nil, nil)
	var actorsLinks []Link
	sessionActorLinks := 0
	for _, l := range g.Links {
		switch l.Rel {
		case "actors":
			actorsLinks = append(actorsLinks, l)
		case "actor":
			sessionActorLinks++
		case "agent":
			t.Fatalf("the session→actor link rel must be \"actor\", got a legacy \"agent\" link: %+v", l)
		}
	}
	if len(actorsLinks) != 2 {
		t.Fatalf("exactly 2 deviation actors edges (deviant + pair's jamie), got %d: %+v", len(actorsLinks), actorsLinks)
	}
	for _, l := range actorsLinks {
		if l.Target != "Actor/jamie" {
			t.Fatalf("only deviating actors edges render, got %s", l.Target)
		}
	}
	if sessionActorLinks != 1 {
		t.Fatalf("session→actor rel renamed: %d links", sessionActorLinks)
	}
	// node kind: Actor, never Agent
	for _, n := range g.Nodes {
		if n.Type == "Agent" {
			t.Fatalf("node kind must be Actor, found Agent node: %+v", n)
		}
	}
}

// --- migration 001 (live) ----------------------------------------------------

func TestMigration001DryRunCountsAndSchema(t *testing.T) {
	c := legacyTestDB(t)
	m, _ := migrationByID("001")
	dry, err := m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	// instance_operations = 2×agents + sessions (MoveClass rewrites each
	// Agent doc and its type triple; MoveClassProperty rewires each session
	// edge). Controlled corpus: 2 agents, 2 sessions → 6 (cross-checked
	// against the live DB: 1 agent, 19 sessions → 21).
	if dry.InstanceOperations != 6 {
		t.Fatalf("instance_operations = %d, want 6 (2 agents × 2 + 2 sessions)", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 3 {
		t.Fatalf("schema_operations = %d, want 3 (MoveClass, CreateClassProperty, MoveClassProperty)", dry.SchemaOperations)
	}
	// the verbose post-migration schema is the gate input: Agent gone,
	// Actor present with actor_type, Session.actor.
	var actor, session map[string]any
	sawAgent := false
	for _, d := range dry.PostSchema {
		switch idOf(d) {
		case "Agent":
			sawAgent = true
		case "Actor":
			actor = d
		case "Session":
			session = d
		}
	}
	if sawAgent {
		t.Fatal("post-migration schema must not contain the Agent class")
	}
	if actor == nil || actor["actor_type"] != "xsd:string" {
		t.Fatalf("post-migration Actor doc: %v", actor)
	}
	if session == nil || session["actor"] != "Actor" {
		t.Fatalf("post-migration Session doc: %v", session)
	}
}

func TestMigrationDryRunWritesNothing(t *testing.T) {
	c := legacyTestDB(t)
	for _, m := range migrations {
		if _, err := m.DryRun(c); err != nil {
			if (m.ID == "006" || m.ID == "008") && strings.Contains(err.Error(), "presupposes migration") {
				// 006's native ops target the Actor class (migration
				// 001's rename): on this pre-001 schema the honest
				// preview is the precondition error, not a fabricated
				// landing. Nothing was written either way — the loop
				// continues to assert exactly that below.
				continue
			}
			t.Fatalf("dry-run %s: %v", m.ID, err)
		}
	}
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	sawAgent, sawActor := false, false
	for _, d := range schema {
		if typeOf(d) == "Class" {
			if idOf(d) == "Agent" {
				sawAgent = true
			}
			if idOf(d) == "Actor" {
				sawActor = true
			}
		}
	}
	if !sawAgent || sawActor {
		t.Fatalf("dry-run must leave the schema untouched (Agent=%v Actor=%v)", sawAgent, sawActor)
	}
	recs, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 0 {
		t.Fatalf("dry-run must write no MigrationRecords: %v", recs)
	}
}

func TestMigration001Apply(t *testing.T) {
	c := legacyTestDB(t)
	m, _ := migrationByID("001")
	if err := m.Apply(c); err != nil {
		t.Fatal(err)
	}

	// Agent class gone from the live schema; Actor present.
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	findClass(t, schema, "Actor")
	for _, d := range schema {
		if typeOf(d) == "Class" && idOf(d) == "Agent" {
			t.Fatal("Agent class still present after 001")
		}
	}

	// Docs moved in place: Agent/hermes → Actor/hermes (same relative id,
	// actor_type backfilled "agent"); no Agent docs remain.
	actors, err := c.Actors()
	if err != nil {
		t.Fatal(err)
	}
	if len(actors) != 2 {
		t.Fatalf("node count not preserved: 2 Agents must become 2 Actors, got %d", len(actors))
	}
	hermes, found, err := c.GetOne("Actor/hermes")
	if err != nil || !found {
		t.Fatalf("Actor/hermes missing: %v %v", found, err)
	}
	if str(hermes, "actor_type") != "agent" {
		t.Fatalf("moved Actor doc must carry actor_type \"agent\" (everything pre-actor was an AI actor): %v", hermes)
	}
	if _, found, _ := c.GetOne("Agent/hermes"); found {
		t.Fatal("Agent/hermes must be gone (moved, not copied)")
	}

	// Session edges rewired 1:1.
	sessions, err := c.Sessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 2 {
		t.Fatalf("session count changed: %d", len(sessions))
	}
	for _, s := range sessions {
		if s.ActorID() == "" {
			t.Fatalf("session %s lost its actor edge", s.ID())
		}
	}

	// The first migration bootstraps the MigrationRecord class and writes
	// its own record — the convergence ground truth.
	recs, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	if !recs["001"] {
		t.Fatalf("MigrationRecord/001 not written: %v", recs)
	}
	rec, found, err := c.GetOne("MigrationRecord/001")
	if err != nil || !found {
		t.Fatalf("record doc missing: %v %v", found, err)
	}
	if str(rec, "description") != m.Description || str(rec, "applied_at") == "" {
		t.Fatalf("bad record doc: %v", rec)
	}

	// Apply is step-idempotent: re-running skips every completed step and
	// changes nothing (the multi-commit resume rule).
	if err := m.Apply(c); err != nil {
		t.Fatalf("re-apply after full success must be a state-checked no-op, got: %v", err)
	}
	actors2, _ := c.Actors()
	if len(actors2) != 2 {
		t.Fatalf("no-op re-apply changed the data: %d actors", len(actors2))
	}
}

// --- migration 002 (live) ----------------------------------------------------

func TestMigration002Apply(t *testing.T) {
	c := legacyTestDB(t)
	mig1, _ := migrationByID("001")
	if err := mig1.Apply(c); err != nil {
		t.Fatal(err)
	}
	m, _ := migrationByID("002")

	// Dry-run: a pure schema op — zero instance operations, one schema op.
	dry, err := m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 {
		t.Fatalf("002 is pure weakening: instance_operations = %d, want 0", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 1 {
		t.Fatalf("schema_operations = %d, want 1", dry.SchemaOperations)
	}

	if err := m.Apply(c); err != nil {
		t.Fatal(err)
	}

	// Backfill: every activity gets actors = [its session's actor] — the
	// join ran, the count equals the activity count, each set is exactly
	// the primary (no deviation in this corpus).
	activities, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(activities) != 3 {
		t.Fatalf("activity count changed: %d", len(activities))
	}
	for _, a := range activities {
		primary := "Actor/hermes"
		if a.SessionID() == "Session/s2" {
			primary = "Actor/claude"
		}
		got := a.Actors()
		if len(got) != 1 || got[0] != primary {
			t.Fatalf("activity %s actors = %v, want [%s]", a.ID(), got, primary)
		}
	}

	// Schema: Activity.actors landed natively; records converge.
	schema, _ := c.ListSchema()
	act := findClass(t, schema, "Activity")
	if actors, ok := act["actors"].(map[string]any); !ok || actors["@type"] != "Set" || actors["@class"] != "Actor" {
		t.Fatalf("Activity.actors missing from live schema: %v", act["actors"])
	}
	recs, _ := AppliedMigrations(c)
	if !recs["001"] || !recs["002"] {
		t.Fatalf("records after 002: %v", recs)
	}

	// Idempotent re-apply (resume rule: schema step skipped, backfill adds
	// nothing, record untouched).
	if err := m.Apply(c); err != nil {
		t.Fatalf("re-apply must be a no-op: %v", err)
	}
	activities2, _ := c.Activities()
	for _, a := range activities2 {
		if len(a.Actors()) != 1 {
			t.Fatalf("no-op re-apply duplicated actors edges on %s: %v", a.ID(), a.Actors())
		}
	}
}

// --- migration 003 (live) ----------------------------------------------------

// TestSchemaEmbeddingCoverage (migration 003, pure) pins the embedding
// coverage decision in the canonical schema: Concept (label + description)
// and Project (name + description) join Activity and Knowledge as the
// classes carrying an @metadata.embedding block — real prose, the same
// "<primary>. <detail>" template family — while the thin identifier types
// (Actor, Session, Artifact, Repository) deliberately carry NO block.
// Rationale (the accepted 3D-design analysis): paths and identifiers embed
// to near-arbitrary vectors that carry no semantic signal and degrade the
// PCA basis of the client's 3D projection. This test exists so nobody
// "fixes" the coverage later without reading that rationale — widening it
// is a new migration + a spec §3.2 amendment, not a one-line change.
func TestSchemaEmbeddingCoverage(t *testing.T) {
	docs := SchemaDocs()
	want := map[string][2]string{
		"Activity":  {"query($id: ID){ Activity(id: $id) { summary detail } }", "{{summary}}. {{detail}}"},
		"Knowledge": {"query($id: ID){ Knowledge(id: $id) { statement detail } }", "{{statement}}. {{detail}}"},
		"Concept":   {"query($id: ID){ Concept(id: $id) { label description } }", "{{label}}. {{description}}"},
		"Project":   {"query($id: ID){ Project(id: $id) { name description } }", "{{name}}. {{description}}"},
	}
	for id, wt := range want {
		class := findClass(t, docs, id)
		meta, ok := class["@metadata"].(map[string]any)
		if !ok {
			t.Fatalf("%s must carry @metadata.embedding (migration 003): %v", id, class)
		}
		emb, ok := meta["embedding"].(map[string]any)
		if !ok {
			t.Fatalf("%s @metadata must carry the embedding block: %v", id, meta)
		}
		if emb["query"] != wt[0] || emb["template"] != wt[1] {
			t.Fatalf("%s embedding block = %v, want query %q template %q", id, emb, wt[0], wt[1])
		}
	}
	// The deliberate exclusions — the thin types carry NO embedding block.
	for _, id := range []string{"Actor", "Session", "Artifact", "Repository"} {
		class := findClass(t, docs, id)
		if _, ok := class["@metadata"]; ok {
			t.Fatalf("%s must stay unembedded (identifier text → near-arbitrary vectors; "+
				"see the migration 003 rationale in spec §3.2): %v", id, class["@metadata"])
		}
	}
}

// migration003SeedDB builds a throwaway DB on the pre-18g schema with a
// two-subject-group corpus — the backfill target 003 must embed: 2 Concepts
// and 1 Project seeded PRE-migration, plus 6 Activities in two clearly
// distinct subject groups (the TestClusterServeLive texts, proven to split).
// Returns the client and the activity summaries per group.
func migration003SeedDB(t *testing.T) (*Client, []string, []string) {
	t.Helper()
	c := testClient(t)
	if err := c.CreateDB("aglog migration 003", "embedding-coverage corpus"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}
	pg := []string{
		"tuned postgresql autovacuum thresholds on the reports database",
		"rebalanced postgresql vacuum workers to cut table bloat",
		"documented postgresql vacuum tuning parameters for the ops runbook",
	}
	tsx := []string{
		"refactored the react dashboard components to typescript strict mode",
		"migrated react class components to typescript hooks",
		"added typescript generics to the react form widgets",
	}
	docs := []map[string]any{
		{"@type": "Agent", "@id": "Agent/hermes", "name": "hermes"},
		{"@type": "Project", "@id": "Project/pg-bench", "name": "pg-bench",
			"description": "postgresql vacuum tuning benchmark suite"},
		{"@type": "Concept", "@id": "Concept/pg-vacuum", "label": "postgresql vacuum tuning",
			"description": "autovacuum thresholds for the reports database"},
		{"@type": "Concept", "@id": "Concept/tsx-refactor", "label": "react typescript refactor",
			"description": "dashboard components migrated to strict mode"},
		{"@type": "Session", "@id": "Session/s1", "agent": "Agent/hermes",
			"project": "Project/pg-bench", "started_at": "2026-12-03T09:00:00Z"},
	}
	for i, s := range append(append([]string{}, pg...), tsx...) {
		docs = append(docs, map[string]any{"@type": "Activity",
			"@id": fmt.Sprintf("Activity/g%d", i), "kind": "implement", "summary": s,
			"at": "2026-12-03T10:00:00Z", "session": "Session/s1",
			"mentions": []any{}, "produced": []any{}})
	}
	if _, err := c.Post(docs, "tester", "migration 003 corpus", false); err != nil {
		t.Fatal(err)
	}
	return c, pg, tsx
}

// TestMigration003ApplyBackfill (live, red-first) is the coverage
// migration's acceptance: seeded pre-migration Concepts/Projects have NO
// stored vectors; after 003 applies in registry order the templates land in
// the schema, every pre-existing Concept/Project doc carries a vector (the
// schema commit's own re-embed — the same write-time vectorlink path, probed
// live), /cluster groups them with their subject families, and a Session
// created post-migration still has NO vector (the deliberate exclusion).
// The second apply is a state-checked no-op (the resume rule).
func TestMigration003ApplyBackfill(t *testing.T) {
	c, _, _ := migration003SeedDB(t)
	for _, id := range []string{"001", "002"} {
		m, ok := migrationByID(id)
		if !ok {
			t.Fatalf("migration %s not found", id)
		}
		if err := m.Apply(c); err != nil {
			t.Fatalf("migrate %s: %v", id, err)
		}
	}

	// Pre-003 evidence: the stored-vector view (the one /cluster reads) has
	// no Concept/Project vectors. The activities embedded at commit time
	// (their template predates 003), the concepts/projects did not.
	if v, err := c.Embeddings("Concept"); err == nil && len(v) != 0 {
		t.Fatalf("concepts must be unembedded before 003, found %d vectors", len(v))
	}
	if v, err := c.Embeddings("Project"); err == nil && len(v) != 0 {
		t.Fatalf("projects must be unembedded before 003, found %d vectors", len(v))
	}

	m, ok := migrationByID("003")
	if !ok {
		t.Fatal("migrationByID(003) not found")
	}
	if err := m.Apply(c); err != nil {
		t.Fatal(err)
	}

	// The schema carries the templates (the canonical docs, verbatim).
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Concept", "Project"} {
		class := findClass(t, schema, id)
		meta, ok := class["@metadata"].(map[string]any)
		if !ok {
			t.Fatalf("%s class doc lacks @metadata.embedding after 003: %v", id, class)
		}
		if _, ok := meta["embedding"].(map[string]any); !ok {
			t.Fatalf("%s @metadata lacks the embedding block: %v", id, meta)
		}
	}

	// The backfill: every pre-existing Concept/Project doc carries a stored
	// vector. Skips on a stack without the vector machinery (the residual
	// path is documented in migration 003's description).
	waitForVectors(t, c, "Concept", 2, 60)
	waitForVectors(t, c, "Project", 1, 60)

	// /cluster picks them up: the concepts and the project cluster with
	// their subject families, not as singletons.
	resp, err := FetchClusters(c, 2, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	clusterOf := func(id string) string {
		cid, ok := resp.Assignments[id]
		if !ok {
			t.Fatalf("node %s missing from the /cluster universe", id)
		}
		return cid
	}
	// The seeded activities are the group anchors (ids Activity/g0..g5 in
	// seed order: g0-g2 the pg group, g3-g5 the tsx group).
	if clusterOf("Concept/pg-vacuum") != clusterOf("Activity/g0") {
		t.Errorf("the pg concept must cluster with the pg workstream: %s vs %s",
			clusterOf("Concept/pg-vacuum"), clusterOf("Activity/g0"))
	}
	if clusterOf("Concept/tsx-refactor") != clusterOf("Activity/g3") {
		t.Errorf("the tsx concept must cluster with the tsx workstream: %s vs %s",
			clusterOf("Concept/tsx-refactor"), clusterOf("Activity/g3"))
	}
	if clusterOf("Concept/pg-vacuum") == clusterOf("Concept/tsx-refactor") {
		t.Errorf("the two subject families must not merge: %s", clusterOf("Concept/pg-vacuum"))
	}
	if clusterOf("Project/pg-bench") != clusterOf("Activity/g0") {
		t.Errorf("the pg project must cluster with the pg workstream: %s vs %s",
			clusterOf("Project/pg-bench"), clusterOf("Activity/g0"))
	}

	// The deliberate exclusion, live: a Session created POST-migration gets
	// NO vector — the class carries no embedding template, so the commit
	// pipeline embeds nothing for it (pinned in TestSchemaEmbeddingCoverage
	// at the schema level; this is the /cluster-visible half).
	if _, err := c.Post([]map[string]any{{"@type": "Session", "@id": "Session/post003",
		"actor": "Actor/hermes", "project": "Project/pg-bench",
		"started_at": "2026-12-03T12:00:00Z"}}, "tester", "post-003 session", false); err != nil {
		t.Fatal(err)
	}
	if v, err := c.Embeddings("Session"); err == nil {
		for id := range v {
			if strings.HasPrefix(id, "Session/post003") {
				t.Fatalf("Session/post003 must NOT carry a vector (the thin-type exclusion): %d dims", len(v[id]))
			}
		}
	}

	// The record, and the resume rule: a second apply is a no-op.
	recs, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	if !recs["003"] {
		t.Fatalf("MigrationRecord/003 not written: %v", recs)
	}
	if err := m.Apply(c); err != nil {
		t.Fatalf("re-apply after full success must be a state-checked no-op, got: %v", err)
	}
	recs2, _ := AppliedMigrations(c)
	if len(recs2) != len(recs) {
		t.Fatalf("no-op re-apply changed the records: %v -> %v", recs, recs2)
	}
	v1, err := c.Embeddings("Concept")
	if err != nil {
		t.Skipf("vector stack required for the re-apply vector check (%v)", err)
	}
	if len(v1) != 2 {
		t.Fatalf("no-op re-apply changed the concept vectors: %d", len(v1))
	}
}

// TestMigration003DryRunSchema (live) pins the rehearsal gate: 003's dry-run
// is a client-side simulation (the schema step is a document-API PUT, not a
// native /api/migration op — there is no engine op for class @metadata), so
// it reports the two pending class-doc changes, zero instance operations,
// and the COMPLETE post-migration schema — which must equal the canonical
// schema AS OF 003 (SchemaDocs pruned by classDocAgainst: properties whose
// class a later migration brings are absent until it lands — since
// migration 005, Project.names and the NameEntry class doc are 005's to
// add, not 003's; the full head schema is pinned by the init ≡
// migrate-to-head gate). On a database already at head the same dry-run
// reports zero pending changes. Writes nothing either way.
func TestMigration003DryRunSchema(t *testing.T) {
	// A post-002 database: 003 is pending.
	c, _, _ := migration003SeedDB(t)
	for _, id := range []string{"001", "002"} {
		m, _ := migrationByID(id)
		if err := m.Apply(c); err != nil {
			t.Fatalf("migrate %s: %v", id, err)
		}
	}
	m, ok := migrationByID("003")
	if !ok {
		t.Fatal("migrationByID(003) not found")
	}
	dry, err := m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 {
		t.Fatalf("003 transforms no instances: instance_operations = %d", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 2 {
		t.Fatalf("schema_operations = %d, want 2 (the Concept + Project class docs)", dry.SchemaOperations)
	}
	// The expected post-003 schema: the canonical docs as 003 can land
	// them. Later migrations' classes/properties must be absent:
	//   - 005's NameEntry class and Project.names,
	//   - 006's IdentityEntry class, Actor.identities/operated_by,
	//   - 007's Artifact locator/label/properties/references/part_of and
	//     Activity/Knowledge.references (the legacy Artifact.path is still
	//     present at 003 — 007 renames it).
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	expected := make([]map[string]any, 0, len(SchemaDocs()))
	for _, d := range SchemaDocs() {
		switch idOf(d) {
		case "NameEntry", "IdentityEntry", "Provider", "Model", "ModelUsage", "AgentHarness":
			continue // 005's / 006's / 008's classes, not 003's
		case "Actor":
			delete(d, "operated_by")
			delete(d, "instance_of")
		case "Artifact":
			delete(d, "locator")
			delete(d, "label")
			delete(d, "properties")
			delete(d, "references")
			delete(d, "part_of")
			d["path"] = "xsd:string"
		case "Activity", "Knowledge":
			delete(d, "references")
		}
		d = classDocAgainst(d, schema)
		expected = append(expected, d)
	}
	if !schemaDocsEqual(dry.PostSchema, expected) {
		t.Fatalf("post-003 schema != SchemaDocs as of 003:\nsimulated: %s\nexpected:  %s",
			canonicalDocs(dry.PostSchema), canonicalDocs(expected))
	}
	for _, d := range dry.PostSchema {
		if idOf(d) == "Project" {
			if _, ok := d["names"]; ok {
				t.Fatal("003 must not carry Project.names (005's property, pruned)")
			}
		}
		if idOf(d) == "NameEntry" {
			t.Fatal("003 must not carry the NameEntry class (005 creates it)")
		}
		if idOf(d) == "IdentityEntry" {
			t.Fatal("003 must not carry the IdentityEntry class (006 creates it)")
		}
	}
	// Dry-run wrote nothing: the live schema still lacks the templates and
	// no record landed.
	schema, err = c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := findClass(t, schema, "Concept")["@metadata"]; ok {
		t.Fatal("dry-run must not PUT the class docs")
	}
	recs, err := AppliedMigrations(c)
	if err != nil || len(recs) != 2 {
		t.Fatalf("dry-run must write no records: %v %v", recs, err)
	}

	// A database at head (fresh init): nothing pending.
	dbHead := fmt.Sprintf("aglog_mig003_head_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", dbHead)
	cHead := NewClient(LoadConfig())
	_ = cHead.DeleteDB()
	t.Cleanup(func() { _ = cHead.DeleteDB() })
	if err := CmdInit(nil); err != nil {
		t.Fatal(err)
	}
	dry, err = m.DryRun(cHead)
	if err != nil {
		t.Fatal(err)
	}
	if dry.SchemaOperations != 0 || dry.InstanceOperations != 0 {
		t.Fatalf("at head the dry-run must report nothing pending, got %+d/%+d",
			dry.SchemaOperations, dry.InstanceOperations)
	}
	if !schemaDocsEqual(dry.PostSchema, SchemaDocs()) {
		t.Fatal("dry-run at head must report the canonical schema")
	}
}

// --- init ≡ migrate-to-head invariant (live) -----------------------------------

func TestInitEqualsMigrateToHead(t *testing.T) {
	// DB A: fresh init.
	dbA := fmt.Sprintf("aglog_invariant_a_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", dbA)
	cA := NewClient(LoadConfig())
	_ = cA.DeleteDB()
	t.Cleanup(func() { _ = cA.DeleteDB() })
	if err := CmdInit(nil); err != nil {
		t.Fatal(err)
	}

	// DB B: legacy schema + corpus, migrated to head.
	dbB := fmt.Sprintf("aglog_invariant_b_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", dbB)
	cB := NewClient(LoadConfig())
	_ = cB.DeleteDB()
	t.Cleanup(func() { _ = cB.DeleteDB() })
	if err := cB.CreateDB("legacy", "invariant source"); err != nil {
		t.Fatal(err)
	}
	if err := cB.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if _, err := cB.Post([]map[string]any{
		{"@type": "Agent", "@id": "Agent/hermes", "name": "hermes"},
		{"@type": "Project", "@id": "Project/legacy", "name": "legacy"},
		{"@type": "Session", "@id": "Session/s1", "agent": "Agent/hermes",
			"project": "Project/legacy", "started_at": "2026-11-29T09:00:00Z"},
		{"@type": "Activity", "@id": "Activity/a1", "kind": "fix", "summary": "fixed parser",
			"at": "2026-11-29T10:00:00Z", "session": "Session/s1",
			"mentions": []any{}, "produced": []any{}},
	}, "tester", "legacy corpus", false); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if err := m.Apply(cB); err != nil {
			t.Fatalf("migrate %s: %v", m.ID, err)
		}
	}

	// Identical schema (canonical JSON per doc, keyed by @id).
	schemaA, err := cA.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	schemaB, err := cB.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(schemaA, schemaB) {
		t.Fatalf("schema drift between fresh init and migrate-to-head:\ninit:    %s\nmigrated: %s",
			canonicalDocs(schemaA), canonicalDocs(schemaB))
	}

	// Identical MigrationRecords (both paths write the registry records).
	recsA, err := AppliedMigrations(cA)
	if err != nil {
		t.Fatal(err)
	}
	recsB, err := AppliedMigrations(cB)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsA) != len(migrations) || len(recsB) != len(migrations) {
		t.Fatalf("records must converge on the full registry: init=%v migrated=%v", recsA, recsB)
	}
	for _, m := range migrations {
		if !recsA[m.ID] || !recsB[m.ID] {
			t.Fatalf("migration %s missing from records: init=%v migrated=%v", m.ID, recsA, recsB)
		}
	}

	// init on the migrated DB stays idempotent (re-run must succeed).
	if err := CmdInit(nil); err != nil {
		t.Fatalf("re-init on a migrated DB must succeed: %v", err)
	}
}

// --- version-skew guard (live) -------------------------------------------------

func TestInitRefusesLegacySchema(t *testing.T) {
	db := fmt.Sprintf("aglog_skew_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", db)
	c := NewClient(LoadConfig())
	_ = c.DeleteDB()
	t.Cleanup(func() { _ = c.DeleteDB() })
	if err := c.CreateDB("legacy", "skew guard"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}
	err := CmdInit(nil)
	if err == nil {
		t.Fatal("init against a pre-actor schema must refuse")
	}
	if !strings.Contains(err.Error(), "aglog migrate") {
		t.Fatalf("the refusal must point at aglog migrate, got: %v", err)
	}
	// nothing was written onto the legacy DB: the Agent class is intact and
	// no MigrationRecord/Actor classes landed.
	schema, _ := c.ListSchema()
	for _, d := range schema {
		if idOf(d) == "Actor" || idOf(d) == "MigrationRecord" {
			t.Fatalf("refused init must not have written schema docs: found %s", idOf(d))
		}
	}
}

// --- CLI surface (live) ----------------------------------------------------------

func TestCmdMigrateListAndDispatch(t *testing.T) {
	// No-args usage error and unknown id are DB-independent.
	if err := CmdMigrate(nil); err == nil {
		t.Fatal("aglog migrate with no args must be a usage error")
	}
	if err := CmdMigrate([]string{"999"}); err == nil ||
		!strings.Contains(err.Error(), "unknown migration") {
		t.Fatalf("unknown migration id must error, got: %v", err)
	}

	db := fmt.Sprintf("aglog_migrate_cli_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", db)
	c := NewClient(LoadConfig())
	_ = c.DeleteDB()
	t.Cleanup(func() { _ = c.DeleteDB() })
	if err := c.CreateDB("cli", "migrate list"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}

	// All registry entries pending on a legacy DB.
	recs, err := AppliedMigrations(c)
	if err != nil || len(recs) != 0 {
		t.Fatalf("legacy DB must have no records: %v %v", recs, err)
	}

	// Apply 001 via the CLI; re-apply is a no-op ERROR.
	if err := CmdMigrate([]string{"001"}); err != nil {
		t.Fatal(err)
	}
	err = CmdMigrate([]string{"001"})
	if err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Fatalf("re-apply after full success must be a no-op error, got: %v", err)
	}
	if err := CmdMigrate([]string{"002"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdMigrate([]string{"003"}); err != nil {
		t.Fatal(err)
	}
	recs, err = AppliedMigrations(c)
	if err != nil || len(recs) != 3 {
		t.Fatalf("all three migrations applied: %v %v", recs, err)
	}
}

// TestCmdMigrateEnforcesRegistryOrder (Task 18g fix, red-first): `aglog
// migrate <id>` must REFUSE with intent when any EARLIER registry entry is
// not yet applied — applying 002 on an unmigrated DB used to surface the
// engine's raw api:SchemaCheckFailure ('not_a_class_or_base_type Actor')
// instead. The refusal names the first pending predecessor and writes
// nothing; in-order application still succeeds end to end. Migration 003
// extends the pin: the newest entry refuses identically (the registry is
// ordered, not just pairwise).
func TestCmdMigrateEnforcesRegistryOrder(t *testing.T) {
	db := fmt.Sprintf("aglog_migrate_order_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", db)
	c := NewClient(LoadConfig())
	_ = c.DeleteDB()
	t.Cleanup(func() { _ = c.DeleteDB() })
	if err := c.CreateDB("cli", "migrate order"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(legacySchemaDocs()); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"002", "003"} {
		err := CmdMigrate([]string{id})
		if err == nil {
			t.Fatalf("applying %s on an unmigrated DB must refuse", id)
		}
		if !strings.Contains(err.Error(), "apply migration 001 first") {
			t.Fatalf("the refusal for %s must name the first pending predecessor, got: %v", id, err)
		}
		if strings.Contains(err.Error(), "SchemaCheckFailure") ||
			strings.Contains(err.Error(), "not_a_class_or_base_type") {
			t.Fatalf("the refusal must be intent, not a raw engine error: %v", err)
		}
	}

	// The refusal wrote nothing: no records, schema untouched.
	recs, err := AppliedMigrations(c)
	if err != nil || len(recs) != 0 {
		t.Fatalf("refusal must write no MigrationRecords: %v %v", recs, err)
	}
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	act := findClass(t, schema, "Activity")
	if _, ok := act["actors"]; ok {
		t.Fatalf("refusal must not touch the schema: %v", act["actors"])
	}
	con := findClass(t, schema, "Concept")
	if _, ok := con["@metadata"]; ok {
		t.Fatalf("refusal must not touch the schema: %v", con["@metadata"])
	}

	// In-order application still succeeds end to end.
	for _, id := range []string{"001", "002", "003"} {
		if err := CmdMigrate([]string{id}); err != nil {
			t.Fatal(err)
		}
	}
	recs, err = AppliedMigrations(c)
	if err != nil || len(recs) != 3 {
		t.Fatalf("in-order apply must land all three records: %v %v", recs, err)
	}
}

// --- actor resolution at log time (live) ------------------------------------------

func TestResolveActivityActors(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("actors", "resolution"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/actors", "name": "actors"},
		{"@type": "Session", "@id": "Session/s1", "actor": "Actor/hermes",
			"project": "Project/actors", "started_at": "2026-11-29T09:00:00Z"},
	}, "tester", "actor corpus", false); err != nil {
		t.Fatal(err)
	}

	// No specs: resolves to [session.actor] at write time.
	ids, err := resolveActivityActors(c, nil, "Session/s1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 || ids[0] != "Actor/hermes" {
		t.Fatalf("default resolution = [session.actor], got %v", ids)
	}

	// Bare name resolves only a pre-existing actor.
	ids, err = resolveActivityActors(c, []string{"hermes"}, "Session/s1", nil)
	if err != nil || len(ids) != 1 || ids[0] != "Actor/hermes" {
		t.Fatalf("bare existing actor: %v %v", ids, err)
	}

	// Bare UNKNOWN name is a usage error — a new actor requires the type.
	_, err = resolveActivityActors(c, []string{"jamie"}, "Session/s1", nil)
	if err == nil || !strings.Contains(err.Error(), "jamie") || !strings.Contains(err.Error(), ":") {
		t.Fatalf("bare unknown actor must be a usage error naming the type segment, got: %v", err)
	}

	// name:type creates a new actor with explicit provenance.
	ids, err = resolveActivityActors(c, []string{"jamie:human"}, "Session/s1", nil)
	if err != nil || len(ids) != 1 || ids[0] != "Actor/jamie" {
		t.Fatalf("name:type creation: %v %v", ids, err)
	}
	jamie, found, _ := c.GetOne("Actor/jamie")
	if !found || str(jamie, "actor_type") != "human" {
		t.Fatalf("new actor must carry the explicit type: %v", jamie)
	}

	// Repeatable: a pair-work set resolves in order.
	ids, err = resolveActivityActors(c, []string{"hermes", "jamie:human"}, "Session/s1", nil)
	if err != nil || len(ids) != 2 || ids[0] != "Actor/hermes" || ids[1] != "Actor/jamie" {
		t.Fatalf("repeatable specs: %v %v", ids, err)
	}

	// Invalid type values are refused before any write.
	for _, bad := range []string{"x:robot", "jamie:"} {
		if _, err := resolveActivityActors(c, []string{bad}, "Session/s1", nil); err == nil ||
			!strings.Contains(err.Error(), "actor_type") {
			t.Fatalf("invalid actor spec %q must fail before any write: %v", bad, err)
		}
	}
	if _, found, _ := c.GetOne("Actor/x"); found {
		t.Fatal("invalid spec must not have created an actor")
	}
}

// --- actor_type is queryable at the DB level (live) ---------------------------

func TestActorTypeQuery(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("actors", "type query"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Actor", "@id": "Actor/jamie", "name": "jamie", "actor_type": "human"},
	}, "tester", "typed actors", false); err != nil {
		t.Fatal(err)
	}
	// The type query: bind the data property, unify with the typed constant
	// (the woqlAtAfter pattern — a Value variable bound by Triple, compared
	// as a typed DataValue).
	bindings, err := c.Woql(woqlAnd(
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Actor")),
		woqlTriple(woqlNodeVar("A"), woqlNodeConst("actor_type"), woqlValueVar("T")),
		woqlEquals(woqlDataVar("T"), woqlDataValue("xsd:string", "human")),
	))
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || woqlNodeString(bindings[0]["A"]) != "Actor/jamie" {
		t.Fatalf("actor_type=human query must hit exactly Actor/jamie: %+v", bindings)
	}
}

// --- clone-rehearsal gate (env-gated; Task 18g) -------------------------------
//
// The live-migration rehearsal runs this against a FRESH CLONE of
// admin/agentlog after `aglog migrate 001` + `002`:
//
//	AGLOG_REHEARSAL_DB=admin/<clone> go test ./internal/ -run TestRehearsalGate -v
//
// It asserts the two convergence gates: the migrated clone's schema equals
// SchemaDocs() exactly (the verbose dry-run schema is the same listing), and
// the MigrationRecords cover the registry. Skipped otherwise — never part of
// the normal suite.
func TestRehearsalGate(t *testing.T) {
	db := os.Getenv("AGLOG_REHEARSAL_DB")
	if db == "" {
		t.Skip("rehearsal gate: set AGLOG_REHEARSAL_DB=admin/<clone> to run")
	}
	cfg := LoadConfig()
	cfg.DB = db
	c := NewClient(cfg)
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(schema, SchemaDocs()) {
		t.Fatalf("migrated clone schema != SchemaDocs():\nclone:    %s\nexpected: %s",
			canonicalDocs(schema), canonicalDocs(SchemaDocs()))
	}
	recs, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if !recs[m.ID] {
			t.Fatalf("migration %s missing from the clone's records: %v", m.ID, recs)
		}
	}
	t.Logf("rehearsal gate PASS: schema == SchemaDocs(), records = %v", recs)
}

// --- session start --actor (live) -------------------------------------------------

func TestSessionStartActorFlags(t *testing.T) {
	setupCmdDB(t)
	// --actor replaces --agent; default --actor-type agent.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Actor Session"}); err != nil {
		t.Fatal(err)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state not written: %v %v", found, err)
	}
	if st.Actor != "hermes" {
		t.Fatalf("state must carry the actor name: %+v", st)
	}
	c := NewClient(LoadConfig())
	sess, _, _ := c.GetOne(st.SessionID)
	if str(sess, "actor") != "Actor/hermes" {
		t.Fatalf("session must link actor: %v", sess)
	}
	hermes, _, _ := c.GetOne("Actor/hermes")
	if str(hermes, "actor_type") != "agent" {
		t.Fatalf("default actor_type must be agent: %v", hermes)
	}

	// --actor-type human: the whitelist value lands on the actor.
	if err := CmdSession([]string{"start", "--actor", "jamie", "--actor-type", "human",
		"--project", "Actor Session"}); err != nil {
		t.Fatal(err)
	}
	jamie, found, _ := c.GetOne("Actor/jamie")
	if !found || str(jamie, "actor_type") != "human" {
		t.Fatalf("human actor: %v", jamie)
	}

	// Invalid --actor-type fails BEFORE the DB (the --outcome pattern).
	before, _ := c.Actors()
	err = CmdSession([]string{"start", "--actor", "bogus", "--actor-type", "robot", "--project", "Nope"})
	if err == nil || !strings.Contains(err.Error(), "actor_type") || !strings.Contains(err.Error(), "robot") {
		t.Fatalf("invalid --actor-type must fail naming the value and whitelist, got: %v", err)
	}
	after, _ := c.Actors()
	if len(after) != len(before) {
		t.Fatalf("invalid actor-type must not write (fail-before-DB): %d -> %d", len(before), len(after))
	}
	sessions, _ := c.Sessions()
	for _, s := range sessions {
		if s.ProjectID() == "Project/nope" {
			t.Fatal("invalid actor-type must not have started a session")
		}
	}

	// Missing --actor is a usage error.
	if err := CmdSession([]string{"start", "--project", "No Actor"}); err == nil {
		t.Fatal("session start without --actor must fail")
	}
}

// --- log --actor (live) -------------------------------------------------------------

func TestLogActorFlag(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Actor Log"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())

	// No --actor: the activity carries actors=[session.actor] EXPLICITLY —
	// every stored activity is self-describing.
	if err := CmdLog([]string{"--kind", "investigate", "--summary", "default actor"}); err != nil {
		t.Fatal(err)
	}
	acts, err := c.Activities()
	if err != nil || len(acts) != 1 {
		t.Fatalf("activities: %v %v", acts, err)
	}
	if got := acts[0].Actors(); len(got) != 1 || got[0] != "Actor/hermes" {
		t.Fatalf("default actors must be written explicitly, got %v", got)
	}

	// Deviating attribution: --actor jamie:human at log time.
	if err := CmdLog([]string{"--kind", "decide", "--summary", "pair decision",
		"--actor", "jamie:human"}); err != nil {
		t.Fatal(err)
	}
	acts, _ = c.Activities()
	if len(acts) != 2 {
		t.Fatalf("second activity missing: %d", len(acts))
	}
	deviant := acts[1]
	if got := deviant.Actors(); len(got) != 1 || got[0] != "Actor/jamie" {
		t.Fatalf("deviating activity actors: %v", got)
	}

	// Bare existing name resolves; bare unknown is a usage error, and
	// nothing is recorded on the refusal.
	before, _ := c.Activities()
	if err := CmdLog([]string{"--kind", "verify", "--summary", "by jamie", "--actor", "jamie"}); err != nil {
		t.Fatalf("bare existing actor must resolve: %v", err)
	}
	err = CmdLog([]string{"--kind", "verify", "--summary", "ghost", "--actor", "ghost"})
	if err == nil || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("bare unknown actor must error naming it, got: %v", err)
	}
	after, _ := c.Activities()
	if len(after) != len(before)+1 {
		t.Fatalf("refused log must not record: %d -> %d", len(before), len(after))
	}

	// Repeatable pair set.
	if err := CmdLog([]string{"--kind", "implement", "--summary", "pair work",
		"--actor", "hermes", "--actor", "jamie:human"}); err != nil {
		t.Fatal(err)
	}
	acts, _ = c.Activities()
	last := acts[len(acts)-1]
	if got := last.Actors(); len(got) != 2 || got[0] != "Actor/hermes" || got[1] != "Actor/jamie" {
		t.Fatalf("repeatable --actor set: %v", got)
	}
}
