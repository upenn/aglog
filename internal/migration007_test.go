package internal

import (
	"errors"
	"strings"
	"testing"
)

// schema008As007Local renders the canonical head schema back to its 007 shape:
// migration 008's four classes and Actor.instance_of are removed, and
// migration 009's Concept.parent is removed too — the projections must stay
// as-of-007 (explicit removal is the convention; otherwise a later migration
// silently changes what the older migrations "see", exactly the leak the
// 009 review found). It is the realistic 007 starting/ending point for
// migration-007 tests now that head carries 009.
func schema008As007Local(t *testing.T) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range SchemaDocs() {
		switch idOf(d) {
		case "Provider", "Model", "ModelUsage", "AgentHarness":
			continue
		case "Actor":
			delete(d, "instance_of")
		case "Concept":
			delete(d, "parent")
		}
		out = append(out, d)
	}
	return out
}

// schema007As006 renders the canonical head schema back to its 006 shape:
// the legacy Artifact.path (007 renames it) and no migration-007 or
// migration-008 properties/classes.
func schema007As006(t *testing.T) []map[string]any {
	t.Helper()
	docs := schema008As007Local(t)
	for _, d := range docs {
		switch idOf(d) {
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
	}
	return docs
}

func TestSchemaArtifactFlexibleDocs(t *testing.T) {
	var artifact, activity, knowledge map[string]any
	for _, d := range SchemaDocs() {
		switch idOf(d) {
		case "Artifact":
			artifact = d
		case "Activity":
			activity = d
		case "Knowledge":
			knowledge = d
		}
	}
	if artifact == nil || activity == nil || knowledge == nil {
		t.Fatal("Artifact/Activity/Knowledge class missing from SchemaDocs")
	}
	if _, legacy := artifact["path"]; legacy {
		t.Fatal("head schema must not carry the legacy Artifact.path")
	}
	if artifact["locator"] != "xsd:string" {
		t.Fatalf("Artifact.locator must be required xsd:string: %v", artifact["locator"])
	}
	if !isOptional(artifact["label"], "xsd:string") {
		t.Fatalf("Artifact.label must be Optional xsd:string: %v", artifact["label"])
	}
	if !isOptional(artifact["properties"], "sys:JSON") {
		t.Fatalf("Artifact.properties must be Optional sys:JSON: %v", artifact["properties"])
	}
	if !isSet(artifact["references"], "Artifact") {
		t.Fatalf("Artifact.references must be Set<Artifact>: %v", artifact["references"])
	}
	if !isOptional(artifact["part_of"], "Artifact") {
		t.Fatalf("Artifact.part_of must be Optional<Artifact>: %v", artifact["part_of"])
	}
	if !isSet(activity["references"], "Artifact") {
		t.Fatalf("Activity.references must be Set<Artifact>: %v", activity["references"])
	}
	if !isSet(knowledge["references"], "Artifact") {
		t.Fatalf("Knowledge.references must be Set<Artifact>: %v", knowledge["references"])
	}
	// The flexible envelope stays identifier-shaped: UNEMBEDDED (the
	// thin-type rule, TestSchemaEmbeddingCoverage).
	if _, ok := artifact["@metadata"]; ok {
		t.Fatalf("Artifact must stay unembedded: %v", artifact["@metadata"])
	}
}

// TestMigration007FlexibleArtifact is the live migration gate:
// dry-run → apply → data preserved → idempotent re-apply → migrated schema
// identical to a fresh ApplySchema(SchemaDocs()).
func TestMigration007FlexibleArtifact(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 007", "flexible artifact"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema007As006(t)); err != nil {
		t.Fatal(err)
	}
	// A legacy artifact with a value only in `path` — the MoveClassProperty
	// must carry the instance data to `locator`.
	if _, err := c.Post([]map[string]any{{
		"@type": "Artifact", "@id": "Artifact/legacy", "path": "s3://bucket/x",
		"kind": "data", "at": "2026-12-08T00:00:00Z",
	}}, "tester", "seed legacy artifact", false); err != nil {
		t.Fatal(err)
	}

	m, ok := migrationByID("007")
	if !ok {
		t.Fatal("migrationByID(007) not found")
	}
	dry, err := m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 1 {
		t.Fatalf("MoveClassProperty must report the legacy artifact as one instance operation, got %d", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 7 {
		t.Fatalf("schema_operations = %d, want 7 (move + 6 property additions)", dry.SchemaOperations)
	}
	if !schemaDocsEqual(dry.PostSchema, schema008As007Local(t)) {
		t.Fatalf("dry-run post-schema != canonical 007:\n%s\nwant:\n%s",
			canonicalDocs(dry.PostSchema), canonicalDocs(schema008As007Local(t)))
	}

	if err := m.Apply(c); err != nil {
		t.Fatal(err)
	}
	doc, found, err := c.GetOne("Artifact/legacy")
	if err != nil || !found {
		t.Fatalf("legacy artifact missing after migration: found=%v err=%v", found, err)
	}
	if _, legacy := doc["path"]; legacy {
		t.Fatalf("legacy path survived the move: %v", doc)
	}
	if str(doc, "locator") != "s3://bucket/x" {
		t.Fatalf("MoveClassProperty lost the locator value: %v", doc)
	}
	if str(doc, "kind") != "data" || str(doc, "at") != "2026-12-08T00:00:00Z" {
		t.Fatalf("migration changed unrelated artifact fields: %v", doc)
	}
	// Idempotent re-apply: state-checked skip + existing record.
	if err := m.Apply(c); err != nil {
		t.Fatalf("re-applying 007 must be a no-op: %v", err)
	}
	dry, err = m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 || dry.SchemaOperations != 0 {
		t.Fatalf("007 on head must preview zero operations, got instance=%d schema=%d",
			dry.InstanceOperations, dry.SchemaOperations)
	}
	// Fresh init and migrated DB converge on the identical schema.
	fresh := testClient(t)
	if err := fresh.CreateDB("aglog migration 007 fresh", "fresh head schema"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.ApplySchema(schema008As007Local(t)); err != nil {
		t.Fatal(err)
	}
	migratedSchema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	freshSchema, err := fresh.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(migratedSchema, freshSchema) {
		t.Fatalf("migrated schema != fresh schema:\n%s\nwant:\n%s",
			canonicalDocs(migratedSchema), canonicalDocs(freshSchema))
	}
}

func isSet(v any, class string) bool {
	m, ok := v.(map[string]any)
	return ok && m["@type"] == "Set" && m["@class"] == class
}

// TestMigration007CanonicalShapeChecks pins the hardening: presence is
// not enough — every migration-007 property must have the exact
// type/cardinality, and a wrong-shape locator/properties schema must
// neither report migrated nor produce a zero-op plan.
func TestMigration007CanonicalShapeChecks(t *testing.T) {
	head := schema008As007Local(t)
	if !schemaHas007(head) {
		t.Fatal("canonical head schema must satisfy schemaHas007")
	}
	ops, err := migration007OpsFor(head)
	if err != nil {
		t.Fatalf("canonical head schema must need no ops: %v", err)
	}
	if len(ops) != 0 {
		t.Fatalf("canonical head schema must need zero ops, got %d", len(ops))
	}

	cases := []struct {
		name   string
		mutate func(artifact, activity, knowledge map[string]any)
	}{
		{
			name: "locator optional instead of required",
			mutate: func(a, _, _ map[string]any) {
				a["locator"] = map[string]any{"@type": "Optional", "@class": "xsd:string"}
			},
		},
		{
			name: "properties wrong type",
			mutate: func(a, _, _ map[string]any) {
				a["properties"] = "xsd:string"
			},
		},
		{
			name: "properties wrong cardinality",
			mutate: func(a, _, _ map[string]any) {
				a["properties"] = map[string]any{"@type": "Set", "@class": "sys:JSON"}
			},
		},
		{
			name: "artifact references wrong cardinality",
			mutate: func(a, _, _ map[string]any) {
				a["references"] = map[string]any{"@type": "Optional", "@class": "Artifact"}
			},
		},
		{
			name: "activity references wrong class",
			mutate: func(_, act, _ map[string]any) {
				act["references"] = map[string]any{"@type": "Set", "@class": "Concept"}
			},
		},
		{
			name: "knowledge references missing",
			mutate: func(_, _, k map[string]any) {
				delete(k, "references")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := schema008As007Local(t)
			artifact := schemaClass(schema, "Artifact")
			activity := schemaClass(schema, "Activity")
			knowledge := schemaClass(schema, "Knowledge")
			tc.mutate(artifact, activity, knowledge)
			if schemaHas007(schema) {
				t.Fatal("incomplete/wrong-shape schema must not report migration 007 as applied")
			}
			ops, err := migration007OpsFor(schema)
			if tc.name == "knowledge references missing" {
				// An absent property is a normal migration case: it must
				// produce the CreateClassProperty op, not a zero-op plan.
				if err != nil {
					t.Fatalf("missing property must be repairable by a create op: %v", err)
				}
				if len(ops) != 1 {
					t.Fatalf("missing Knowledge.references must yield exactly one create op, got %d", len(ops))
				}
				return
			}
			if err == nil {
				t.Fatalf("wrong-shape schema must not produce a zero-op/success plan, got %d ops", len(ops))
			}
		})
	}
}

// TestMigration007VerificationFailureLeavesNoRecord injects a failing
// post-apply verification: the real native migration lands, but the
// MigrationRecord must NOT be written.
func TestMigration007VerificationFailureLeavesNoRecord(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 007 verify", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema007As006(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{{
		"@type": "Artifact", "@id": "Artifact/legacy", "path": "s3://bucket/x",
		"kind": "data", "at": "2026-12-08T00:00:00Z",
	}}, "tester", "seed legacy artifact", false); err != nil {
		t.Fatal(err)
	}

	injected := errors.New("injected verification failure")
	err := applyMigration007(c, func(*Client, map[string]string) error { return injected })
	if !errors.Is(err, injected) {
		t.Fatalf("apply error = %v, want the injected verification failure", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/007"); err != nil || found {
		t.Fatalf("verification failure must leave no MigrationRecord/007: found=%v err=%v", found, err)
	}
	// The native migration itself landed (data preserved) — only the
	// honest-record gate failed.
	doc, found, err := c.GetOne("Artifact/legacy")
	if err != nil || !found {
		t.Fatalf("legacy artifact missing: found=%v err=%v", found, err)
	}
	if str(doc, "locator") != "s3://bucket/x" {
		t.Fatalf("locator was not preserved: %v", doc)
	}
	if _, legacy := doc["path"]; legacy {
		t.Fatalf("legacy path survived: %v", doc)
	}
}

// TestVerifyMigration007AppliedDetectsLocatorLoss exercises the
// preservation check directly: a stored locator that differs from the
// pre-migration snapshot must fail verification.
func TestVerifyMigration007AppliedDetectsLocatorLoss(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 007 locator check", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema008As007Local(t)); err != nil {
		t.Fatal(err)
	}
	id := ArtifactID("s3://bucket/y")
	if _, err := c.Post([]map[string]any{{
		"@type": "Artifact", "@id": id, "locator": "s3://bucket/y", "at": nowUTC(),
	}}, "tester", "seed artifact", false); err != nil {
		t.Fatal(err)
	}
	if err := verifyMigration007Applied(c, map[string]string{id: "s3://bucket/y"}); err != nil {
		t.Fatalf("correct locator snapshot must verify: %v", err)
	}
	if err := verifyMigration007Applied(c, map[string]string{id: "s3://bucket/other"}); err == nil ||
		!strings.Contains(err.Error(), "locator") {
		t.Fatalf("mismatched locator must fail verification: %v", err)
	}
	if err := verifyMigration007Applied(c, map[string]string{"Artifact/missing": "x"}); err == nil ||
		!strings.Contains(err.Error(), "disappeared") {
		t.Fatalf("missing artifact must fail verification: %v", err)
	}
}

// TestSnapshotArtifactLocatorsIncludesEmpty pins the pre-migration
// snapshot's empty-value behavior: an empty path/locator is still a value
// the migration must preserve, so it must be in the snapshot and checked
// by verification.
func TestSnapshotArtifactLocatorsIncludesEmpty(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 007 empty snapshot", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema007As006(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{
		{"@type": "Artifact", "@id": "Artifact/empty-path", "path": "", "at": "2026-12-08T00:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/full-path", "path": "s3://bucket/x", "at": "2026-12-08T00:00:00Z"},
	}, "tester", "seed empty + non-empty paths", false); err != nil {
		t.Fatal(err)
	}
	snap, err := snapshotArtifactLocators(c)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := snap["Artifact/empty-path"]; !ok || v != "" {
		t.Fatalf("empty path must be present in the snapshot with an empty value: %v", snap)
	}
	if v := snap["Artifact/full-path"]; v != "s3://bucket/x" {
		t.Fatalf("non-empty path snapshot = %q", v)
	}

	// The normal migration preserves it and verifies it (an empty value is
	// not the same as an absent one).
	m, _ := migrationByID("007")
	if err := m.Apply(c); err != nil {
		t.Fatalf("migration with an empty locator value must verify: %v", err)
	}
	doc, found, err := c.GetOne("Artifact/empty-path")
	if err != nil || !found {
		t.Fatalf("empty-path artifact missing: found=%v err=%v", found, err)
	}
	if loc, ok := doc["locator"]; !ok || loc != "" {
		t.Fatalf("empty path must move to an empty locator, got %#v", doc["locator"])
	}
	if err := verifyMigration007Applied(c, map[string]string{"Artifact/empty-path": ""}); err != nil {
		t.Fatalf("empty locator must verify against the empty snapshot value: %v", err)
	}
	if err := verifyMigration007Applied(c, map[string]string{"Artifact/empty-path": "lost"}); err == nil {
		t.Fatal("an empty locator must not satisfy a non-empty expected value")
	}
}

// TestMigration007AlreadyStateRequiresAccept covers the crash-resume hole:
// when the schema is already 007 but the record is missing, the default
// must refuse to auto-record (the pre-migration locators are unknowable),
// and only the explicit operator flag may record after the remaining
// checks.
func TestMigration007AlreadyStateRequiresAccept(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 007 resume", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema008As007Local(t)); err != nil {
		t.Fatal(err)
	}
	// A migrated artifact (including an empty locator, which the accept
	// path's presence check must allow).
	if _, err := c.Post([]map[string]any{
		{"@type": "Artifact", "@id": ArtifactID("s3://bucket/resumed"),
			"locator": "s3://bucket/resumed", "at": nowUTC()},
		{"@type": "Artifact", "@id": "Artifact/empty-locator", "locator": "", "at": nowUTC()},
	}, "tester", "seed already-migrated artifacts", false); err != nil {
		t.Fatal(err)
	}
	// Registry order requires 001-006; no 007 record (the crash state).
	for _, m := range migrations {
		if m.ID == "007" {
			break
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)

	err := CmdMigrate([]string{"007"})
	if err == nil || !strings.Contains(err.Error(), "cannot be proven") ||
		!strings.Contains(err.Error(), "--accept-migrated-state") {
		t.Fatalf("default already-007 resume must refuse with the operator flag, got %v", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/007"); err != nil || found {
		t.Fatalf("refused resume must leave no MigrationRecord/007: found=%v err=%v", found, err)
	}

	// The explicit flag records after the checks that ARE possible.
	if err := CmdMigrate([]string{"007", "--accept-migrated-state"}); err != nil {
		t.Fatalf("accepted resume must record: %v", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/007"); err != nil || !found {
		t.Fatalf("--accept-migrated-state must write MigrationRecord/007: found=%v err=%v", found, err)
	}
}

// setupInitGateDB creates a throwaway DB with the given schema and points
// AGLOG_DB at it, so CmdInit exercises the existing-database path.
func setupInitGateDB(t *testing.T, schema []map[string]any) *Client {
	t.Helper()
	c := testClient(t)
	if err := c.CreateDB("aglog init 007 gate", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)
	return c
}

func assertNoMigration007Record(t *testing.T, c *Client) {
	t.Helper()
	if _, found, err := c.GetOne("MigrationRecord/007"); err != nil || found {
		t.Fatalf("MigrationRecord/007 must be absent: found=%v err=%v", found, err)
	}
}

func assertSchemaUnchanged(t *testing.T, c *Client, before []map[string]any) {
	t.Helper()
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatalf("init must not apply the canonical schema on a refused state:\nbefore: %s\nafter:  %s",
			canonicalDocs(before), canonicalDocs(after))
	}
}

// TestInitPre007Guard pins the intentional init guard: ApplySchema over a
// populated pre-007 database must tell the operator to run
// `aglog migrate 007`, not surface a raw engine error or seed a record.
func TestInitPre007Guard(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog init pre-007 guard", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema007As006(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Post([]map[string]any{{
		"@type": "Artifact", "@id": "Artifact/legacy", "path": "s3://bucket/x",
		"at": "2026-12-08T00:00:00Z",
	}}, "tester", "seed legacy artifact", false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "aglog migrate 007") {
		t.Fatalf("init on a populated 006 DB must instruct `aglog migrate 007`, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}

// TestInitRefusesBothPathAndLocator: an Artifact carrying both addresses is
// ambiguous — init must refuse rather than let ApplySchema silently choose
// the canonical locator (and then seed the 007 record).
func TestInitRefusesBothPathAndLocator(t *testing.T) {
	schema := schema008As007Local(t)
	schemaClass(schema, "Artifact")["path"] = "xsd:string"
	c := setupInitGateDB(t, schema)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "both path and locator") {
		t.Fatalf("init must refuse an ambiguous path+locator Artifact schema, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}

// TestInitRefusesNeitherPathNorLocator: an Artifact with neither address
// cannot be migrated by the rename — init must refuse, not overwrite.
func TestInitRefusesNeitherPathNorLocator(t *testing.T) {
	schema := schema008As007Local(t)
	delete(schemaClass(schema, "Artifact"), "locator")
	c := setupInitGateDB(t, schema)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "neither path nor locator") {
		t.Fatalf("init must refuse an Artifact schema with neither address, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}

// TestInitRefusesWrongShape007: a schema that carries 007's property names
// with the wrong type/cardinality is not migrated; init must not let the
// canonical PUT replace it and then seed MigrationRecord/007.
func TestInitRefusesWrongShape007(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(artifact map[string]any)
	}{
		{
			name: "locator optional instead of required",
			mutate: func(a map[string]any) {
				a["locator"] = map[string]any{"@type": "Optional", "@class": "xsd:string"}
			},
		},
		{
			name: "properties wrong cardinality",
			mutate: func(a map[string]any) {
				a["properties"] = map[string]any{"@type": "Set", "@class": "sys:JSON"}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			schema := schema008As007Local(t)
			tc.mutate(schemaClass(schema, "Artifact"))
			c := setupInitGateDB(t, schema)
			before, err := c.ListSchema()
			if err != nil {
				t.Fatal(err)
			}

			err = CmdInit(nil)
			if err == nil || !strings.Contains(err.Error(), "unexpected shape") {
				t.Fatalf("init must refuse a wrong-shape 007 schema, got: %v", err)
			}
			assertNoMigration007Record(t, c)
			assertSchemaUnchanged(t, c, before)
		})
	}
}

// TestInitCanonical007NoRecordRequiresAccept: the crash-resume state
// (canonical 007 schema, MigrationRecord/007 absent) must not be
// auto-recorded by init; the operator must use the migration's explicit
// --accept-migrated-state path.
func TestInitCanonical007NoRecordRequiresAccept(t *testing.T) {
	c := setupInitGateDB(t, schema008As007Local(t))
	if _, err := c.Post([]map[string]any{{
		"@type": "Artifact", "@id": ArtifactID("s3://bucket/resumed"),
		"locator": "s3://bucket/resumed", "at": nowUTC(),
	}}, "tester", "seed already-migrated artifact", false); err != nil {
		t.Fatal(err)
	}
	// Registry order 001-006 is present; only 007's record is missing.
	for _, m := range migrations {
		if m.ID == "007" {
			break
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "--accept-migrated-state") {
		t.Fatalf("init on canonical 007 without its record must direct the operator to --accept-migrated-state, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}

// TestInitRefusesExistingSchemaWithoutArtifact: a non-empty schema with no
// Artifact class is not a fresh database — init must not treat it as one
// and seed the registry's records over it.
func TestInitRefusesExistingSchemaWithoutArtifact(t *testing.T) {
	schema := []map[string]any{{
		"@type": "Class", "@id": "Widget",
		"@key": map[string]any{"@type": "UuidV7"},
	}}
	c := setupInitGateDB(t, schema)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "without the Artifact class") {
		t.Fatalf("init must refuse an existing non-empty schema with no Artifact class, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}

// TestInitRefusesNonClassSchema: a schema can be non-empty without carrying
// any Class document (for example, an Enum-only schema). Freshness is not
// "no classes"; only an empty or @context-only schema may take the init path.
func TestInitRefusesNonClassSchema(t *testing.T) {
	schema := []map[string]any{{
		"@type": "Enum", "@id": "Status",
		"@value": []string{"active", "inactive"},
	}}
	c := setupInitGateDB(t, schema)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}

	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "without the Artifact class") {
		t.Fatalf("init must refuse an enum-only schema as existing non-empty state, got: %v", err)
	}
	assertNoMigration007Record(t, c)
	assertSchemaUnchanged(t, c, before)
}
