package internal

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// --- schema + typed model + identities (Task 1A) ---------------------------

func TestMigration008Foundation_SchemaDocs(t *testing.T) {
	docs := SchemaDocs()
	classes := 0
	for _, d := range docs {
		if typeOf(d) == "Class" {
			classes++
		}
	}
	if classes != 16 {
		t.Fatalf("schema must carry 16 classes (12 + migration 008's four), got %d", classes)
	}

	provider := findClass(t, docs, "Provider")
	if key, _ := provider["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("Provider must be UuidV7-keyed: %v", provider["@key"])
	}
	if provider["name"] != "xsd:string" {
		t.Fatalf("Provider.name must be required xsd:string: %v", provider["name"])
	}
	if !isOptional(provider["endpoint"], "xsd:string") || !isOptional(provider["kind"], "xsd:string") {
		t.Fatalf("Provider endpoint/kind must be Optional xsd:string: %v", provider)
	}
	if _, embedded := provider["@metadata"]; embedded {
		t.Fatal("Provider must stay unembedded (thin identifier class)")
	}

	model := findClass(t, docs, "Model")
	if key, _ := model["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("Model must be UuidV7-keyed: %v", model["@key"])
	}
	if model["name"] != "xsd:string" || model["provider"] != "Provider" {
		t.Fatalf("Model.name/provider must be required: %v", model)
	}

	usage := findClass(t, docs, "ModelUsage")
	if key, _ := usage["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("ModelUsage must be UuidV7-keyed: %v", usage["@key"])
	}
	if usage["model"] != "Model" || usage["session"] != "Session" || usage["at"] != "xsd:dateTime" {
		t.Fatalf("ModelUsage required fields: %v", usage)
	}
	if !isOptional(usage["reasoning_level"], "xsd:string") ||
		!isOptional(usage["activity"], "Activity") ||
		!isOptional(usage["telemetry"], "sys:JSON") {
		t.Fatalf("ModelUsage optional fields: %v", usage)
	}
	if _, embedded := usage["@metadata"]; embedded {
		t.Fatal("ModelUsage must stay unembedded (telemetry is not embedded)")
	}

	harness := findClass(t, docs, "AgentHarness")
	if key, _ := harness["@key"].(map[string]any); key["@type"] != "UuidV7" {
		t.Fatalf("AgentHarness must be UuidV7-keyed: %v", harness["@key"])
	}
	if harness["name"] != "xsd:string" {
		t.Fatalf("AgentHarness.name must be required xsd:string: %v", harness["name"])
	}

	actor := findClass(t, docs, "Actor")
	if !isOptional(actor["instance_of"], "AgentHarness") {
		t.Fatalf("Actor.instance_of must be Optional AgentHarness: %v", actor["instance_of"])
	}
}

func TestMigration008Foundation_Identities(t *testing.T) {
	if id, err := ProviderID("OpenAI"); err != nil || id != "Provider/openai" {
		t.Fatalf("ProviderID: id=%q err=%v", id, err)
	}
	if _, err := ProviderID("!!!"); err == nil {
		t.Fatal("ProviderID must reject an empty slug")
	}
	if id, err := ModelID("Provider/openai", "GPT-4"); err != nil || id != "Model/openai/gpt-4" {
		t.Fatalf("ModelID from provider id: id=%q err=%v", id, err)
	}
	if id, err := ModelID("OpenAI", "gpt 4"); err != nil || id != "Model/openai/gpt-4" {
		t.Fatalf("ModelID from provider name: id=%q err=%v", id, err)
	}
	if _, err := ModelID("Provider/openai", "!!!"); err == nil {
		t.Fatal("ModelID must reject an empty model slug")
	}
	if _, err := ModelID("!!!", "m"); err == nil {
		t.Fatal("ModelID must reject an empty provider slug")
	}
	if id, err := AgentHarnessID("Claude Code"); err != nil || id != "AgentHarness/claude-code" {
		t.Fatalf("AgentHarnessID: id=%q err=%v", id, err)
	}
	if _, err := AgentHarnessID("!!!"); err == nil {
		t.Fatal("AgentHarnessID must reject an empty slug")
	}
	if got := ModelUsageID("Session/s1", "Model/openai/gpt-4"); got != hashID("ModelUsage", "Session/s1", "Model/openai/gpt-4") {
		t.Fatalf("ModelUsageID must use the existing hashID construction: %q", got)
	}
	if BackfillModelUsageID("Session/s1", "Model/openai/gpt-4") != ModelUsageID("Session/s1", "Model/openai/gpt-4") {
		t.Fatal("BackfillModelUsageID must alias ModelUsageID")
	}
}

func TestMigration008Foundation_TypedModelRoundTrip(t *testing.T) {
	p := parseProvider(map[string]any{"@id": "Provider/openai", "name": "OpenAI",
		"endpoint": "https://api.example.com/v1", "kind": "openai-compatible"})
	if p.ID() != "Provider/openai" || p.Type() != "Provider" || p.Name() != "OpenAI" ||
		p.Endpoint() != "https://api.example.com/v1" || p.Kind() != "openai-compatible" {
		t.Fatalf("parseProvider: %+v", p)
	}
	if p.Raw()["endpoint"] != "https://api.example.com/v1" || p.Raw()["kind"] != "openai-compatible" {
		t.Fatalf("Provider.Raw: %v", p.Raw())
	}

	m := parseModel(map[string]any{"@id": "Model/openai/gpt-4", "name": "GPT-4", "provider": "Provider/openai"})
	if m.ID() != "Model/openai/gpt-4" || m.Type() != "Model" || m.Name() != "GPT-4" || m.ProviderID() != "Provider/openai" {
		t.Fatalf("parseModel: %+v", m)
	}
	if m.Raw()["provider"] != "Provider/openai" {
		t.Fatalf("Model.Raw: %v", m.Raw())
	}

	u := parseModelUsage(map[string]any{"@id": "ModelUsage/u1", "model": "Model/openai/gpt-4",
		"session": "Session/s1", "at": "2026-12-09T00:00:00Z",
		"reasoning_level": "high", "activity": "Activity/a1",
		"telemetry": map[string]any{"tokens": 12}})
	if u.ID() != "ModelUsage/u1" || u.Type() != "ModelUsage" || u.ModelID() != "Model/openai/gpt-4" ||
		u.SessionID() != "Session/s1" || u.At() != "2026-12-09T00:00:00Z" ||
		u.ReasoningLevel() != "high" || u.ActivityID() != "Activity/a1" || !u.HasTelemetry() {
		t.Fatalf("parseModelUsage: %+v", u)
	}
	if u.Raw()["telemetry"] == nil || u.Raw()["reasoning_level"] != "high" {
		t.Fatalf("ModelUsage.Raw: %v", u.Raw())
	}
	plain := parseModelUsage(map[string]any{"@id": "ModelUsage/u2", "model": "Model/m",
		"session": "Session/s", "at": "2026-12-09T00:00:00Z"})
	if _, ok := plain.Raw()["telemetry"]; ok {
		t.Fatalf("absent telemetry must stay absent: %v", plain.Raw())
	}
	if _, ok := plain.Raw()["reasoning_level"]; ok {
		t.Fatalf("absent reasoning_level must stay absent: %v", plain.Raw())
	}

	h := parseAgentHarness(map[string]any{"@id": "AgentHarness/hermes", "name": "hermes"})
	if h.ID() != "AgentHarness/hermes" || h.Type() != "AgentHarness" || h.Name() != "hermes" {
		t.Fatalf("parseAgentHarness: %+v", h)
	}

	a := parseActor(map[string]any{"@id": "Actor/hermes", "name": "hermes",
		"actor_type": "agent", "instance_of": "AgentHarness/hermes"})
	if a.InstanceOf() != "AgentHarness/hermes" || a.Raw()["instance_of"] != "AgentHarness/hermes" {
		t.Fatalf("Actor instance_of round-trip: %+v / %v", a, a.Raw())
	}
}

// --- live migration fixtures ----------------------------------------------

// setupMigration008FoundationAt007 creates a canonical-007 DB with records 001-007,
// optional seed documents, and points AGLOG_DB at it.
func setupMigration008FoundationAt007(t *testing.T, seed []map[string]any) *Client {
	t.Helper()
	c := testClient(t)
	if err := c.CreateDB("aglog migration 008", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema008As007Local(t)); err != nil {
		t.Fatal(err)
	}
	if len(seed) > 0 {
		if _, err := c.Post(seed, "tester", "seed 007 corpus", false); err != nil {
			t.Fatal(err)
		}
	}
	for _, m := range migrations {
		if m.ID == "008" {
			break
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)
	return c
}

func migration008FoundationCorpus() []map[string]any {
	return []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Actor", "@id": "Actor/jamie", "name": "jamie", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "hermes", "actor_type": "agent", "operated_by": "Actor/jamie"},
		{"@type": "Actor", "@id": "Actor/bot", "name": "bot", "actor_type": "automation"},
		{"@type": "Actor", "@id": "Actor/!!!", "name": "!!!", "actor_type": "agent"},
		{"@type": "Session", "@id": "Session/s1", "actor": "Actor/hermes",
			"started_at": "2026-12-01T09:00:00Z", "provider": "OpenAI", "model": "GPT-4"},
		{"@type": "Session", "@id": "Session/s2", "actor": "Actor/hermes",
			"started_at": "2026-12-01T10:00:00Z", "provider": "openai", "model": "gpt 4"},
		{"@type": "Session", "@id": "Session/s3", "actor": "Actor/hermes",
			"provider": "Anthropic", "model": "claude-3"},
		{"@type": "Session", "@id": "Session/s4", "actor": "Actor/hermes",
			"started_at": "2026-12-01T11:00:00Z", "model": "orphan-model"},
		{"@type": "Session", "@id": "Session/s5", "actor": "Actor/hermes",
			"started_at": "2026-12-01T12:00:00Z", "provider": "!!!", "model": "x"},
		{"@type": "Session", "@id": "Session/s6", "actor": "Actor/hermes",
			"started_at": "2026-12-01T13:00:00Z", "provider": "Valid", "model": "!!!"},
		{"@type": "Session", "@id": "Session/s7", "actor": "Actor/hermes",
			"started_at": "2026-12-01T14:00:00Z", "provider": "Moonshot"},
	}
}

func TestMigration008Foundation_NativeApplyAndBackfill(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	m, ok := migrationByID("008")
	if !ok {
		t.Fatal("migration 008 not registered")
	}

	dry, err := m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 {
		t.Fatalf("008 must not rewrite existing instances: instance_operations=%d", dry.InstanceOperations)
	}
	if dry.SchemaOperations != 5 {
		t.Fatalf("schema_operations = %d, want 5 (four CreateClass + Actor.instance_of)", dry.SchemaOperations)
	}
	if !schemaDocsEqual(dry.PostSchema, schemaAs008(t)) {
		t.Fatalf("dry-run post-schema != canonical 008:\n%s", canonicalDocs(dry.PostSchema))
	}
	if dry.BackfillPlan == nil {
		t.Fatal("008 dry-run must carry the backfill plan")
	}
	if len(dry.BackfillPlan.ProviderIDs) != 4 || len(dry.BackfillPlan.ModelIDs) != 2 ||
		len(dry.BackfillPlan.ModelUsageIDs) != 2 || len(dry.BackfillPlan.AgentHarnessIDs) != 2 {
		t.Fatalf("unexpected plan counts: providers=%v models=%v usages=%v harnesses=%v",
			dry.BackfillPlan.ProviderIDs, dry.BackfillPlan.ModelIDs,
			dry.BackfillPlan.ModelUsageIDs, dry.BackfillPlan.AgentHarnessIDs)
	}
	if dry.BackfillPlan.Skips.ModelWithoutProvider != 1 ||
		dry.BackfillPlan.Skips.NoStartedAt != 1 ||
		dry.BackfillPlan.Skips.UnsluggableProvider != 1 ||
		dry.BackfillPlan.Skips.UnsluggableModel != 1 ||
		dry.BackfillPlan.Skips.UnsluggableHarness != 1 {
		t.Fatalf("unexpected skip counts: %+v", dry.BackfillPlan.Skips)
	}

	if err := m.Apply(c); err != nil {
		t.Fatal(err)
	}
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaHas008(schema) {
		t.Fatal("applied schema is not canonical 008")
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil || !found {
		t.Fatalf("MigrationRecord/008 missing: found=%v err=%v", found, err)
	}

	providers, err := c.Providers()
	if err != nil {
		t.Fatal(err)
	}
	providerByID := map[string]Provider{}
	for _, p := range providers {
		providerByID[p.ID()] = p
	}
	if len(providers) != 4 {
		t.Fatalf("providers = %v", providers)
	}
	if providerByID["Provider/openai"].Name() != "openai" {
		t.Fatalf("Provider/openai canonical name = %q, want lexicographically greatest raw spelling %q",
			providerByID["Provider/openai"].Name(), "openai")
	}
	if providerByID["Provider/anthropic"].Name() != "Anthropic" ||
		providerByID["Provider/valid"].Name() != "Valid" ||
		providerByID["Provider/moonshot"].Name() != "Moonshot" {
		t.Fatalf("provider-only/unsluggable handling wrong: %v", providerByID)
	}
	for _, p := range providers {
		if p.Endpoint() != "" || p.Kind() != "" {
			t.Fatalf("backfill invented provider metadata: %+v", p)
		}
	}

	models, err := c.Models()
	if err != nil {
		t.Fatal(err)
	}
	modelByID := map[string]Model{}
	for _, mm := range models {
		modelByID[mm.ID()] = mm
	}
	if len(models) != 2 || modelByID["Model/openai/gpt-4"].Name() != "gpt 4" ||
		modelByID["Model/openai/gpt-4"].ProviderID() != "Provider/openai" ||
		modelByID["Model/anthropic/claude-3"].Name() != "claude-3" {
		t.Fatalf("models wrong: %v", modelByID)
	}

	usages, err := c.ModelUsages()
	if err != nil {
		t.Fatal(err)
	}
	if len(usages) != 2 {
		t.Fatalf("model usages = %v", usages)
	}
	usageByID := map[string]ModelUsage{}
	for _, u := range usages {
		usageByID[u.ID()] = u
	}
	for sid, at := range map[string]string{
		"Session/s1": "2026-12-01T09:00:00Z",
		"Session/s2": "2026-12-01T10:00:00Z",
	} {
		id := ModelUsageID(sid, "Model/openai/gpt-4")
		u, ok := usageByID[id]
		if !ok {
			t.Fatalf("missing deterministic usage %s: %v", id, usageByID)
		}
		if u.ModelID() != "Model/openai/gpt-4" || u.SessionID() != sid || u.At() != at ||
			u.ReasoningLevel() != "" || u.ActivityID() != "" || u.HasTelemetry() {
			t.Fatalf("backfilled usage must carry ONLY model/session/at: %+v", u)
		}
	}

	harnesses, err := c.AgentHarnesses()
	if err != nil {
		t.Fatal(err)
	}
	if len(harnesses) != 2 {
		t.Fatalf("harnesses = %v", harnesses)
	}
	actors, err := c.Actors()
	if err != nil {
		t.Fatal(err)
	}
	actorByID := map[string]Actor{}
	for _, a := range actors {
		actorByID[a.ID()] = a
	}
	if actorByID["Actor/hermes"].InstanceOf() != "AgentHarness/hermes" ||
		actorByID["Actor/jamie/hermes"].InstanceOf() != "AgentHarness/hermes" ||
		actorByID["Actor/bot"].InstanceOf() != "AgentHarness/bot" {
		t.Fatalf("harness derivations wrong: %v", actorByID)
	}
	if actorByID["Actor/jamie"].InstanceOf() != "" {
		t.Fatal("human actors must not get instance_of")
	}
	if actorByID["Actor/!!!"].InstanceOf() != "" {
		t.Fatal("unsluggable derived harness must be skipped")
	}

	// Legacy Session strings are untouched.
	for _, sid := range []string{"Session/s1", "Session/s2", "Session/s3", "Session/s4", "Session/s5", "Session/s6", "Session/s7"} {
		doc, found, err := c.GetOne(sid)
		if err != nil || !found {
			t.Fatalf("%s missing: found=%v err=%v", sid, found, err)
		}
		switch sid {
		case "Session/s1":
			if str(doc, "provider") != "OpenAI" || str(doc, "model") != "GPT-4" {
				t.Fatalf("legacy telemetry changed on %s: %v", sid, doc)
			}
		case "Session/s2":
			if str(doc, "provider") != "openai" || str(doc, "model") != "gpt 4" {
				t.Fatalf("legacy telemetry changed on %s: %v", sid, doc)
			}
		case "Session/s4":
			if _, ok := doc["provider"]; ok {
				t.Fatalf("model-without-provider must not invent a provider on %s: %v", sid, doc)
			}
		}
	}

	// Re-apply after full success is a no-op.
	if err := m.Apply(c); err != nil {
		t.Fatalf("re-applying 008 must be a no-op: %v", err)
	}
	dry, err = m.DryRun(c)
	if err != nil {
		t.Fatal(err)
	}
	if dry.InstanceOperations != 0 || dry.SchemaOperations != 0 {
		t.Fatalf("008 on head must preview zero operations, got %d/%d", dry.InstanceOperations, dry.SchemaOperations)
	}
}

func TestMigration008Foundation_OverridesAndDisplayRace(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	opts := MigrationApplyOptions{HarnessOverrides: []string{
		"Actor/!!! = Zed Harness",
		"Actor/bot = Hermes",
	}}
	if err := applyMigration008WithOptions(c, verifyMigration008Applied, opts); err != nil {
		t.Fatal(err)
	}
	harnesses, err := c.AgentHarnesses()
	if err != nil {
		t.Fatal(err)
	}
	harnessByID := map[string]AgentHarness{}
	for _, h := range harnesses {
		harnessByID[h.ID()] = h
	}
	if harnessByID["AgentHarness/zed-harness"].Name() != "Zed Harness" {
		t.Fatalf("valid override must rescue an unsluggable derived harness: %v", harnessByID)
	}
	// "hermes" (derived) and "Hermes" (override) share AgentHarness/hermes;
	// bytewise order puts "hermes" last, so it wins the display race, while
	// the override still determines Actor/bot's instance_of.
	if harnessByID["AgentHarness/hermes"].Name() != "hermes" {
		t.Fatalf("canonical harness display name = %q, want %q", harnessByID["AgentHarness/hermes"].Name(), "hermes")
	}
	actors, err := c.Actors()
	if err != nil {
		t.Fatal(err)
	}
	actorByID := map[string]Actor{}
	for _, a := range actors {
		actorByID[a.ID()] = a
	}
	if actorByID["Actor/bot"].InstanceOf() != "AgentHarness/hermes" {
		t.Fatalf("override must determine instance_of even when it loses the display race: %v", actorByID["Actor/bot"])
	}
	if actorByID["Actor/!!!"].InstanceOf() != "AgentHarness/zed-harness" {
		t.Fatalf("override must assign the unsluggable-derived actor: %v", actorByID["Actor/!!!"])
	}
}

func TestMigration008Foundation_EmptyOverrideRejectedBeforeWrite(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	err = applyMigration008WithOptions(c, verifyMigration008Applied, MigrationApplyOptions{
		HarnessOverrides: []string{"Actor/hermes=!!!"},
	})
	if err == nil || !strings.Contains(err.Error(), "empty slug") {
		t.Fatalf("empty override slug must be rejected, got %v", err)
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("rejected override must not change the schema")
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("rejected override must leave no record")
	}
	if classes, _ := c.schemaClassIDs(); classes["Provider"] {
		t.Fatal("rejected override must not create the 008 schema")
	}
}

func TestMigration008Foundation_VerificationFailureLeavesNoRecord(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	injected := errors.New("injected verification failure")
	err := applyMigration008(c, func(*Client, *Migration008Plan) error { return injected })
	if !errors.Is(err, injected) {
		t.Fatalf("apply error = %v, want injected verification failure", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil || found {
		t.Fatalf("verification failure must leave no MigrationRecord/008: found=%v err=%v", found, err)
	}
	// The schema and atomic backfill landed; only the record is absent.
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaHas008(schema) {
		t.Fatal("native schema commit should have landed before verification")
	}
	if _, found, _ := c.GetOne("Provider/openai"); !found {
		t.Fatal("atomic backfill should have landed before verification")
	}
}

func TestMigration008Foundation_AlreadyStateRequiresAccept(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	injected := errors.New("injected verification failure")
	if err := applyMigration008(c, func(*Client, *Migration008Plan) error { return injected }); !errors.Is(err, injected) {
		t.Fatalf("setup apply: %v", err)
	}

	err := CmdMigrate([]string{"008"})
	if err == nil || !strings.Contains(err.Error(), "cannot be proven") ||
		!strings.Contains(err.Error(), "--accept-migrated-state") {
		t.Fatalf("already-008/no-record must refuse with the operator flag, got %v", err)
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("refused resume must leave no record")
	}

	if err := CmdMigrate([]string{"008", "--accept-migrated-state"}); err != nil {
		t.Fatalf("accepted resume must record: %v", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil || !found {
		t.Fatalf("accepted resume must write MigrationRecord/008: found=%v err=%v", found, err)
	}
	// Idempotent re-apply through the CLI is the registry's normal
	// already-applied refusal.
	if err := CmdMigrate([]string{"008"}); err == nil || !strings.Contains(err.Error(), "already applied") {
		t.Fatalf("re-apply after record must be the no-op refusal, got %v", err)
	}
}

func TestMigration008Foundation_DryRunWritesNothing(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	schemaBefore, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	docsBefore, err := c.ListAllDocs()
	if err != nil {
		t.Fatal(err)
	}
	out, err := captureStdoutErr(t, func() error { return CmdMigrate([]string{"008", "--dry-run"}) })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"schema_operations: 5",
		"backfill plan:",
		"providers: 4 (4 new)",
		"model_without_provider: 1",
		"no_started_at: 1",
		"unsluggable_provider: 1",
		"unsluggable_model: 1",
		"unsluggable_harness: 1",
		"canonical display-name ordering",
		"Provider Provider/openai",
		"Model Model/openai/gpt-4",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("dry-run output missing %q:\n%s", want, out)
		}
	}
	schemaAfter, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(schemaBefore, schemaAfter) {
		t.Fatal("dry-run must not change the schema")
	}
	docsAfter, err := c.ListAllDocs()
	if err != nil {
		t.Fatal(err)
	}
	if len(docsBefore) != len(docsAfter) {
		t.Fatalf("dry-run must write no documents: before=%d after=%d", len(docsBefore), len(docsAfter))
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("dry-run must not write MigrationRecord/008")
	}
}

// --- init gates ------------------------------------------------------------

func TestMigration008Foundation_InitFreshCreatesCanonical008AndRecord(t *testing.T) {
	db := fmt.Sprintf("aglog_init_008_fresh_%d", timeNowNanos())
	t.Setenv("AGLOG_DB", db)
	c := NewClient(LoadConfig())
	_ = c.DeleteDB()
	t.Cleanup(func() { _ = c.DeleteDB() })
	if err := CmdInit(nil); err != nil {
		t.Fatal(err)
	}
	schema, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaHas008(schema) {
		t.Fatal("fresh init must create canonical 008")
	}
	classes, err := c.schemaClassIDs()
	if err != nil {
		t.Fatal(err)
	}
	if len(classes) != 16 {
		t.Fatalf("fresh init classes = %d, want 16", len(classes))
	}
	applied, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	if len(applied) != len(migrations) || !applied["008"] {
		t.Fatalf("fresh init must seed all records including 008: %v", applied)
	}
}

func TestMigration008Foundation_InitPopulated007RefusesUpgrade(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "aglog migrate 008") {
		t.Fatalf("init on populated 007 must direct to `aglog migrate 008`, got %v", err)
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("init must not seed MigrationRecord/008 on a populated 007 DB")
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("init must not apply the 008 schema to a populated 007 DB")
	}
}

func TestMigration008Foundation_InitCanonical008NoRecordRequiresAccept(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog init 008 gate", "throwaway"); err != nil {
		t.Fatal(err)
	}
	// A TRUE canonical-008 database (the 009 property is NOT projected in):
	// this is the 008 accept-gate path, not an at-head no-op.
	if err := c.ApplySchema(schemaAs008(t)); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.ID == "008" {
			break
		}
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdInit(nil)
	if err == nil || !strings.Contains(err.Error(), "aglog migrate 008 --accept-migrated-state") {
		t.Fatalf("init on canonical 008 without record must direct to --accept-migrated-state, got %v", err)
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("init must not seed MigrationRecord/008 on an unrecorded 008 schema")
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("init must not apply the canonical schema over an unrecorded 008 state")
	}
}

func TestMigration008Foundation_InitAtHeadWithRecordsIsNoOp(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog init 008 recorded", "throwaway"); err != nil {
		t.Fatal(err)
	}
	// At head with the whole registry recorded (the 009 review renamed this
	// test: it builds SchemaDocs(), so it exercises the at-head no-op, not
	// canonical 008 — the canonical-008-with-record init case is the 009
	// gate's refusal, pinned in TestMigration009InitGate).
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if err := writeMigrationRecord(c, m.ID, m.Description); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if err := CmdInit(nil); err != nil {
		t.Fatalf("init at head with records must be an idempotent no-op: %v", err)
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("idempotent init must not change the schema")
	}
}

func TestMigration008Foundation_SeedRecordsGuard(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	if err := SeedMigrationRecords(c); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("SeedMigrationRecords must not rubber-stamp MigrationRecord/008 on a populated database")
	}
	if _, found, _ := c.GetOne("MigrationRecord/009"); found {
		t.Fatal("SeedMigrationRecords must not rubber-stamp MigrationRecord/009 on a populated database")
	}
	applied, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"001", "002", "003", "004", "005", "006", "007"} {
		if !applied[id] {
			t.Fatalf("SeedMigrationRecords must still write existing registry records: missing %s", id)
		}
	}
}

func TestMigration008Foundation_SimpleVerifyHook(t *testing.T) {
	c := setupMigration008FoundationAt007(t, nil)
	called := false
	if err := applyMigration008(c, func(*Client) error { called = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Fatal("func(*Client) error verification hook was not invoked")
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); !found {
		t.Fatal("apply with simple verify hook must record 008")
	}
}

// TestMigration008Foundation_NilVerifyHookFailsClosed pins the fail-closed
// gate: a nil verification hook (a test-helper mistake; the production
// registry always injects verifyMigration008Applied) must error before any
// write, never silently skip the honest-record gate.
func TestMigration008Foundation_NilVerifyHookFailsClosed(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	before, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	err = applyMigration008(c, nil)
	if err == nil || !strings.Contains(err.Error(), "nil verification hook") {
		t.Fatalf("nil verification hook must fail closed, got %v", err)
	}
	after, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	if !schemaDocsEqual(before, after) {
		t.Fatal("nil verification hook must fail before any schema write")
	}
	if _, found, _ := c.GetOne("MigrationRecord/008"); found {
		t.Fatal("nil verification hook must leave no record")
	}
	if classes, _ := c.schemaClassIDs(); classes["Provider"] {
		t.Fatal("nil verification hook must not create the 008 schema")
	}
}

// TestMigration008Foundation_SeedRecordsRequireCanonical008 pins the
// defense-in-depth gate: a genuinely empty database whose schema is only
// canonical 007 must not have MigrationRecord/008 seeded by a direct
// SeedMigrationRecords caller. setupMigration008FoundationAt007 writes
// records 001-007, which makes the instance graph non-empty and would mask
// the schema condition, so the empty canonical-007 state is built directly.
func TestMigration008Foundation_SeedRecordsRequireCanonical008(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog migration 008 seed gate", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(schema008As007Local(t)); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)

	if err := SeedMigrationRecords(c); err != nil {
		t.Fatal(err)
	}
	applied, err := AppliedMigrations(c)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"001", "002", "003", "004", "005", "006", "007"} {
		if !applied[id] {
			t.Fatalf("SeedMigrationRecords must still write existing registry records: missing %s", id)
		}
	}
	if applied["008"] {
		t.Fatal("SeedMigrationRecords must not seed MigrationRecord/008 on an empty canonical-007 database")
	}
	if applied["009"] {
		t.Fatal("SeedMigrationRecords must not seed MigrationRecord/009 on an empty canonical-007 database")
	}
}

// TestMigration008Foundation_AcceptPreservesRuntimeDocs is the acceptance
// gate for the already-008/no-record resume: after an injected verification
// failure leaves canonical 008 + backfill without a record, runtime-created
// Provider/Model/ModelUsage documents (non-canonical display names/metadata)
// must survive `aglog migrate 008 --accept-migrated-state` unchanged. The
// accept path must not certify by destroying pre-existing documents, and
// unrelated runtime state must survive.
func TestMigration008Foundation_AcceptPreservesRuntimeDocs(t *testing.T) {
	c := setupMigration008FoundationAt007(t, migration008FoundationCorpus())
	injected := errors.New("injected verification failure")
	if err := applyMigration008(c, func(*Client, *Migration008Plan) error { return injected }); !errors.Is(err, injected) {
		t.Fatalf("setup apply: %v", err)
	}

	runtimeProviderID, err := ProviderID("Runtime Co")
	if err != nil {
		t.Fatal(err)
	}
	runtimeModelID, err := ModelID(runtimeProviderID, "Runtime Model")
	if err != nil {
		t.Fatal(err)
	}
	const runtimeActivityID = "Activity/runtime-activity"
	if _, err := c.Post([]map[string]any{
		{"@type": "Provider", "@id": runtimeProviderID, "name": "Runtime Co",
			"endpoint": "https://runtime.example.com/v1", "kind": "openai-compatible"},
		{"@type": "Model", "@id": runtimeModelID, "name": "Runtime Model", "provider": runtimeProviderID},
		{"@type": "Activity", "@id": runtimeActivityID, "kind": "verify", "summary": "runtime activity",
			"at": "2026-12-02T00:00:00Z", "session": "Session/s1", "mentions": []any{}, "produced": []any{}},
	}, "tester", "runtime telemetry docs", false); err != nil {
		t.Fatal(err)
	}
	// Runtime ModelUsage ids are server-minted UuidV7s (the deterministic
	// ModelUsageID is migration-only), so capture the returned id.
	usageIDs, err := c.Post([]map[string]any{{
		"@type": "ModelUsage", "model": runtimeModelID, "session": "Session/s1",
		"at": "2026-12-02T00:00:00Z", "reasoning_level": "high",
		"activity":  runtimeActivityID,
		"telemetry": map[string]any{"tokens": 123, "latency_ms": 456},
	}}, "tester", "runtime model usage", false)
	if err != nil {
		t.Fatal(err)
	}
	runtimeUsageID := usageIDs[0]

	if err := CmdMigrate([]string{"008", "--accept-migrated-state"}); err != nil {
		t.Fatalf("accepted resume must record: %v", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil || !found {
		t.Fatalf("accepted resume must write MigrationRecord/008: found=%v err=%v", found, err)
	}

	provider, found, err := c.GetOne(runtimeProviderID)
	if err != nil || !found {
		t.Fatalf("runtime provider missing: found=%v err=%v", found, err)
	}
	if str(provider, "name") != "Runtime Co" ||
		str(provider, "endpoint") != "https://runtime.example.com/v1" ||
		str(provider, "kind") != "openai-compatible" {
		t.Fatalf("accept path destroyed runtime provider metadata: %v", provider)
	}
	model, found, err := c.GetOne(runtimeModelID)
	if err != nil || !found {
		t.Fatalf("runtime model missing: found=%v err=%v", found, err)
	}
	if str(model, "name") != "Runtime Model" || str(model, "provider") != runtimeProviderID {
		t.Fatalf("accept path destroyed runtime model/provider edge: %v", model)
	}
	usage, found, err := c.GetOne(runtimeUsageID)
	if err != nil || !found {
		t.Fatalf("runtime model usage missing: found=%v err=%v", found, err)
	}
	if str(usage, "model") != runtimeModelID || str(usage, "session") != "Session/s1" ||
		str(usage, "at") != "2026-12-02T00:00:00Z" || str(usage, "reasoning_level") != "high" ||
		str(usage, "activity") != runtimeActivityID {
		t.Fatalf("accept path destroyed runtime usage fields: %v", usage)
	}
	telemetry, ok := usage["telemetry"].(map[string]any)
	if !ok || fmt.Sprint(telemetry["tokens"]) != "123" || fmt.Sprint(telemetry["latency_ms"]) != "456" {
		t.Fatalf("accept path destroyed runtime telemetry: %v", usage["telemetry"])
	}
}
