package internal

import (
	"errors"
	"fmt"
	"sort"
	"strings"
)

// Migration 008 — shared Provider/Model/AgentHarness + per-use ModelUsage.
//
// The order is fixed by spec §3.2: (1) the native schema operation set lands
// in ONE engine migration commit; (2) the legacy-data backfill lands in ONE
// atomic WOQL transaction; (3) stored schema/data are read back; (4) only
// then is MigrationRecord/008 written. A failure before step 4 leaves no
// success record, and the atomic backfill leaves no partial data.
//
// The backfill is deliberately conservative ("unknown means absent"): it
// derives Provider/Model/ModelUsage only from the legacy Session.provider /
// Session.model telemetry strings, never invents reasoning/activity/
// telemetry/endpoint/kind, and derives an AgentHarness for non-human actors
// from the last actor-id segment unless an operator overrides it. Legacy
// Session strings are never modified.

const migration008Description = "shared-model-telemetry: Provider/Model/ModelUsage/AgentHarness UuidV7 classes + Actor.instance_of; atomic legacy backfill (providers/models/per-session usages + actor harnesses) with canonical display-name ordering and honest resume"

// Migration008SkipCounts reports the backfill's deliberate non-writes.
type Migration008SkipCounts struct {
	ModelWithoutProvider int `json:"model_without_provider"`
	NoStartedAt          int `json:"no_started_at"`
	UnsluggableProvider  int `json:"unsluggable_provider"`
	UnsluggableModel     int `json:"unsluggable_model"`
	UnsluggableHarness   int `json:"unsluggable_harness"`
}

// Migration008Collision records one identity with multiple raw legacy
// spellings and the canonical bytewise-ascending apply order. The final
// display name is Names[len-1] (the lexicographically greatest raw spelling).
type Migration008Collision struct {
	Kind   string   `json:"kind"`
	ID     string   `json:"id"`
	Names  []string `json:"names"`
	Winner string   `json:"winner"`
}

// Migration008HarnessAssignment records one actor's harness derivation or
// override. Source is "derived" or "override".
type Migration008HarnessAssignment struct {
	ActorID   string `json:"actor"`
	HarnessID string `json:"harness"`
	RawName   string `json:"raw_name"`
	Source    string `json:"source"`
}

type migration008UsageExpect struct {
	ModelID   string
	SessionID string
	At        string
}

type migration008LegacySession struct {
	Model       string
	HasModel    bool
	Provider    string
	HasProvider bool
}

// Migration008Plan is the deterministic backfill plan: the expected
// Provider/Model/ModelUsage/AgentHarness documents and actor instance_of
// assignments, plus the skip/collision report. Dry-run, apply and
// verification all use the same plan so their skip and ordering rules
// cannot drift.
type Migration008Plan struct {
	ProviderIDs      []string `json:"providers"`
	ModelIDs         []string `json:"models"`
	ModelUsageIDs    []string `json:"model_usages"`
	AgentHarnessIDs  []string `json:"agent_harnesses"`
	NewProviderIDs   []string `json:"new_providers"`
	NewModelIDs      []string `json:"new_models"`
	NewModelUsageIDs []string `json:"new_model_usages"`
	NewHarnessIDs    []string `json:"new_agent_harnesses"`

	ActorHarness       map[string]string               `json:"actor_harness"`
	HarnessAssignments []Migration008HarnessAssignment `json:"harness_assignments"`
	Skips              Migration008SkipCounts          `json:"skips"`
	Collisions         []Migration008Collision         `json:"collisions"`

	// Canonical expected document contents.
	providerNames  map[string]string
	modelNames     map[string]string
	modelProviders map[string]string
	harnessNames   map[string]string
	usageExpect    map[string]migration008UsageExpect

	// Pre-backfill snapshots (the honest-resume/accept baseline).
	existingProviderIDs  map[string]bool
	existingModelIDs     map[string]bool
	existingUsageIDs     map[string]bool
	existingHarnessIDs   map[string]bool
	existingProviderDocs map[string]map[string]any
	existingModelDocs    map[string]map[string]any
	existingUsageDocs    map[string]map[string]any
	existingHarnessDocs  map[string]map[string]any
	sessionIDs           map[string]bool
	sessionLegacy        map[string]migration008LegacySession
	actorIDs             map[string]bool
	actorTypes           map[string]string
	actorInstanceOf      map[string]string

	// ops is the complete backfill mutation set (one WOQL transaction).
	ops []map[string]any
}

// Report renders the dry-run backfill plan: counts, harness derivations/
// overrides, skips and the canonical display-name ordering for collisions.
func (p *Migration008Plan) Report() string {
	if p == nil {
		return ""
	}
	var b strings.Builder
	b.WriteString("backfill plan:\n")
	fmt.Fprintf(&b, "  providers: %d (%d new)\n", len(p.ProviderIDs), len(p.NewProviderIDs))
	fmt.Fprintf(&b, "  models: %d (%d new)\n", len(p.ModelIDs), len(p.NewModelIDs))
	fmt.Fprintf(&b, "  model_usages: %d (%d new)\n", len(p.ModelUsageIDs), len(p.NewModelUsageIDs))
	fmt.Fprintf(&b, "  agent_harnesses: %d (%d new)\n", len(p.AgentHarnessIDs), len(p.NewHarnessIDs))
	b.WriteString("  harness derivations/overrides:\n")
	if len(p.HarnessAssignments) == 0 {
		b.WriteString("    (none)\n")
	}
	for _, a := range p.HarnessAssignments {
		fmt.Fprintf(&b, "    %s -> %s (%s %q)\n", a.ActorID, a.HarnessID, a.Source, a.RawName)
	}
	b.WriteString("  skips:\n")
	fmt.Fprintf(&b, "    model_without_provider: %d\n", p.Skips.ModelWithoutProvider)
	fmt.Fprintf(&b, "    no_started_at: %d\n", p.Skips.NoStartedAt)
	fmt.Fprintf(&b, "    unsluggable_provider: %d\n", p.Skips.UnsluggableProvider)
	fmt.Fprintf(&b, "    unsluggable_model: %d\n", p.Skips.UnsluggableModel)
	fmt.Fprintf(&b, "    unsluggable_harness: %d\n", p.Skips.UnsluggableHarness)
	b.WriteString("  canonical display-name ordering (bytewise ascending; last wins):\n")
	if len(p.Collisions) == 0 {
		b.WriteString("    (no collisions)\n")
	}
	for _, c := range p.Collisions {
		quoted := make([]string, len(c.Names))
		for i, n := range c.Names {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		fmt.Fprintf(&b, "    %s %s: %s -> %q\n", c.Kind, c.ID,
			strings.Join(quoted, " < "), c.Winner)
	}
	return b.String()
}

// migration008ClassDocs is the canonical class-document set migration 008
// creates. It mirrors SchemaDocs exactly (same @key, required/optional
// cardinalities); keeping a static copy makes the migration append-only even
// when later migrations extend SchemaDocs.
func migration008ClassDocs() map[string]map[string]any {
	opt := func(class string) map[string]any { return map[string]any{"@type": "Optional", "@class": class} }
	key := map[string]any{"@type": "UuidV7"}
	return map[string]map[string]any{
		"Provider": {"@type": "Class", "@id": "Provider", "@key": key,
			"name":     "xsd:string",
			"endpoint": opt("xsd:string"),
			"kind":     opt("xsd:string")},
		"Model": {"@type": "Class", "@id": "Model", "@key": key,
			"name":     "xsd:string",
			"provider": "Provider"},
		"ModelUsage": {"@type": "Class", "@id": "ModelUsage", "@key": key,
			"model":           "Model",
			"session":         "Session",
			"at":              "xsd:dateTime",
			"reasoning_level": opt("xsd:string"),
			"activity":        opt("Activity"),
			"telemetry":       opt("sys:JSON")},
		"AgentHarness": {"@type": "Class", "@id": "AgentHarness", "@key": key,
			"name": "xsd:string"},
	}
}

var migration008ClassOrder = []string{"Provider", "Model", "ModelUsage", "AgentHarness"}

// migration008ExpectedShapes returns class -> property -> canonical shape
// (the class key is checked separately). Exact means type + cardinality.
func migration008ExpectedShapes() map[string]map[string]any {
	out := make(map[string]map[string]any, len(migration008ClassOrder))
	for class, doc := range migration008ClassDocs() {
		props := map[string]any{}
		for k, v := range doc {
			switch k {
			case "@type", "@id", "@key":
				continue
			}
			props[k] = v
		}
		out[class] = props
	}
	return out
}

// migration008CheckClassExact verifies one 008-created class is EXACTLY the
// canonical shape: the UuidV7 key, exactly the expected properties, no
// embedding metadata, and every property's type/cardinality exact. A
// pre-existing class with a different shape is never repaired by guesswork.
func migration008CheckClassExact(class string, doc map[string]any) error {
	want := migration008ClassDocs()[class]
	if want == nil {
		return fmt.Errorf("migration 008: unknown class %s", class)
	}
	if !schemaValueEqual(doc["@key"], want["@key"]) {
		return fmt.Errorf("migration 008: %s @key has unexpected shape %s (want %s) — refusing to guess a repair",
			class, canonicalDoc(map[string]any{"key": doc["@key"]}),
			canonicalDoc(map[string]any{"key": want["@key"]}))
	}
	expected := migration008ExpectedShapes()[class]
	for prop := range doc {
		switch prop {
		case "@type", "@id", "@key":
			continue
		}
		if _, ok := expected[prop]; !ok {
			return fmt.Errorf("migration 008: %s carries unexpected property %q (canonical shape is exact) — refusing to guess a repair", class, prop)
		}
	}
	for prop, wantShape := range expected {
		got, ok := doc[prop]
		if !ok {
			return fmt.Errorf("migration 008: %s.%s is missing (want %s) — refusing to guess a repair",
				class, prop, canonicalDoc(map[string]any{"shape": wantShape}))
		}
		if !schemaValueEqual(got, wantShape) {
			return fmt.Errorf("migration 008: %s.%s has unexpected shape %s (want %s) — refusing to guess a repair",
				class, prop,
				canonicalDoc(map[string]any{"shape": got}),
				canonicalDoc(map[string]any{"shape": wantShape}))
		}
	}
	return nil
}

// schemaHas008 reports whether the schema carries migration 008's complete
// canonical shape: the four exact classes plus Actor.instance_of
// Optional<AgentHarness>. Mere class presence is not enough.
func schemaHas008(schema []map[string]any) bool {
	for _, class := range migration008ClassOrder {
		doc := schemaClass(schema, class)
		if doc == nil {
			return false
		}
		if err := migration008CheckClassExact(class, doc); err != nil {
			return false
		}
	}
	actor := schemaClass(schema, "Actor")
	if actor == nil {
		return false
	}
	got, ok := actor["instance_of"]
	if !ok {
		return false
	}
	want := map[string]any{"@type": "Optional", "@class": "AgentHarness"}
	return schemaValueEqual(got, want)
}

// migration008OpsFor is migration 008's state-aware native planner. Missing
// 008 classes are created; an already-present class must be EXACTLY
// canonical (wrong shapes are hard errors, never silently replaced); the
// Actor.instance_of property is added when absent. The ops are applied in
// ONE native migration commit.
func migration008OpsFor(schema []map[string]any) ([]map[string]any, error) {
	for _, class := range []string{"Actor", "Session", "Activity"} {
		if schemaClass(schema, class) == nil {
			return nil, fmt.Errorf("migration 008 presupposes migration 001-007 (the %s class is absent) — apply the registry in order", class)
		}
	}
	ops := make([]map[string]any, 0, len(migration008ClassOrder)+1)
	for _, class := range migration008ClassOrder {
		doc := schemaClass(schema, class)
		if doc == nil {
			ops = append(ops, map[string]any{
				"@type": "CreateClass", "class_document": migration008ClassDocs()[class],
			})
			continue
		}
		if err := migration008CheckClassExact(class, doc); err != nil {
			return nil, err
		}
	}
	actor := schemaClass(schema, "Actor")
	wantInstance := map[string]any{"@type": "Optional", "@class": "AgentHarness"}
	if got, ok := actor["instance_of"]; !ok {
		ops = append(ops, map[string]any{
			"@type": "CreateClassProperty", "class": "Actor", "property": "instance_of",
			"type": wantInstance,
		})
	} else if !schemaValueEqual(got, wantInstance) {
		return nil, fmt.Errorf("migration 008: Actor.instance_of has unexpected shape %s (want %s) — refusing to guess a repair",
			canonicalDoc(map[string]any{"shape": got}),
			canonicalDoc(map[string]any{"shape": wantInstance}))
	}
	return ops, nil
}

// parseMigration008HarnessOverrides parses repeatable --harness
// Actor/<id>=<name> flags. Overrides are validated BEFORE any write: the
// actor id must be well-formed and the harness name must slugify to a
// non-empty identity (an empty override slug is a usage error, never a
// silently skipped harness).
func parseMigration008HarnessOverrides(specs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, spec := range specs {
		actorID, name, ok := strings.Cut(spec, "=")
		actorID = strings.TrimSpace(actorID)
		name = strings.TrimSpace(name)
		if !ok || actorID == "" || name == "" {
			return nil, fmt.Errorf("invalid --harness %q (want Actor/<id>=<harness-name>)", spec)
		}
		if !strings.HasPrefix(actorID, "Actor/") || len(actorID) == len("Actor/") {
			return nil, fmt.Errorf("invalid --harness actor %q (want Actor/<id>)", actorID)
		}
		if Slugify(name) == "" {
			return nil, fmt.Errorf("invalid --harness %q: harness name %q normalizes to an empty slug", spec, name)
		}
		out[actorID] = name
	}
	return out, nil
}

func migration008SortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func migration008SortedSet(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// migration008LastSegment returns the final slash-separated actor-id
// segment (Actor/owner/agent -> agent, Actor/hermes -> hermes).
func migration008LastSegment(id string) string {
	if i := strings.LastIndex(id, "/"); i >= 0 {
		return id[i+1:]
	}
	return id
}

// buildMigration008Plan reads the legacy sessions and actors, derives the
// canonical backfill, validates operator overrides, and snapshots existing
// state for verification. It performs no writes.
func buildMigration008Plan(c *Client, schema []map[string]any, overrides map[string]string) (*Migration008Plan, error) {
	plan := &Migration008Plan{
		ActorHarness:         map[string]string{},
		providerNames:        map[string]string{},
		modelNames:           map[string]string{},
		modelProviders:       map[string]string{},
		harnessNames:         map[string]string{},
		usageExpect:          map[string]migration008UsageExpect{},
		existingProviderIDs:  map[string]bool{},
		existingModelIDs:     map[string]bool{},
		existingUsageIDs:     map[string]bool{},
		existingHarnessIDs:   map[string]bool{},
		existingProviderDocs: map[string]map[string]any{},
		existingModelDocs:    map[string]map[string]any{},
		existingUsageDocs:    map[string]map[string]any{},
		existingHarnessDocs:  map[string]map[string]any{},
		sessionIDs:           map[string]bool{},
		sessionLegacy:        map[string]migration008LegacySession{},
		actorIDs:             map[string]bool{},
		actorTypes:           map[string]string{},
		actorInstanceOf:      map[string]string{},
	}

	sessions, err := c.List("Session")
	if err != nil {
		return nil, err
	}
	actors, err := c.Actors()
	if err != nil {
		return nil, err
	}
	actorByID := make(map[string]Actor, len(actors))
	for _, a := range actors {
		actorByID[a.ID()] = a
		plan.actorIDs[a.ID()] = true
		plan.actorTypes[a.ID()] = a.ActorType()
		plan.actorInstanceOf[a.ID()] = a.InstanceOf()
	}
	for actorID := range overrides {
		a, ok := actorByID[actorID]
		if !ok {
			return nil, fmt.Errorf("migration 008: --harness actor %s does not exist", actorID)
		}
		if a.ActorType() == "human" {
			return nil, fmt.Errorf("migration 008: --harness actor %s is human; humans must not have an instance_of harness", actorID)
		}
	}

	// Existing 008 documents are read only when their class exists. A
	// pre-008 schema has none; a resumed/accepted 008 state may have them.
	if schemaHasClass(schema, "Provider") {
		docs, err := c.List("Provider")
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			id := idOf(d)
			if id == "" {
				continue
			}
			plan.existingProviderIDs[id] = true
			plan.existingProviderDocs[id] = d
		}
	}
	if schemaHasClass(schema, "Model") {
		docs, err := c.List("Model")
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			id := idOf(d)
			if id == "" {
				continue
			}
			plan.existingModelIDs[id] = true
			plan.existingModelDocs[id] = d
		}
	}
	if schemaHasClass(schema, "ModelUsage") {
		docs, err := c.List("ModelUsage")
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			id := idOf(d)
			if id == "" {
				continue
			}
			plan.existingUsageIDs[id] = true
			plan.existingUsageDocs[id] = d
		}
	}
	if schemaHasClass(schema, "AgentHarness") {
		docs, err := c.List("AgentHarness")
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			id := idOf(d)
			if id == "" {
				continue
			}
			plan.existingHarnessIDs[id] = true
			plan.existingHarnessDocs[id] = d
		}
	}

	providerRaw := map[string]map[string]bool{} // provider id -> raw names
	modelRaw := map[string]map[string]bool{}    // model id -> raw names
	harnessRaw := map[string]map[string]bool{}  // harness id -> raw names

	sessionIDs := make([]string, 0, len(sessions))
	sessionByID := make(map[string]map[string]any, len(sessions))
	for _, s := range sessions {
		sessionIDs = append(sessionIDs, idOf(s))
		sessionByID[idOf(s)] = s
	}
	sort.Strings(sessionIDs)
	for _, sid := range sessionIDs {
		raw := sessionByID[sid]
		if raw == nil {
			continue
		}
		provider, hasProvider := raw["provider"]
		providerStr, _ := provider.(string)
		model, hasModel := raw["model"]
		modelStr, _ := model.(string)
		plan.sessionIDs[sid] = true
		plan.sessionLegacy[sid] = migration008LegacySession{
			Model: modelStr, HasModel: hasModel, Provider: providerStr, HasProvider: hasProvider,
		}

		providerSlug := Slugify(providerStr)
		modelSlug := Slugify(modelStr)
		switch {
		case providerStr == "" && modelStr != "":
			// A model without a provider is never assigned a guessed one.
			plan.Skips.ModelWithoutProvider++
			continue
		case providerStr != "" && providerSlug == "":
			// No Provider/Model/ModelUsage may be invented for this pair.
			plan.Skips.UnsluggableProvider++
			continue
		case providerStr == "":
			continue
		}

		providerID := "Provider/" + providerSlug
		if providerRaw[providerID] == nil {
			providerRaw[providerID] = map[string]bool{}
		}
		providerRaw[providerID][providerStr] = true

		if modelStr == "" {
			continue // provider-only legacy telemetry
		}
		if modelSlug == "" {
			// The valid provider still exists; the model/usage do not.
			plan.Skips.UnsluggableModel++
			continue
		}
		modelID := "Model/" + providerSlug + "/" + modelSlug
		if modelRaw[modelID] == nil {
			modelRaw[modelID] = map[string]bool{}
		}
		modelRaw[modelID][modelStr] = true
		plan.modelProviders[modelID] = providerID

		startedAt := str(raw, "started_at")
		if startedAt == "" {
			plan.Skips.NoStartedAt++
			continue
		}
		usageID := ModelUsageID(sid, modelID)
		plan.usageExpect[usageID] = migration008UsageExpect{
			ModelID: modelID, SessionID: sid, At: startedAt,
		}
	}

	// Canonical display names: distinct raw spellings sorted bytewise
	// ascending, last write wins. Collisions are reported for dry-run.
	for id, set := range providerRaw {
		names := migration008SortedSet(set)
		plan.providerNames[id] = names[len(names)-1]
		if len(names) > 1 {
			plan.Collisions = append(plan.Collisions, Migration008Collision{
				Kind: "Provider", ID: id, Names: names, Winner: names[len(names)-1],
			})
		}
	}
	for id, set := range modelRaw {
		names := migration008SortedSet(set)
		plan.modelNames[id] = names[len(names)-1]
		if len(names) > 1 {
			plan.Collisions = append(plan.Collisions, Migration008Collision{
				Kind: "Model", ID: id, Names: names, Winner: names[len(names)-1],
			})
		}
	}

	// Harness backfill: every non-human actor without instance_of. Derived
	// names come from the last actor-id segment; a valid override wins for
	// that actor even when its raw spelling loses the shared display race.
	for _, actorID := range migration008SortedKeys(actorByID) {
		a := actorByID[actorID]
		if a.ActorType() == "human" || a.InstanceOf() != "" {
			continue
		}
		rawName := migration008LastSegment(actorID)
		source := "derived"
		if override, ok := overrides[actorID]; ok {
			rawName = override
			source = "override"
		}
		if Slugify(rawName) == "" {
			plan.Skips.UnsluggableHarness++
			continue
		}
		harnessID := "AgentHarness/" + Slugify(rawName)
		if harnessRaw[harnessID] == nil {
			harnessRaw[harnessID] = map[string]bool{}
		}
		harnessRaw[harnessID][rawName] = true
		plan.ActorHarness[actorID] = harnessID
		plan.HarnessAssignments = append(plan.HarnessAssignments, Migration008HarnessAssignment{
			ActorID: actorID, HarnessID: harnessID, RawName: rawName, Source: source,
		})
	}
	for id, set := range harnessRaw {
		names := migration008SortedSet(set)
		plan.harnessNames[id] = names[len(names)-1]
		if len(names) > 1 {
			plan.Collisions = append(plan.Collisions, Migration008Collision{
				Kind: "AgentHarness", ID: id, Names: names, Winner: names[len(names)-1],
			})
		}
	}
	sort.Slice(plan.Collisions, func(i, j int) bool {
		if plan.Collisions[i].Kind != plan.Collisions[j].Kind {
			return plan.Collisions[i].Kind < plan.Collisions[j].Kind
		}
		return plan.Collisions[i].ID < plan.Collisions[j].ID
	})

	plan.ProviderIDs = migration008SortedKeys(plan.providerNames)
	plan.ModelIDs = migration008SortedKeys(plan.modelNames)
	plan.ModelUsageIDs = migration008SortedKeys(plan.usageExpect)
	plan.AgentHarnessIDs = migration008SortedKeys(plan.harnessNames)
	for _, id := range plan.ProviderIDs {
		if !plan.existingProviderIDs[id] {
			plan.NewProviderIDs = append(plan.NewProviderIDs, id)
		}
	}
	for _, id := range plan.ModelIDs {
		if !plan.existingModelIDs[id] {
			plan.NewModelIDs = append(plan.NewModelIDs, id)
		}
	}
	for _, id := range plan.ModelUsageIDs {
		if !plan.existingUsageIDs[id] {
			plan.NewModelUsageIDs = append(plan.NewModelUsageIDs, id)
		}
	}
	for _, id := range plan.AgentHarnessIDs {
		if !plan.existingHarnessIDs[id] {
			plan.NewHarnessIDs = append(plan.NewHarnessIDs, id)
		}
	}

	// Validate pre-existing documents we will address. Wrong types or a
	// mismatched Model provider are hard errors before any write.
	for _, id := range plan.ProviderIDs {
		if d := plan.existingProviderDocs[id]; d != nil && typeOf(d) != "Provider" {
			return nil, fmt.Errorf("migration 008: %s exists with type %q, not Provider", id, typeOf(d))
		}
	}
	for _, id := range plan.ModelIDs {
		if d := plan.existingModelDocs[id]; d != nil {
			if typeOf(d) != "Model" {
				return nil, fmt.Errorf("migration 008: %s exists with type %q, not Model", id, typeOf(d))
			}
			if got := str(d, "provider"); got != "" && got != plan.modelProviders[id] {
				return nil, fmt.Errorf("migration 008: %s already references provider %q, want %q — refusing to rewrite identity", id, got, plan.modelProviders[id])
			}
		}
	}
	for _, id := range plan.AgentHarnessIDs {
		if d := plan.existingHarnessDocs[id]; d != nil && typeOf(d) != "AgentHarness" {
			return nil, fmt.Errorf("migration 008: %s exists with type %q, not AgentHarness", id, typeOf(d))
		}
	}
	for _, id := range plan.ModelUsageIDs {
		if d := plan.existingUsageDocs[id]; d != nil && typeOf(d) != "ModelUsage" {
			return nil, fmt.Errorf("migration 008: %s exists with type %q, not ModelUsage", id, typeOf(d))
		}
	}

	// Build the one-transaction mutation set. Existing documents are
	// upserted by canonical display name; unrelated fields are preserved.
	for _, id := range plan.ProviderIDs {
		name := plan.providerNames[id]
		if d := plan.existingProviderDocs[id]; d == nil {
			plan.ops = append(plan.ops,
				woqlAddTriple(id, "rdf:type", woqlValueNode("@schema:Provider")),
				woqlAddTriple(id, "name", woqlLiteral(name)))
		} else if str(d, "name") != name {
			if old := str(d, "name"); old != "" {
				plan.ops = append(plan.ops, woqlDeleteTriple(id, "name", woqlLiteral(old)))
			}
			plan.ops = append(plan.ops, woqlAddTriple(id, "name", woqlLiteral(name)))
		}
	}
	for _, id := range plan.ModelIDs {
		name := plan.modelNames[id]
		providerID := plan.modelProviders[id]
		if d := plan.existingModelDocs[id]; d == nil {
			plan.ops = append(plan.ops,
				woqlAddTriple(id, "rdf:type", woqlValueNode("@schema:Model")),
				woqlAddTriple(id, "name", woqlLiteral(name)),
				woqlAddTriple(id, "provider", woqlValueNode(providerID)))
		} else {
			if str(d, "name") != name {
				if old := str(d, "name"); old != "" {
					plan.ops = append(plan.ops, woqlDeleteTriple(id, "name", woqlLiteral(old)))
				}
				plan.ops = append(plan.ops, woqlAddTriple(id, "name", woqlLiteral(name)))
			}
			if str(d, "provider") == "" {
				plan.ops = append(plan.ops, woqlAddTriple(id, "provider", woqlValueNode(providerID)))
			}
		}
	}
	for _, id := range plan.AgentHarnessIDs {
		name := plan.harnessNames[id]
		if d := plan.existingHarnessDocs[id]; d == nil {
			plan.ops = append(plan.ops,
				woqlAddTriple(id, "rdf:type", woqlValueNode("@schema:AgentHarness")),
				woqlAddTriple(id, "name", woqlLiteral(name)))
		} else if str(d, "name") != name {
			if old := str(d, "name"); old != "" {
				plan.ops = append(plan.ops, woqlDeleteTriple(id, "name", woqlLiteral(old)))
			}
			plan.ops = append(plan.ops, woqlAddTriple(id, "name", woqlLiteral(name)))
		}
	}
	for _, id := range plan.ModelUsageIDs {
		expect := plan.usageExpect[id]
		if plan.existingUsageDocs[id] != nil {
			continue // deterministic id already present; verification pins it
		}
		plan.ops = append(plan.ops,
			woqlAddTriple(id, "rdf:type", woqlValueNode("@schema:ModelUsage")),
			woqlAddTriple(id, "model", woqlValueNode(expect.ModelID)),
			woqlAddTriple(id, "session", woqlValueNode(expect.SessionID)),
			woqlAddTriple(id, "at", woqlDateTime(expect.At)))
	}
	for _, actorID := range migration008SortedKeys(plan.ActorHarness) {
		if plan.actorInstanceOf[actorID] != "" {
			continue // existing explicit instance_of is never overwritten
		}
		plan.ops = append(plan.ops,
			woqlAddTriple(actorID, "instance_of", woqlValueNode(plan.ActorHarness[actorID])))
	}
	return plan, nil
}

// applyMigration008Backfill lands the plan's complete mutation set in ONE
// atomic WOQL transaction. Zero planned mutations means no transaction.
func applyMigration008Backfill(c *Client, plan *Migration008Plan) error {
	if plan == nil || len(plan.ops) == 0 {
		return nil
	}
	return c.WoqlUpdate(woqlAnd(plan.ops...), "aglog",
		"migration 008 shared-model-telemetry backfill (providers/models/usages/harnesses)")
}

// migration008Backfill is an explicit-name alias for
// applyMigration008Backfill.
func migration008Backfill(c *Client, plan *Migration008Plan) error {
	return applyMigration008Backfill(c, plan)
}

func migration008UnionIDs(existing map[string]bool, expected map[string]bool) map[string]bool {
	out := make(map[string]bool, len(existing)+len(expected))
	for id := range existing {
		out[id] = true
	}
	for id := range expected {
		out[id] = true
	}
	return out
}

func migration008SameIDSet(got map[string]bool, want map[string]bool) (missing, extra []string) {
	for id := range want {
		if !got[id] {
			missing = append(missing, id)
		}
	}
	for id := range got {
		if !want[id] {
			extra = append(extra, id)
		}
	}
	sort.Strings(missing)
	sort.Strings(extra)
	return missing, extra
}

// verifyMigration008Applied is the honest-record gate: stored schema, the
// expected documents/edges, canonical display names, unchanged legacy
// Session strings, and the backfill's honest-absence rules. A failure leaves
// no MigrationRecord/008.
func verifyMigration008Applied(c *Client, plan *Migration008Plan) error {
	if plan == nil {
		return errors.New("migration 008 verification failed: no backfill plan")
	}
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	if !schemaHas008(schema) {
		return fmt.Errorf("migration 008 verification failed: stored schema is not the canonical 008 shape:\n%s", canonicalDocs(schema))
	}

	providers, err := c.List("Provider")
	if err != nil {
		return err
	}
	models, err := c.List("Model")
	if err != nil {
		return err
	}
	usages, err := c.List("ModelUsage")
	if err != nil {
		return err
	}
	harnesses, err := c.List("AgentHarness")
	if err != nil {
		return err
	}
	actors, err := c.Actors()
	if err != nil {
		return err
	}
	sessions, err := c.List("Session")
	if err != nil {
		return err
	}

	providerDocs := map[string]map[string]any{}
	providerIDs := map[string]bool{}
	for _, d := range providers {
		providerDocs[idOf(d)] = d
		providerIDs[idOf(d)] = true
	}
	modelDocs := map[string]map[string]any{}
	modelIDs := map[string]bool{}
	for _, d := range models {
		modelDocs[idOf(d)] = d
		modelIDs[idOf(d)] = true
	}
	usageDocs := map[string]map[string]any{}
	usageIDs := map[string]bool{}
	for _, d := range usages {
		usageDocs[idOf(d)] = d
		usageIDs[idOf(d)] = true
	}
	harnessDocs := map[string]map[string]any{}
	harnessIDs := map[string]bool{}
	for _, d := range harnesses {
		harnessDocs[idOf(d)] = d
		harnessIDs[idOf(d)] = true
	}
	actorDocs := map[string]Actor{}
	actorIDs := map[string]bool{}
	for _, a := range actors {
		actorDocs[a.ID()] = a
		actorIDs[a.ID()] = true
	}
	sessionDocs := map[string]map[string]any{}
	sessionIDs := map[string]bool{}
	for _, s := range sessions {
		sessionDocs[idOf(s)] = s
		sessionIDs[idOf(s)] = true
	}

	wantProviders := migration008UnionIDs(plan.existingProviderIDs, migration008IDSet(plan.providerNames))
	wantModels := migration008UnionIDs(plan.existingModelIDs, migration008IDSet(plan.modelNames))
	wantUsages := migration008UnionIDs(plan.existingUsageIDs, migration008IDSet(plan.usageExpect))
	wantHarnesses := migration008UnionIDs(plan.existingHarnessIDs, migration008IDSet(plan.harnessNames))
	for _, check := range []struct {
		kind string
		got  map[string]bool
		want map[string]bool
	}{
		{"Provider", providerIDs, wantProviders},
		{"Model", modelIDs, wantModels},
		{"ModelUsage", usageIDs, wantUsages},
		{"AgentHarness", harnessIDs, wantHarnesses},
		{"Actor", actorIDs, plan.actorIDs},
		{"Session", sessionIDs, plan.sessionIDs},
	} {
		missing, extra := migration008SameIDSet(check.got, check.want)
		if len(missing) > 0 || len(extra) > 0 {
			return fmt.Errorf("migration 008 verification failed: %s id set mismatch (missing=%v extra=%v)", check.kind, missing, extra)
		}
	}

	for _, id := range plan.ProviderIDs {
		d := providerDocs[id]
		if typeOf(d) != "Provider" {
			return fmt.Errorf("migration 008 verification failed: %s has type %q, want Provider", id, typeOf(d))
		}
		if got := str(d, "name"); got != plan.providerNames[id] {
			return fmt.Errorf("migration 008 verification failed: %s name = %q, want canonical %q", id, got, plan.providerNames[id])
		}
		if !plan.existingProviderIDs[id] {
			// Newly backfilled providers carry NO invented endpoint/kind.
			if _, ok := d["endpoint"]; ok {
				return fmt.Errorf("migration 008 verification failed: backfilled %s invented endpoint %v", id, d["endpoint"])
			}
			if _, ok := d["kind"]; ok {
				return fmt.Errorf("migration 008 verification failed: backfilled %s invented kind %v", id, d["kind"])
			}
		} else {
			// Pre-existing metadata must survive the upsert unchanged.
			before := plan.existingProviderDocs[id]
			if str(before, "endpoint") != str(d, "endpoint") {
				return fmt.Errorf("migration 008 verification failed: %s endpoint changed during backfill", id)
			}
			if str(before, "kind") != str(d, "kind") {
				return fmt.Errorf("migration 008 verification failed: %s kind changed during backfill", id)
			}
		}
	}
	for _, id := range plan.ModelIDs {
		d := modelDocs[id]
		if typeOf(d) != "Model" {
			return fmt.Errorf("migration 008 verification failed: %s has type %q, want Model", id, typeOf(d))
		}
		if got := str(d, "name"); got != plan.modelNames[id] {
			return fmt.Errorf("migration 008 verification failed: %s name = %q, want canonical %q", id, got, plan.modelNames[id])
		}
		if got := str(d, "provider"); got != plan.modelProviders[id] {
			return fmt.Errorf("migration 008 verification failed: %s provider = %q, want %q", id, got, plan.modelProviders[id])
		}
	}
	for _, id := range plan.AgentHarnessIDs {
		d := harnessDocs[id]
		if typeOf(d) != "AgentHarness" {
			return fmt.Errorf("migration 008 verification failed: %s has type %q, want AgentHarness", id, typeOf(d))
		}
		if got := str(d, "name"); got != plan.harnessNames[id] {
			return fmt.Errorf("migration 008 verification failed: %s name = %q, want canonical %q", id, got, plan.harnessNames[id])
		}
	}
	for _, id := range plan.ModelUsageIDs {
		expect := plan.usageExpect[id]
		d := usageDocs[id]
		if typeOf(d) != "ModelUsage" {
			return fmt.Errorf("migration 008 verification failed: %s has type %q, want ModelUsage", id, typeOf(d))
		}
		if str(d, "model") != expect.ModelID || str(d, "session") != expect.SessionID || str(d, "at") != expect.At {
			return fmt.Errorf("migration 008 verification failed: %s = model %q session %q at %q, want model %q session %q at %q",
				id, str(d, "model"), str(d, "session"), str(d, "at"), expect.ModelID, expect.SessionID, expect.At)
		}
		// Honest absence: backfill never invents reasoning/activity/
		// telemetry, and ModelUsage has no provider edge.
		for _, prop := range []string{"reasoning_level", "activity", "telemetry", "provider"} {
			if _, ok := d[prop]; ok {
				return fmt.Errorf("migration 008 verification failed: backfilled %s invented %s %v", id, prop, d[prop])
			}
		}
	}

	// Actor harness assignments + existing explicit instance_of.
	for actorID, harnessID := range plan.ActorHarness {
		a := actorDocs[actorID]
		if a.InstanceOf() != harnessID {
			return fmt.Errorf("migration 008 verification failed: %s instance_of = %q, want %q", actorID, a.InstanceOf(), harnessID)
		}
	}
	for actorID, before := range plan.actorInstanceOf {
		a := actorDocs[actorID]
		if a.ActorType() != plan.actorTypes[actorID] {
			return fmt.Errorf("migration 008 verification failed: %s actor_type changed from %q to %q", actorID, plan.actorTypes[actorID], a.ActorType())
		}
		if _, assigned := plan.ActorHarness[actorID]; assigned {
			continue
		}
		if a.InstanceOf() != before {
			return fmt.Errorf("migration 008 verification failed: %s instance_of changed from %q to %q", actorID, before, a.InstanceOf())
		}
	}

	// Legacy Session telemetry is immutable to the backfill.
	for sid, before := range plan.sessionLegacy {
		d := sessionDocs[sid]
		model, hasModel := d["model"]
		provider, hasProvider := d["provider"]
		modelStr, _ := model.(string)
		providerStr, _ := provider.(string)
		if hasModel != before.HasModel || modelStr != before.Model ||
			hasProvider != before.HasProvider || providerStr != before.Provider {
			return fmt.Errorf("migration 008 verification failed: %s legacy telemetry changed (model %q/%v provider %q/%v)",
				sid, modelStr, hasModel, providerStr, hasProvider)
		}
	}
	return nil
}

func migration008IDSet[V any](m map[string]V) map[string]bool {
	out := make(map[string]bool, len(m))
	for id := range m {
		out[id] = true
	}
	return out
}

// errMigration008StateUnproven is the default already-008/no-record
// refusal: the pre-migration state is unavailable, so auto-certifying the
// stored documents would be dishonest. The operator must explicitly accept
// the checks that remain possible.
var errMigration008StateUnproven = errors.New("migration 008: the schema is already at 008 but MigrationRecord/008 is absent; the pre-migration state is unavailable, so the stored Provider/Model/ModelUsage/AgentHarness documents cannot be proven to be this migration's backfill. Refusing to auto-record. Re-run `aglog migrate 008 --accept-migrated-state` to run the idempotent backfill and the checks that are possible")

// applyMigration008 is migration 008's apply body with the verification
// step injected (the migration-007 testability precedent). verify accepts
// the canonical func(*Client, *Migration008Plan) error hook or a
// func(*Client) error hook. Optional trailing arguments are the operator's
// --accept-migrated-state acknowledgement (bool), a complete
// MigrationApplyOptions value, or a []string of --harness overrides.
func applyMigration008(c *Client, verify any, args ...any) error {
	opts := MigrationApplyOptions{}
	for _, arg := range args {
		switch v := arg.(type) {
		case bool:
			opts.AcceptMigratedState = v
		case MigrationApplyOptions:
			opts = v
		case []string:
			opts.HarnessOverrides = v
		case nil:
		default:
			return fmt.Errorf("migration 008: unsupported apply option %T", arg)
		}
	}
	return applyMigration008WithOptions(c, verify, opts)
}

// adaptMigration008Verify normalizes the supported verification-hook shapes
// so tests can inject a failure without depending on the plan type.
func adaptMigration008Verify(verify any) func(*Client, *Migration008Plan) error {
	switch f := verify.(type) {
	case nil:
		return nil
	case func(*Client, *Migration008Plan) error:
		return f
	case func(*Client) error:
		return func(c *Client, _ *Migration008Plan) error { return f(c) }
	default:
		return func(*Client, *Migration008Plan) error {
			return fmt.Errorf("migration 008: unsupported verification hook %T", verify)
		}
	}
}

func applyMigration008WithOptions(c *Client, verify any, opts MigrationApplyOptions) error {
	verifyFn := adaptMigration008Verify(verify)
	if verifyFn == nil {
		// Fail closed before ANY write: the production registry always
		// injects verifyMigration008Applied; a nil hook is a test-helper
		// mistake and must never silently skip the honest-record gate.
		return errors.New("migration 008: nil verification hook — refusing to apply without the honest-record gate")
	}
	overrides, err := parseMigration008HarnessOverrides(opts.HarnessOverrides)
	if err != nil {
		return err // before ANY write, including the schema commit
	}
	schema, err := c.ListSchema()
	if err != nil {
		return err
	}
	if !schemaHas008(schema) {
		ops, err := migration008OpsFor(schema)
		if err != nil {
			return err
		}
		if len(ops) == 0 {
			return errors.New("migration 008: schema is not canonical 008 but no native operations were planned — refusing to guess a repair")
		}
		// Build the plan before the schema commit so data/override errors
		// are caught before any write. The plan reads only pre-existing
		// state; the new classes have no documents yet.
		plan, err := buildMigration008Plan(c, schema, overrides)
		if err != nil {
			return err
		}
		if err := c.ApplyMigration(ops, "aglog",
			"migration 008 shared-model-telemetry (Provider/Model/ModelUsage/AgentHarness + Actor.instance_of)"); err != nil {
			return err
		}
		if err := applyMigration008Backfill(c, plan); err != nil {
			return err
		}
		if verifyFn != nil {
			if err := verifyFn(c, plan); err != nil {
				return err
			}
		}
		return writeMigrationRecord(c, "008", migration008Description)
	}

	// Already-008 schema. Re-apply after full success is a no-op (record
	// present). The crash-resume state (no record) cannot be auto-certified
	// from a self-snapshot; the operator flag runs the idempotent backfill
	// and the checks that remain possible.
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil {
		return err
	} else if found {
		return nil
	}
	if !opts.AcceptMigratedState {
		return errMigration008StateUnproven
	}
	plan, err := buildMigration008Plan(c, schema, overrides)
	if err != nil {
		return err
	}
	if err := applyMigration008Backfill(c, plan); err != nil {
		return err
	}
	if verifyFn != nil {
		if err := verifyFn(c, plan); err != nil {
			return fmt.Errorf("migration 008 --accept-migrated-state checks failed: %w", err)
		}
	}
	return writeMigrationRecord(c, "008", migration008Description)
}

// migration008DryRun is the flag-free dry-run entry point.
func migration008DryRun(c *Client) (MigrationDryRun, error) {
	return migration008DryRunWithOptions(c, MigrationApplyOptions{})
}

// migration008DryRunWithOptions previews the native schema operations and
// the backfill plan (including repeatable --harness overrides) without
// writing anything.
func migration008DryRunWithOptions(c *Client, opts MigrationApplyOptions) (MigrationDryRun, error) {
	schema, err := c.ListSchema()
	if err != nil {
		return MigrationDryRun{}, err
	}
	ops, err := migration008OpsFor(schema)
	if err != nil {
		return MigrationDryRun{}, err
	}
	res := MigrationDryRun{}
	if len(ops) == 0 {
		res = MigrationDryRun{InstanceOperations: 0, SchemaOperations: 0, PostSchema: schema}
	} else {
		res, err = c.MigrationDryRun(ops)
		if err != nil {
			return MigrationDryRun{}, err
		}
	}
	overrides, err := parseMigration008HarnessOverrides(opts.HarnessOverrides)
	if err != nil {
		return MigrationDryRun{}, err
	}
	plan, err := buildMigration008Plan(c, schema, overrides)
	if err != nil {
		return MigrationDryRun{}, err
	}
	res.BackfillPlan = plan
	return res, nil
}

var migration008 = Migration{
	ID:          "008",
	Description: migration008Description,
	DryRun: func(c *Client) (MigrationDryRun, error) {
		return migration008DryRun(c)
	},
	DryRunWithOptions: func(c *Client, opts MigrationApplyOptions) (MigrationDryRun, error) {
		return migration008DryRunWithOptions(c, opts)
	},
	Apply: func(c *Client) error {
		return applyMigration008(c, verifyMigration008Applied)
	},
	ApplyWithOptions: func(c *Client, opts MigrationApplyOptions) error {
		return applyMigration008WithOptions(c, verifyMigration008Applied, opts)
	},
}
