package internal

// Migration-008 conformance fixture tripwires and live-vs-fixture
// conformance tests (spec §3.3 + the parent plan's Task 6).
//
// Two layers, following the established fixture discipline (serve_test.go):
//  1. tripwires decode the COMMITTED spec/fixtures/v1 goldens and pin their
//     semantic content, so the fixture files themselves are verified, not
//     just the renderer that produced them;
//  2. live conformance tests seed the corpus into a real database on the
//     named testenv instance and prove the production paths (FetchGraph,
//     the /doc handler, the real migration-008 backfill) emit the same
//     bytes the goldens committed.
//
// The days-window golden is fixed-clock-only (the live cutoff is wall-clock,
// the review.json precedent), so it is covered by tripwires alone.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
)

// fixtureDecodeJSONPath reads a fixture file at the given path and decodes
// it with UseNumber fidelity — the same decoding rule the /doc wire contract
// pins — so numeric lexemes compare exactly against live read-back documents.
func fixtureDecodeJSONPath(t *testing.T, path string) any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read committed fixture %s: %v", path, err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("decode committed fixture %s: %v", path, err)
	}
	return v
}

// fixtureDecodeJSON decodes a committed §3.3 fixture by name (relative to
// the package directory).
func fixtureDecodeJSON(t *testing.T, name string) any {
	t.Helper()
	return fixtureDecodeJSONPath(t, filepath.Join("..", "spec", "fixtures", "v1", name))
}

// fixtureDecodeGraph decodes a committed graph fixture into the wire DTO.
func fixtureDecodeGraph(t *testing.T, name string) GraphJSON {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "spec", "fixtures", "v1", name))
	if err != nil {
		t.Fatalf("read committed fixture %s: %v", name, err)
	}
	var g GraphJSON
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatalf("decode committed fixture %s: %v", name, err)
	}
	return g
}

// fixtureGraphNode returns the named node, or nil.
func fixtureGraphNode(g GraphJSON, id string) *Node {
	for i := range g.Nodes {
		if g.Nodes[i].ID == id {
			return &g.Nodes[i]
		}
	}
	return nil
}

// fixtureAssertNoDangling pins the global no-dangling invariant (spec §3.2):
// every emitted link has both endpoints in the node set.
func fixtureAssertNoDangling(t *testing.T, g GraphJSON, name string) {
	t.Helper()
	ids := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		ids[n.ID] = true
	}
	for _, l := range g.Links {
		if !ids[l.Source] || !ids[l.Target] {
			t.Fatalf("%s: dangling link %v (endpoints not in node set)", name, l)
		}
	}
}

// TestFixture008GraphAllTypesAndRels pins graph.json's normative §3.3
// property: the All-Projects fixture exercises all 12 node types and all 21
// link.rels — including migration 008's Provider/Model/ModelUsage/
// AgentHarness nodes, the provider/model/activity/instance_of rels and
// ModelUsage→Session via the existing session rel — with no dangling edge.
func TestFixture008GraphAllTypesAndRels(t *testing.T) {
	g := fixtureDecodeGraph(t, "graph.json")
	wantTypes := []string{"Actor", "Project", "Session", "Activity", "Knowledge", "Concept",
		"Artifact", "Repository", "Provider", "Model", "ModelUsage", "AgentHarness"}
	types := map[string]bool{}
	for _, n := range g.Nodes {
		types[n.Type] = true
	}
	for _, want := range wantTypes {
		if !types[want] {
			t.Fatalf("graph.json missing node type %s: %v", want, types)
		}
	}
	wantRels := []string{"actor", "project", "session", "part_of", "mentions", "produced",
		"related_to", "discovered_in", "about", "supersedes", "repository", "repositories",
		"co_mention", "parent", "actors", "operated_by", "references",
		"provider", "model", "activity", "instance_of"}
	rels := map[string]bool{}
	for _, l := range g.Links {
		rels[l.Rel] = true
	}
	for _, want := range wantRels {
		if !rels[want] {
			t.Fatalf("graph.json missing link.rel %s: %v", want, rels)
		}
	}
	fixtureAssertNoDangling(t, g, "graph.json")
	// The identical-use pair (§3.3): two runtime usages with identical
	// provider/model/session/reasoning/at values and distinct ids.
	pairA := fixtureGraphNode(g, fixtureUsagePairOneID)
	pairB := fixtureGraphNode(g, fixtureUsagePairTwoID)
	if pairA == nil || pairB == nil {
		t.Fatalf("graph.json missing the identical-use pair: %v / %v", pairA, pairB)
	}
	if pairA.Model != pairB.Model || pairA.Session != pairB.Session ||
		pairA.At != pairB.At || pairA.ReasoningLevel != pairB.ReasoningLevel {
		t.Fatalf("identical-use pair fields diverged: %+v vs %+v", pairA, pairB)
	}
	// The same model name under two providers: two Model nodes with their
	// respective Provider edges.
	for _, id := range []string{"Model/openai/gpt-4", "Model/azure/gpt-4"} {
		m := fixtureGraphNode(g, id)
		if m == nil || m.Provider == "" {
			t.Fatalf("graph.json missing model node with provider field: %s", id)
		}
	}
	if fixtureGraphNode(g, "Model/openai/gpt-4").Provider != "Provider/openai" ||
		fixtureGraphNode(g, "Model/azure/gpt-4").Provider != "Provider/azure" {
		t.Fatal("same-name models must carry their respective provider edges")
	}
}

// TestFixture008GraphProjectSharedTripwire pins graph-project-shared.json
// (§3.3): the scoped Project/xdmod graph carries the shared Provider/Model/
// AgentHarness nodes reached by its own usages/actors; the other human's
// actors, sessions, activities and usages are absent; unlinked globals are
// excluded until reached; no edge dangles (the scoped project's co_mention
// edge to the out-of-scope project is suppressed, never serialized).
func TestFixture008GraphProjectSharedTripwire(t *testing.T) {
	g := fixtureDecodeGraph(t, "graph-project-shared.json")
	has := func(id string) bool { return fixtureGraphNode(g, id) != nil }
	// Shared nodes ARE visible — reached by this project's own usages/actors.
	for _, id := range []string{"Provider/openai", "Provider/azure", "Model/openai/gpt-4",
		"Model/azure/gpt-4", "AgentHarness/hermes",
		fixtureUsageRuntimeHighID, fixtureUsageRuntimeLowID, fixtureUsageAzureID,
		fixtureUsageActOldID, fixtureBackfillUsageID()} {
		if !has(id) {
			t.Fatalf("project-scoped fixture missing in-scope node %s", id)
		}
	}
	// The other human's actors, sessions, activities and usages are absent
	// — her use of the shared model alone never leaks her graph.
	for _, id := range []string{"Actor/maria", "Actor/maria/hermes", "Session/s3",
		"Project/model-eval", fixtureUsagePairOneID, fixtureUsagePairTwoID} {
		if has(id) {
			t.Fatalf("project-scoped fixture leaked out-of-scope node %s", id)
		}
	}
	// Unlinked globals are excluded until an in-scope usage/actor reaches them.
	for _, id := range []string{"Provider/together", "Model/together/llama-4", "AgentHarness/claude-code"} {
		if has(id) {
			t.Fatalf("project-scoped fixture leaked unlinked global %s", id)
		}
	}
	// No dangling edge — in particular the scoped project's co_mention edge
	// to the out-of-scope project is suppressed entirely.
	fixtureAssertNoDangling(t, g, "graph-project-shared.json")
	for _, l := range g.Links {
		if l.Rel == "co_mention" {
			t.Fatalf("co_mention edge must be suppressed when the pair's other endpoint is out of scope: %v", l)
		}
	}
	// The mirror direction holds too: scoped to the OTHER project, the
	// shared nodes are reached by maria's usages alone while jamie's
	// sessions stay invisible — rendered through the same helper the
	// fixture uses, so the corpus cannot regress asymmetrically.
	corpus := fixtureCorpus()
	maria := fixtureProjectScope(corpus, "Project/model-eval")
	mg := BuildGraph(maria.actors, maria.projects, maria.sessions, maria.activities,
		maria.knowledge, maria.concepts, maria.artifacts, maria.repositories,
		maria.identityEntries, GraphExtra{Providers: corpus.providers, Models: corpus.models,
			ModelUsages: corpus.modelUsages, AgentHarnesses: corpus.agentHarnesses, ProjectScoped: true})
	mHas := func(id string) bool { return fixtureGraphNode(mg, id) != nil }
	for _, id := range []string{"Provider/openai", "Model/openai/gpt-4", "AgentHarness/hermes",
		"Actor/maria", "Actor/maria/hermes", fixtureUsagePairOneID} {
		if !mHas(id) {
			t.Fatalf("model-eval scope missing in-scope node %s", id)
		}
	}
	for _, id := range []string{"Provider/azure", "Session/s1", "Session/s2", "Actor/jamie",
		fixtureUsageAzureID, fixtureBackfillUsageID()} {
		if mHas(id) {
			t.Fatalf("model-eval scope leaked jamie-side node %s", id)
		}
	}
	fixtureAssertNoDangling(t, mg, "model-eval scope")
}

// TestFixture008GraphDaysWindowTripwire pins graph-days-window.json (§3.3):
// at days=1 (fixed clock, cutoff 2026-11-29T12:00:00Z) the window applies to
// Activity/Knowledge only — session-level ModelUsage follows its session
// (even with an `at` far outside the window: ModelUsage.at is never
// windowed), activity-linked ModelUsage follows activity presence, and no
// edge dangles.
func TestFixture008GraphDaysWindowTripwire(t *testing.T) {
	g := fixtureDecodeGraph(t, "graph-days-window.json")
	has := func(id string) bool { return fixtureGraphNode(g, id) != nil }
	// The window removed a1/a2 and k1/k2 (at before the cutoff)…
	for _, id := range []string{"Activity/a1", "Activity/a2", "Knowledge/k1", "Knowledge/k2"} {
		if has(id) {
			t.Fatalf("days-window fixture leaked out-of-window node %s", id)
		}
	}
	// …but kept the in-window a3/a4 and every session (sessions are never
	// windowed).
	for _, id := range []string{"Activity/a3", "Activity/a4", "Session/s1", "Session/s2", "Session/s3"} {
		if !has(id) {
			t.Fatalf("days-window fixture missing in-scope node %s", id)
		}
	}
	// Session-level usage follows its session — including the usage whose
	// at=2026-11-15 is far outside the window: ModelUsage.at is not the
	// window key.
	if !has(fixtureUsageRuntimeLowID) {
		t.Fatal("session-level usage with out-of-window at must stay (at is not windowed)")
	}
	if n := fixtureGraphNode(g, fixtureUsageRuntimeLowID); n.At != "2026-11-15T09:00:00Z" {
		t.Fatalf("usage at must round-trip unwindowed, got %q", n.At)
	}
	// Activity-linked usage follows activity presence: u1's a3 is in the
	// window, u4's a1 is not.
	if !has(fixtureUsageRuntimeHighID) {
		t.Fatal("activity-linked usage on the in-window a3 must stay")
	}
	if has(fixtureUsageActOldID) {
		t.Fatal("activity-linked usage on the out-of-window a1 must disappear with its activity")
	}
	// The unlinked globals are still discoverable in an All-Projects
	// windowed read (untyped branches are not windowed).
	for _, id := range []string{"Provider/together", "Model/together/llama-4", "AgentHarness/claude-code"} {
		if !has(id) {
			t.Fatalf("days-window All-Projects fixture missing unlinked global %s", id)
		}
	}
	fixtureAssertNoDangling(t, g, "graph-days-window.json")
}

// TestFixture008DocModelUsagePair pins the two runtime /doc goldens (§3.3):
// the same model at two reasoning levels, distinct per-use ids, and the
// supplied reasoning/activity/telemetry values round-trip verbatim while
// absent optionals stay absent.
func TestFixture008DocModelUsagePair(t *testing.T) {
	high := fixtureDecodeJSON(t, "doc-model-usage.json").(map[string]any)
	low := fixtureDecodeJSON(t, "doc-model-usage-2.json").(map[string]any)
	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	if str(high, "model") != str(low, "model") || str(high, "model") != "Model/openai/gpt-4" {
		t.Fatalf("the two runtime fixtures must be the same model: %v / %v", high, low)
	}
	if str(high, "reasoning_level") == str(low, "reasoning_level") {
		t.Fatalf("the two runtime fixtures must carry different reasoning levels: %v", str(high, "reasoning_level"))
	}
	if str(high, "@id") == str(low, "@id") {
		t.Fatal("per-use ids must be distinct")
	}
	// Supplied values round-trip verbatim (no normalization invented).
	if str(high, "reasoning_level") != "high" || str(high, "activity") != "Activity/a3" ||
		str(high, "session") != "Session/s2" || str(high, "at") != "2026-11-29T12:10:00Z" {
		t.Fatalf("doc-model-usage.json fields drifted: %v", high)
	}
	tel, ok := high["telemetry"].(map[string]any)
	if !ok {
		t.Fatalf("doc-model-usage.json must carry telemetry: %v", high)
	}
	if fmt.Sprint(tel["prompt_tokens"]) != "128" || fmt.Sprint(tel["completion_tokens"]) != "307" ||
		fmt.Sprint(tel["latency_ms"]) != "4211" {
		t.Fatalf("telemetry values must round-trip verbatim: %v", tel)
	}
	// The lean usage: absent optionals stay absent, never null or empty.
	for _, absent := range []string{"activity", "telemetry"} {
		if _, ok := low[absent]; ok {
			t.Fatalf("doc-model-usage-2.json must omit %s (absent stays absent): %v", absent, low)
		}
	}
	if str(low, "reasoning_level") != "low" || str(low, "at") != "2026-11-15T09:00:00Z" {
		t.Fatalf("doc-model-usage-2.json fields drifted: %v", low)
	}
}

// TestFixture008BackfillDocsHonest pins the two backfill goldens (§3.3 +
// M008-AC-6): the backfilled legacy ModelUsage carries ONLY model/session/
// at — reasoning_level, activity and telemetry stay absent (unknowns are not
// fabricated), at is the session's started_at (no timestamp substitution) —
// and the backfilled Provider carries name only, with endpoint and kind
// absent. The id is the production deterministic ModelUsageID construction.
func TestFixture008BackfillDocsHonest(t *testing.T) {
	usage := fixtureDecodeJSON(t, "doc-model-usage-backfill.json").(map[string]any)
	provider := fixtureDecodeJSON(t, "doc-provider-backfill.json").(map[string]any)

	str := func(m map[string]any, k string) string { v, _ := m[k].(string); return v }
	if got := str(usage, "@id"); got != fixtureBackfillUsageID() || got != ModelUsageID("Session/s1", "Model/openai/gpt-4") {
		t.Fatalf("backfilled usage id must be the production ModelUsageID: %q", got)
	}
	if str(usage, "model") != "Model/openai/gpt-4" || str(usage, "session") != "Session/s1" {
		t.Fatalf("backfilled usage model/session drifted: %v", usage)
	}
	// at = the session's started_at — never migration time.
	if str(usage, "at") != "2026-11-29T09:00:00Z" {
		t.Fatalf("backfilled usage at must be Session.started_at, got %q", str(usage, "at"))
	}
	// Honest absence: exactly the required keys plus @id/@type.
	wantKeys := map[string]bool{"@id": true, "@type": true, "model": true, "session": true, "at": true}
	for k := range usage {
		if !wantKeys[k] {
			t.Fatalf("backfilled usage fabricated key %q: %v", k, usage)
		}
	}
	for k := range wantKeys {
		if _, ok := usage[k]; !ok {
			t.Fatalf("backfilled usage missing required key %q: %v", k, usage)
		}
	}

	if str(provider, "@id") != "Provider/openai" || str(provider, "name") != "OpenAI" {
		t.Fatalf("backfilled provider identity/name drifted: %v", provider)
	}
	for _, absent := range []string{"endpoint", "kind"} {
		if _, ok := provider[absent]; ok {
			t.Fatalf("backfilled provider fabricated %q: %v", absent, provider)
		}
	}
}

// TestFixture008ErrorInvalidSubject pins error-invalid-subject.json: the
// §3.2 envelope for a ModelUsage /link subject — 400 invalid_subject with
// the exact contract message, byte-equal to what the CLI, MCP and HTTP
// surfaces answer (their live-path twins pin the behavior). The want side
// goes through the same errorEnvelope construction writeErr uses; the
// JSON round-trip normalizes the inner map type so DeepEqual compares
// against the decoded fixture.
func TestFixture008ErrorInvalidSubject(t *testing.T) {
	got := fixtureDecodeJSON(t, "error-invalid-subject.json")
	wantRaw, err := json.Marshal(errorEnvelope("invalid_subject", "ModelUsage is not a valid link subject"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(wantRaw))
	dec.UseNumber()
	var want any
	if err := dec.Decode(&want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("error-invalid-subject.json = %v, want %v", got, want)
	}
}

// TestFixture008ClusterThinSingletons pins cluster.json over the
// 12-node-type universe (§3.3): assignments cover every graph.json node id,
// counts match, and migration 008's four thin types (Provider, Model,
// ModelUsage, AgentHarness) cluster as singletons.
func TestFixture008ClusterThinSingletons(t *testing.T) {
	cluster := fixtureDecodeJSON(t, "cluster.json").(map[string]any)
	assignments, ok := cluster["assignments"].(map[string]any)
	if !ok {
		t.Fatalf("cluster.json assignments shape: %v", cluster)
	}
	g := fixtureDecodeGraph(t, "graph.json")
	if len(assignments) != len(g.Nodes) {
		t.Fatalf("cluster assignments must cover every graph node: %d vs %d", len(assignments), len(g.Nodes))
	}
	members := map[string]int{}
	for _, cid := range assignments {
		members[cid.(string)]++
	}
	counts, _ := cluster["counts"].(map[string]any)
	if fmt.Sprint(counts["nodes"]) != fmt.Sprint(len(assignments)) ||
		fmt.Sprint(counts["clusters"]) != fmt.Sprint(len(members)) {
		t.Fatalf("cluster counts drifted: %v (assignments %d, clusters %d)", counts, len(assignments), len(members))
	}
	// Every thin-type node is a singleton assignment.
	singletons := 0
	for id, cid := range assignments {
		if hasAnyPrefix(id, "Provider/", "Model/", "ModelUsage/", "AgentHarness/") {
			if members[cid.(string)] != 1 {
				t.Fatalf("thin node %s must be a singleton cluster, cluster %s has %d members", id, cid, members[cid.(string)])
			}
			singletons++
		}
	}
	if singletons == 0 {
		t.Fatal("cluster.json must include the four migration-008 thin types")
	}
}

// hasAnyPrefix reports whether s starts with any of the prefixes.
func hasAnyPrefix(s string, prefixes ...string) bool {
	for _, p := range prefixes {
		if len(s) >= len(p) && s[:len(p)] == p {
			return true
		}
	}
	return false
}

// normalizeGraphForCompare renders a GraphJSON into the order-insensitive
// form the /graph contract allows (§3.2: node and link order are
// unspecified): nodes sorted by id, links sorted by source/target/rel,
// marshaled with the same UseNumber decoding on both sides.
func normalizeGraphForCompare(t *testing.T, g GraphJSON) any {
	t.Helper()
	sort.Slice(g.Nodes, func(i, j int) bool { return g.Nodes[i].ID < g.Nodes[j].ID })
	sort.Slice(g.Links, func(i, j int) bool {
		if g.Links[i].Source != g.Links[j].Source {
			return g.Links[i].Source < g.Links[j].Source
		}
		if g.Links[i].Target != g.Links[j].Target {
			return g.Links[i].Target < g.Links[j].Target
		}
		return g.Links[i].Rel < g.Links[j].Rel
	})
	b, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

// fixtureDecodeGraphPath decodes a committed graph fixture at the given
// path into the wire DTO.
func fixtureDecodeGraphPath(t *testing.T, path string) GraphJSON {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read committed fixture %s: %v", path, err)
	}
	var g GraphJSON
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatalf("decode committed fixture %s: %v", path, err)
	}
	return g
}

// TestGraphFixturesLiveReadBackConformance is the /graph and /doc
// counterpart of the timeline/knowledge live conformance tests: seed the
// fixture corpus into a real database and prove the production FetchGraph
// paths — the All-Projects read and the project-scoped link-scoped
// projection — and the /doc handler emit exactly the committed goldens.
// The days-window golden is fixed-clock-only and is covered by its
// tripwire (the live cutoff is wall-clock, the review.json precedent).
func TestGraphFixturesLiveReadBackConformance(t *testing.T) {
	// Resolve the fixture paths before setupCmdDB: that helper chdirs to
	// a temp directory, so the repo-relative fixture path must be resolved
	// first.
	graphFixtures := map[string]GraphJSON{
		"graph.json":                fixtureDecodeGraphPath(t, filepath.Join("..", "spec", "fixtures", "v1", "graph.json")),
		"graph-project-shared.json": fixtureDecodeGraphPath(t, filepath.Join("..", "spec", "fixtures", "v1", "graph-project-shared.json")),
	}
	docFixtures := map[string]any{}
	for _, name := range []string{"doc-model-usage.json", "doc-model-usage-2.json",
		"doc-model-usage-backfill.json", "doc-provider-backfill.json"} {
		docFixtures[name] = fixtureDecodeJSONPath(t, filepath.Join("..", "spec", "fixtures", "v1", name))
	}

	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedFixtureCorpus(t, c)

	// All-Projects read == graph.json (node/link order is unspecified, so
	// BOTH sides normalize before comparing).
	liveAll, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatalf("live All-Projects graph: %v", err)
	}
	if got, want := normalizeGraphForCompare(t, liveAll), normalizeGraphForCompare(t, graphFixtures["graph.json"]); !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", "  ")
		wj, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("live All-Projects /graph does not match graph.json:\nlive:\n%s\nfixture:\n%s", gj, wj)
	}

	// Project-scoped read == graph-project-shared.json.
	liveScoped, err := FetchGraph(c, GraphOptions{ProjectID: "Project/xdmod"})
	if err != nil {
		t.Fatalf("live project-scoped graph: %v", err)
	}
	if got, want := normalizeGraphForCompare(t, liveScoped), normalizeGraphForCompare(t, graphFixtures["graph-project-shared.json"]); !reflect.DeepEqual(got, want) {
		gj, _ := json.MarshalIndent(got, "", "  ")
		wj, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("live project-scoped /graph does not match graph-project-shared.json:\nlive:\n%s\nfixture:\n%s", gj, wj)
	}

	// /doc round-trips: the four migration-008 document goldens, read
	// through the production HTTP handler with UseNumber fidelity.
	ts := httptest.NewServer(BuildMux(c, ""))
	t.Cleanup(ts.Close)
	docPaths := map[string]string{
		"doc-model-usage.json":          fixtureUsageRuntimeHighID,
		"doc-model-usage-2.json":        fixtureUsageRuntimeLowID,
		"doc-model-usage-backfill.json": fixtureBackfillUsageID(),
		"doc-provider-backfill.json":    "Provider/openai",
	}
	for name, id := range docPaths {
		code, body := httpBody(t, ts.URL+"/api/v1/doc?id="+id)
		if code != http.StatusOK {
			t.Fatalf("GET /doc %s: %d %s", id, code, body)
		}
		dec := json.NewDecoder(bytes.NewReader([]byte(body)))
		dec.UseNumber()
		var got any
		if err := dec.Decode(&got); err != nil {
			t.Fatalf("decode live /doc %s: %v", id, err)
		}
		if !reflect.DeepEqual(got, docFixtures[name]) {
			gj, _ := json.MarshalIndent(got, "", "  ")
			wj, _ := json.MarshalIndent(docFixtures[name], "", "  ")
			t.Fatalf("live /doc %s does not match %s:\nlive:\n%s\nfixture:\n%s", id, name, gj, wj)
		}
	}
}

// fixturePre008CorpusDocs renders the corpus's PRE-migration-008 documents
// as raw maps: the seeded-007 state the migration's backfill ran over — the
// same documents minus the four 008 classes, and actors without
// instance_of (a 008 property). Sessions carry the legacy telemetry
// strings exactly as session start wrote them.
func fixturePre008CorpusDocs() []map[string]any {
	corpus := fixtureCorpus()
	docs := []map[string]any{}
	for _, e := range corpus.identityEntries {
		docs = append(docs, e.Raw())
	}
	for _, a := range corpus.actors {
		if a.OperatedBy() == "" {
			raw := a.Raw()
			delete(raw, "instance_of")
			docs = append(docs, raw)
		}
	}
	for _, a := range corpus.actors {
		if a.OperatedBy() != "" {
			raw := a.Raw()
			delete(raw, "instance_of")
			docs = append(docs, raw)
		}
	}
	for _, r := range corpus.repositories {
		docs = append(docs, r.Raw())
	}
	for _, e := range corpus.nameEntries {
		docs = append(docs, e.Raw())
	}
	for _, p := range corpus.projects {
		docs = append(docs, p.Raw())
	}
	for _, c := range corpus.concepts {
		docs = append(docs, c.Raw())
	}
	for _, s := range corpus.sessions {
		docs = append(docs, s.Raw())
	}
	for _, a := range corpus.artifacts {
		docs = append(docs, a.Raw())
	}
	for _, a := range corpus.activities {
		docs = append(docs, a.Raw())
	}
	for _, k := range corpus.knowledge {
		docs = append(docs, k.Raw())
	}
	return docs
}

// TestBackfillFixtureLiveReadBackConformance proves the backfill goldens
// derive from the production migration (plan Task 6): seed the corpus's
// pre-008 documents into a canonical-007 database, run the REAL
// migration-008 apply, and compare the backfilled Provider and ModelUsage
// documents against the committed fixtures — with every unknown honestly
// absent. The harness backfill must also reproduce the fixture corpus's
// post-backfill state (the shared AgentHarness/hermes derived from both
// owner-qualified agents' last actor-id segment).
func TestBackfillFixtureLiveReadBackConformance(t *testing.T) {
	// Resolve goldens before the DB helper chdirs.
	wantProvider := fixtureDecodeJSONPath(t, filepath.Join("..", "spec", "fixtures", "v1", "doc-provider-backfill.json"))
	wantUsage := fixtureDecodeJSONPath(t, filepath.Join("..", "spec", "fixtures", "v1", "doc-model-usage-backfill.json"))

	c := setupMigration008FoundationAt007(t, fixturePre008CorpusDocs())
	m, ok := migrationByID("008")
	if !ok {
		t.Fatal("migration 008 not registered")
	}
	if err := m.Apply(c); err != nil {
		t.Fatalf("apply migration 008: %v", err)
	}
	if _, found, err := c.GetOne("MigrationRecord/008"); err != nil || !found {
		t.Fatalf("MigrationRecord/008 missing: found=%v err=%v", found, err)
	}

	// The backfilled Provider — production output == the committed golden.
	provider, found, err := c.GetOne("Provider/openai")
	if err != nil || !found {
		t.Fatalf("backfilled provider missing: found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(provider, wantProvider) {
		pj, _ := json.MarshalIndent(provider, "", "  ")
		wj, _ := json.MarshalIndent(wantProvider, "", "  ")
		t.Fatalf("backfilled provider != doc-provider-backfill.json:\nlive:\n%s\nfixture:\n%s", pj, wj)
	}

	// The backfilled legacy ModelUsage — deterministic id, at = the
	// session's started_at, honest absence.
	usage, found, err := c.GetOne(fixtureBackfillUsageID())
	if err != nil || !found {
		t.Fatalf("backfilled usage missing: found=%v err=%v", found, err)
	}
	if !reflect.DeepEqual(usage, wantUsage) {
		uj, _ := json.MarshalIndent(usage, "", "  ")
		wj, _ := json.MarshalIndent(wantUsage, "", "  ")
		t.Fatalf("backfilled usage != doc-model-usage-backfill.json:\nlive:\n%s\nfixture:\n%s", uj, wj)
	}

	// No invention: this corpus yields exactly one provider, one model,
	// one backfilled usage and one harness (the shared hermes harness both
	// owner-qualified agents derive). The corpus's other 008 documents are
	// runtime products, not backfill products.
	providers, err := c.Providers()
	if err != nil || len(providers) != 1 {
		t.Fatalf("backfill must create exactly one provider: %v (%v)", providers, err)
	}
	models, err := c.Models()
	if err != nil || len(models) != 1 || models[0].ID() != "Model/openai/gpt-4" {
		t.Fatalf("backfill must create exactly one model: %v (%v)", models, err)
	}
	usages, err := c.ModelUsages()
	if err != nil || len(usages) != 1 {
		t.Fatalf("backfill must create exactly one usage: %v (%v)", usages, err)
	}
	harnesses, err := c.AgentHarnesses()
	if err != nil || len(harnesses) != 1 || harnesses[0].ID() != "AgentHarness/hermes" ||
		harnesses[0].Name() != "hermes" {
		t.Fatalf("backfill must derive the one shared harness: %v (%v)", harnesses, err)
	}

	// The harness backfill reproduced the fixture corpus's post-backfill
	// state: both owner-qualified hermes agents run the shared harness;
	// humans get none.
	actors, err := c.Actors()
	if err != nil {
		t.Fatal(err)
	}
	actorByID := map[string]Actor{}
	for _, a := range actors {
		actorByID[a.ID()] = a
	}
	if actorByID["Actor/jamie/hermes"].InstanceOf() != "AgentHarness/hermes" ||
		actorByID["Actor/maria/hermes"].InstanceOf() != "AgentHarness/hermes" {
		t.Fatalf("derived harness assignments wrong: %v", actorByID)
	}
	if actorByID["Actor/jamie"].InstanceOf() != "" || actorByID["Actor/maria"].InstanceOf() != "" {
		t.Fatal("human actors must not gain instance_of")
	}

	// Legacy Session telemetry is untouched by the backfill.
	s1, found, err := c.GetOne("Session/s1")
	if err != nil || !found {
		t.Fatalf("Session/s1 missing: found=%v err=%v", found, err)
	}
	if str(s1, "provider") != "OpenAI" || str(s1, "model") != "GPT-4" {
		t.Fatalf("legacy Session strings must stay exactly as written: %v", s1)
	}
}

// --- AC-4 gap closure -------------------------------------------------------

// TestRemintOldRefPinsRetainLegacyActor closes the one M008-AC-4 clause the
// committed re-mint tests did not pin: "old commit-pinned reads retain the
// old id". TerminusDB history is immutable, so a read pinned to the
// pre-remint head still resolves the legacy actor with its pre-remint
// shape, while a head read no longer finds it — external references and
// saved pins are operator-updated (spec §3.2 re-mint step 4 note), never
// rewritten in place by the re-mint.
func TestRemintOldRefPinsRetainLegacyActor(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)

	preRef, err := c.HeadCommit()
	if err != nil {
		t.Fatalf("pre-remint head ref: %v", err)
	}

	if _, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target}); err != nil {
		t.Fatalf("RemintActor: %v", err)
	}

	// Pinned to the pre-remint commit, the legacy actor is still there —
	// its pre-remint shape intact.
	pinned, found, err := c.GetOneAt(seed.Source, preRef)
	if err != nil || !found {
		t.Fatalf("pre-remint ref must still read the legacy actor: found=%v err=%v", found, err)
	}
	if pinned["name"] != "Hermes" || pinned["actor_type"] != "agent" {
		t.Fatalf("pinned legacy actor drifted: %v", pinned)
	}

	// At head the legacy id is gone; the target owns the role.
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("head read must no longer resolve the legacy actor")
	}
	if _, found, _ := c.GetOne(seed.Target); !found {
		t.Fatal("head read must resolve the re-minted actor")
	}
}
