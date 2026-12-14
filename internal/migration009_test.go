package internal

// Migration 009 — Concept.parent hierarchy (concept-curation proposal
// Phase A, 2026-12-10). Conformance tests, executable acceptance
// (M009-AC-1..9 in spec/desktop-app.md §4):
//
//   M009-AC-1  canonical schema carries Concept.parent opt(Concept)
//   M009-AC-2  registry order: 009 follows 008; historical schema
//              projection (008 shape) has NO Concept.parent
//   M009-AC-3  dry-run simulates the class-doc PUT (1 schema op on a
//              pre-009 DB, 0 at head), writes nothing
//   M009-AC-4  apply is state-checked + idempotent: the PUT lands
//              parent (preserving the @metadata.embedding block), the
//              record lands only after the schema read-back, re-run is
//              a no-op
//   M009-AC-5  the edge is curatable end to end: CLI + MCP
//              aglog_link roundtrip, single-valued replace, and the
//              invalid shape (Concept parent Session) is refused by the
//              engine schema check with zero writes
//   M009-AC-6  read-side projection: parseConcept carries parent,
//              BuildGraph renders the Concept→Concept parent link
//   M009-AC-7  project-scope ancestor closure: an in-scope concept
//              pulls its whole parent chain into the project view
//              (two-project fixture, no cross-project leak, no
//              reverse leak)
//   M009-AC-8  review orphan rule v3: a concept with children is not an
//              orphan; childless unmentioned concepts still are; the
//              reference query + pinned version move together
//   M009-AC-9  MCP parity: aglog_link description teaches the Concept
//              parent semantics; live tool calls cover valid + invalid

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// --- M009-AC-1: canonical schema ---------------------------------------------

func TestSchema009ConceptParent(t *testing.T) {
	docs := SchemaDocs()
	concept := findClass(t, docs, "Concept")
	if !isOptional(concept["parent"], "Concept") {
		t.Fatalf("Concept.parent must be Optional Concept: %v", concept["parent"])
	}
	// The migration-003 embedding block must ride the same doc untouched.
	if _, ok := concept["@metadata"]; !ok {
		t.Fatal("Concept @metadata.embedding must stay on the class doc")
	}
}

// --- M009-AC-2: registry + historical shape -----------------------------------

func TestMigration009Registered(t *testing.T) {
	idx := -1
	for i, m := range migrations {
		if m.ID == "009" {
			idx = i
		}
	}
	if idx == -1 {
		t.Fatal("migration 009 must be registered")
	}
	if migrations[idx-1].ID != "008" {
		t.Fatalf("migration 009 must follow 008, predecessor: %s", migrations[idx-1].ID)
	}
	m, ok := migrationByID("009")
	if !ok || m.ID != "009" || m.Description == "" {
		t.Fatalf("migrationByID(009): %+v ok=%v", m, ok)
	}
}

// schema009As008Local renders the canonical head schema back to its 008
// shape: the Concept class doc without migration 009's parent property.
// It is the realistic 008 starting point for migration-009 tests.
func schema009As008Local(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range SchemaDocs() {
		if idOf(d) == "Concept" {
			delete(d, "parent")
		}
		out = append(out, d)
	}
	return out
}

func TestSchema009Historical008Shape(t *testing.T) {
	docs := schema009As008Local(t)
	concept := findClass(t, docs, "Concept")
	if _, ok := concept["parent"]; ok {
		t.Fatal("the 008 historical shape must NOT carry Concept.parent")
	}
	if _, ok := concept["@metadata"]; !ok {
		t.Fatal("the 008 historical shape keeps the @metadata block")
	}
}

// setupMigration009At008 creates a canonical-008 DB with records 001-008,
// optional seed documents, and returns the client.
func setupMigration009At008(t *testing.T, seed []map[string]any) *Client {
	t.Helper()
	c := testClient(t)
	if err := c.CreateDB("aglog migration 009", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema009As008Local(t)); err != nil {
		t.Fatal(err)
	}
	if len(seed) > 0 {
		if _, err := c.Post(seed, "tester", "seed 008 corpus", false); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range migrations {
		if m.ID == "009" {
			break
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// --- M009-AC-3/AC-4: dry-run + apply ------------------------------------------

func TestMigration009DryRun(t *testing.T) {
	c := setupMigration009At008(t, nil)
	schemaBefore, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	dry, err := migration009.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 {
		t.Fatalf("009 touches no instance data: %d", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 1 {
		t.Fatalf("dry-run on a 008 DB must report exactly the Concept class doc: %d", dry.SchemaOperations)
	}
	if !schemaDocsEqual(dry.PostSchema, SchemaDocs()) {
		t.Fatalf("dry-run post-schema != canonical:\n%s", canonicalDocs(dry.PostSchema))
	}
	// Dry-run writes nothing.
	schemaAfter, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(schemaBefore, schemaAfter) {
		t.Fatal("dry-run changed the schema")
	}
	if _, found, _ := c.GetOne("MigrationRecord/009"); found {
		t.Fatal("dry-run must not write the record")
	}

	// At head the dry-run is a zero-op.
	c2 := testClient(t)
	if err := c2.CreateDB("aglog migration 009 head", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c2.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	dryHead, err := migration009.DryRun(c2)
	if err != nil {
		t.Fatal(err)
	}
	if dryHead.SchemaOperations != 0 {
		t.Fatalf("dry-run at head must be a no-op: %d", dryHead.SchemaOperations)
	}
}

func TestMigration009ApplyAndIdempotency(t *testing.T) {
	c := setupMigration009At008(t, nil)
	if err := migration009.Apply(c); err != nil {
		t.Fatalf("apply migration 009: %v", err)
	}
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !isOptional(findClass(t, schema, "Concept")["parent"], "Concept") {
		t.Fatalf("apply must land Concept.parent: %v", findClass(t, schema, "Concept"))
	}
	if _, ok := findClass(t, schema, "Concept")["@metadata"]; !ok {
		t.Fatal("apply must preserve the @metadata.embedding block")
	}
	rec, found, err := c.GetOne("MigrationRecord/009")
	if err != nil || !found {
		t.Fatalf("MigrationRecord/009 missing: found=%v err=%v", found, err)
	}
	if str(rec, "id") != "009" {
		t.Fatalf("record id: %+v", rec)
	}

	// Idempotent re-run: no schema change, no second record, no error.
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if err := migration009.Apply(c); err != nil {
		t.Fatalf("re-apply must succeed: %v", err)
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("re-apply changed the schema")
	}
}

// --- M009-AC-6: read-side projection ------------------------------------------

func TestConceptParentParseAndGraphProjection(t *testing.T) {
	c := parseConcept(map[string]any{"@id": "Concept/child", "label": "child", "parent": "Concept/root"})
	if c.ParentID() != "Concept/root" {
		t.Fatalf("parseConcept parent: %q", c.ParentID())
	}
	if c.Raw()["parent"] != "Concept/root" {
		t.Fatalf("Concept.Raw must round-trip parent: %v", c.Raw())
	}
	bare := parseConcept(map[string]any{"@id": "Concept/bare", "label": "bare"})
	if bare.ParentID() != "" {
		t.Fatalf("absent parent must stay empty: %q", bare.ParentID())
	}
	if _, ok := bare.Raw()["parent"]; ok {
		t.Fatalf("absent parent must stay absent in Raw: %v", bare.Raw())
	}

	sessions := []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/a"})}
	activities := []Activity{parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "s", "at": "2026-12-10T10:00:00Z", "session": "Session/s1",
		"mentions": []any{"Concept/child"}})}
	concepts := []Concept{c, bare, parseConcept(map[string]any{"@id": "Concept/root", "label": "root"})}
	g := BuildGraph(nil, nil, sessions, activities, nil, concepts, nil, nil, nil)
	if !hasGraphLink(t, g, "Concept/child", "parent", "Concept/root") {
		t.Fatalf("BuildGraph must render the Concept→Concept parent link: %+v", g.Links)
	}
}

// hasGraphLink reports whether g carries the exact edge.
func hasGraphLink(t *testing.T, g GraphJSON, source, rel, target string) bool {
	t.Helper()
	for _, l := range g.Links {
		if l.Source == source && l.Rel == rel && l.Target == target {
			return true
		}
	}
	return false
}

// hasGraphNode reports whether g carries the node id.
func hasGraphNode(t *testing.T, g GraphJSON, id string) bool {
	t.Helper()
	for _, n := range g.Nodes {
		if n.ID == id {
			return true
		}
	}
	return false
}

// --- M009-AC-5: CLI + MCP link roundtrip --------------------------------------

func TestConceptParentLinkRoundTrip(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{
		{"@type": "Concept", "@id": "Concept/child", "label": "child"},
		{"@type": "Concept", "@id": "Concept/root", "label": "root"},
		{"@type": "Concept", "@id": "Concept/other-root", "label": "other root"},
		{"@type": "Actor", "@id": "Actor/jamie", "name": "jamie", "actor_type": "human"},
		{"@type": "Session", "@id": "Session/s1", "actor": "Actor/jamie"},
	}, "tester", "seed concepts", false); err != nil {
		t.Fatal(err)
	}

	// CLI: link + single-valued replace.
	if res, err := ApplyLink(c, "Concept/child", "parent", "Concept/root", "tester"); err != nil || res != "linked" {
		t.Fatalf("first link: res=%q err=%v", res, err)
	}
	doc, _, _ := c.GetOne("Concept/child")
	if str(doc, "parent") != "Concept/root" {
		t.Fatalf("parent edge not stored: %v", doc)
	}
	if res, err := ApplyLink(c, "Concept/child", "parent", "Concept/other-root", "tester"); err != nil || res != "linked" {
		t.Fatalf("replace link: res=%q err=%v", res, err)
	}
	doc, _, _ = c.GetOne("Concept/child")
	if str(doc, "parent") != "Concept/other-root" {
		t.Fatalf("single-valued parent must be replaced: %v", doc)
	}

	// Invalid shape: Concept parent Session must fail the engine schema
	// check with zero writes.
	if _, err := ApplyLink(c, "Concept/root", "parent", "Session/s1", "tester"); err == nil {
		t.Fatal("Concept parent Session must be refused by the schema check")
	}
	doc, _, _ = c.GetOne("Concept/root")
	if _, ok := doc["parent"]; ok {
		t.Fatalf("refused link must write nothing: %v", doc)
	}

	// MCP parity: the same edge through the tool + the same refusal.
	cs := newMCPSession(t)
	out := mcpCall(t, cs, "aglog_link", map[string]any{
		"subject": "Concept/child", "predicate": "parent", "object": "Concept/root"})
	if !strings.Contains(strings.ToLower(mcpResultText(t, out)), "linked") {
		t.Fatalf("MCP link output: %v", out)
	}
	doc, _, _ = c.GetOne("Concept/child")
	if str(doc, "parent") != "Concept/root" {
		t.Fatalf("MCP link not stored: %v", doc)
	}
	mcpExpectError(t, cs, "aglog_link", map[string]any{
		"subject": "Concept/root", "predicate": "parent", "object": "Session/s1"}, "instance_not_of_class")
	doc, _, _ = c.GetOne("Concept/root")
	if _, ok := doc["parent"]; ok {
		t.Fatalf("refused MCP link must write nothing: %v", doc)
	}
}

// --- M009-AC-7: project-scope ancestor closure ---------------------------------

// seedConceptScopeCorpus seeds two projects: A's activity mentions
// Concept/leaf, whose parent chain runs leaf→mid→root; B's activity
// mentions Concept/b-leaf, whose parent is Concept/b-root. No other
// cross-links exist.
func seedConceptScopeCorpus(t *testing.T, c *Client) {
	t.Helper()
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "jamie", "actor_type": "human"},
		{"@type": "Project", "@id": "Project/a", "name": "A"},
		{"@type": "Project", "@id": "Project/b", "name": "B"},
		{"@type": "Session", "@id": "Session/sa", "actor": "Actor/jamie", "project": "Project/a"},
		{"@type": "Session", "@id": "Session/sb", "actor": "Actor/jamie", "project": "Project/b"},
		{"@type": "Activity", "@id": "Activity/aa", "kind": "fix", "summary": "a work",
			"at": "2026-12-10T10:00:00Z", "session": "Session/sa", "mentions": []any{"Concept/leaf"}},
		{"@type": "Activity", "@id": "Activity/ab", "kind": "fix", "summary": "b work",
			"at": "2026-12-10T11:00:00Z", "session": "Session/sb", "mentions": []any{"Concept/b-leaf"}},
		{"@type": "Concept", "@id": "Concept/leaf", "label": "leaf", "parent": "Concept/mid"},
		{"@type": "Concept", "@id": "Concept/mid", "label": "mid", "parent": "Concept/root"},
		{"@type": "Concept", "@id": "Concept/root", "label": "root"},
		{"@type": "Concept", "@id": "Concept/b-leaf", "label": "b leaf", "parent": "Concept/b-root"},
		{"@type": "Concept", "@id": "Concept/b-root", "label": "b root"},
	}
	if _, err := c.Post(docs, "tester", "seed scope corpus", false); err != nil {
		t.Fatal(err)
	}
}

func TestConceptParentScopeClosure(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog concept parent scope", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	seedConceptScopeCorpus(t, c)

	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/a"})
	if err != nil {
		t.Fatal(err)
	}
	// Project A: the mentioned leaf plus its whole ancestor chain.
	for _, id := range []string{"Concept/leaf", "Concept/mid", "Concept/root"} {
		if !hasGraphNode(t, g, id) {
			t.Fatalf("project A must pull the ancestor chain: %s missing from %v", id, g.Nodes)
		}
	}
	if !hasGraphLink(t, g, "Concept/leaf", "parent", "Concept/mid") ||
		!hasGraphLink(t, g, "Concept/mid", "parent", "Concept/root") {
		t.Fatalf("project A must render the parent chain: %+v", g.Links)
	}
	// No leak: B's concepts stay out of A's view.
	for _, id := range []string{"Concept/b-leaf", "Concept/b-root", "Activity/ab", "Session/sb"} {
		if hasGraphNode(t, g, id) {
			t.Fatalf("project A leaked %s", id)
		}
	}

	// Project B: its own chain, no reverse leak of A's.
	gb, err := FetchGraph(c, GraphOptions{ProjectID: "Project/b"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Concept/b-leaf", "Concept/b-root"} {
		if !hasGraphNode(t, gb, id) {
			t.Fatalf("project B must include its chain: %s missing", id)
		}
	}
	for _, id := range []string{"Concept/leaf", "Concept/mid", "Concept/root"} {
		if hasGraphNode(t, gb, id) {
			t.Fatalf("project B leaked %s", id)
		}
	}

	// All-Projects stays unconditional: everything present.
	ga, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Concept/leaf", "Concept/mid", "Concept/root", "Concept/b-leaf", "Concept/b-root"} {
		if !hasGraphNode(t, ga, id) {
			t.Fatalf("all-projects must include %s", id)
		}
	}
}

// resolveConceptParentClosure is constant-round-trip (2 queries) and its
// BFS is cycle-safe: a parent cycle must not hang the scope resolution.
func TestConceptParentClosureCycleSafe(t *testing.T) {
	seedBindings := []map[string]any{
		{"Seed": "Concept/leaf"},
	}
	edgeBindings := []map[string]any{
		{"Child": "Concept/leaf", "Parent": "Concept/mid"},
		{"Child": "Concept/mid", "Parent": "Concept/root"},
		// The cycle: root's parent points back at leaf.
		{"Child": "Concept/root", "Parent": "Concept/leaf"},
		// An edge off the seed reach must never be visited.
		{"Child": "Concept/other", "Parent": "Concept/leaf"},
	}
	fake := func(query map[string]any, ref string) ([]map[string]any, error) {
		// The seed query carries the Or of the direct relation nested in
		// its conjunction; the edges query is a plain conjunction.
		isSeed := false
		if and, ok := query["and"].([]map[string]any); ok {
			for _, cond := range and {
				if _, ok := cond["or"]; ok {
					isSeed = true
				}
			}
		}
		if isSeed {
			return seedBindings, nil
		}
		return edgeBindings, nil
	}
	closure, err := resolveConceptParentClosureWith(fake, "Project/a", "")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Concept/leaf", "Concept/mid", "Concept/root"}
	if !reflect.DeepEqual(closure, want) {
		t.Fatalf("cycle-safe closure must be exactly the seed chain: %v", closure)
	}
}

// --- M009-AC-8: review orphan rule v3 -------------------------------------------

func TestReviewOrphanConceptParentRule(t *testing.T) {
	if ReviewQueryVersion != 3 {
		t.Fatalf("the orphan-rule change must bump the pinned query version: %d", ReviewQueryVersion)
	}
	// The reference query carries the has-children negation.
	encoded := ReviewQueryJSON()
	if !strings.Contains(encoded, "parent") {
		t.Fatal("orphanConceptQuery must negate child parent edges")
	}

	concepts := []Concept{
		parseConcept(map[string]any{"@id": "Concept/umbrella", "label": "umbrella"}),
		parseConcept(map[string]any{"@id": "Concept/child-a", "label": "child a", "parent": "Concept/umbrella"}),
		parseConcept(map[string]any{"@id": "Concept/child-b", "label": "child b", "parent": "Concept/umbrella"}),
		parseConcept(map[string]any{"@id": "Concept/lonely", "label": "lonely"}),
	}
	activities := []Activity{parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "mentions child", "at": "2026-12-10T10:00:00Z", "session": "Session/s1",
		"mentions": []any{"Concept/child-a"}})}
	data := FindingsFromDocs(nil, nil, activities, nil, concepts, time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC), 7)
	var orphans []string
	for _, d := range data {
		if d.Kind == KindOrphanConcept {
			orphans = append(orphans, d.Subject)
		}
	}
	// umbrella has zero mentions but two children — NOT an orphan.
	// child-a is mentioned; child-b is unmentioned but childless — orphan.
	// lonely is unmentioned and childless — orphan.
	wantOrphans := []string{"Concept/child-b", "Concept/lonely"}
	if !reflect.DeepEqual(orphans, wantOrphans) {
		t.Fatalf("orphan rule v3: got %v want %v", orphans, wantOrphans)
	}
}

// --- M009-AC-9: MCP description parity ------------------------------------------

func TestMCPLinkDescriptionConceptParent(t *testing.T) {
	cs := newMCPSession(t)
	res, err := cs.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var desc string
	for _, tool := range res.Tools {
		if tool.Name == "aglog_link" {
			desc = tool.Description
		}
	}
	if desc == "" {
		t.Fatal("aglog_link tool not found")
	}
	if !strings.Contains(desc, "Concept") || !strings.Contains(desc, "parent") {
		t.Fatalf("aglog_link description must teach the Concept parent semantics: %q", desc)
	}
}
