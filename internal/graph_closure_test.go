package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestArtifactClosureBFS pins the pure reachability core: seeds are included,
// cycles terminate, duplicates collapse, disconnected edges are not reached,
// and the result is sorted/deterministic.
func TestArtifactClosureBFS(t *testing.T) {
	adj := map[string][]string{
		"Artifact/a":     {"Artifact/b"},
		"Artifact/b":     {"Artifact/c"},
		"Artifact/c":     {"Artifact/a", "Artifact/d"}, // cycle + exit
		"Artifact/d":     {"Artifact/d"},               // self-loop
		"Artifact/other": {"Artifact/unreachable"},
	}
	got := artifactClosureBFS(
		[]string{"Artifact/a", "Artifact/b", "Artifact/a"}, // duplicate seed
		adj)
	want := []string{"Artifact/a", "Artifact/b", "Artifact/c", "Artifact/d"}
	if len(got) != len(want) {
		t.Fatalf("closure = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("closure = %v, want %v", got, want)
		}
	}
	if got := artifactClosureBFS(nil, adj); len(got) != 0 {
		t.Fatalf("empty seeds: got %v, want empty", got)
	}
}

// TestFetchGraphSnapshotAndQueryCount pins the two structural properties the
// review required: with Ref=="" every read uses the one resolved head
// commit, and a project-scoped graph costs exactly seed + edges + main (3
// WOQL queries) no matter how long the closure chain is.
func TestFetchGraphSnapshotAndQueryCount(t *testing.T) {
	type fakeRun struct {
		refs    []string
		queries []map[string]any
	}
	run := func(opts GraphOptions, head func() (string, error)) (fakeRun, error) {
		var f fakeRun
		query := func(q map[string]any, ref string) ([]map[string]any, error) {
			f.refs = append(f.refs, ref)
			f.queries = append(f.queries, q)
			switch len(f.queries) {
			case 1: // artifact seed
				return []map[string]any{{"Seed": "Artifact/a"}}, nil
			case 2: // all-artifact edges
				return []map[string]any{{"From": "Artifact/a", "To": "Artifact/b"}}, nil
			case 3: // concept seed (migration 009)
				return []map[string]any{{"Seed": "Concept/c"}}, nil
			case 4: // all Concept→Concept parent edges
				return []map[string]any{{"Child": "Concept/c", "Parent": "Concept/p"}}, nil
			default: // main graph
				return nil, nil
			}
		}
		_, err := fetchGraph(opts, head, query)
		return f, err
	}

	headCalls := 0
	f, err := run(GraphOptions{ProjectID: "Project/p1"}, func() (string, error) {
		headCalls++
		return "head-commit", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if headCalls != 1 {
		t.Fatalf("head resolutions = %d, want 1", headCalls)
	}
	if len(f.queries) != 5 {
		t.Fatalf("WOQL queries = %d, want 5 (artifact seed + edges + concept seed + edges + main)", len(f.queries))
	}
	for i, ref := range f.refs {
		if ref != "head-commit" {
			t.Fatalf("query %d used ref %q, want resolved head commit", i, ref)
		}
	}
	// The main query's artifact branch must carry the BFS closure, sorted.
	ors := f.queries[4]["or"].([]map[string]any)
	artifactConds := ors[6]["and"].([]map[string]any)
	member := artifactConds[1]
	if member["@type"] != "Member" {
		t.Fatalf("main artifact scope must be Member: %v", member)
	}
	list := member["list"].(map[string]any)["list"].([]map[string]any)
	if len(list) != 2 || list[0]["node"] != "Artifact/a" || list[1]["node"] != "Artifact/b" {
		t.Fatalf("main Member list = %v, want [Artifact/a Artifact/b]", list)
	}

	// An explicit ref is used as-is; the head resolver is not consulted.
	headCalls = 0
	f, err = run(GraphOptions{ProjectID: "Project/p1", Ref: "explicit-ref"}, func() (string, error) {
		headCalls++
		return "unused", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if headCalls != 0 {
		t.Fatalf("explicit ref must not resolve head, calls = %d", headCalls)
	}
	if len(f.queries) != 5 {
		t.Fatalf("WOQL queries = %d, want 5", len(f.queries))
	}
	for i, ref := range f.refs {
		if ref != "explicit-ref" {
			t.Fatalf("query %d used ref %q, want explicit ref", i, ref)
		}
	}

	// All-Projects has only the main query, but it is still pinned to the
	// one resolved head commit.
	headCalls = 0
	var allRefs []string
	allQueries := 0
	_, err = fetchGraph(GraphOptions{}, func() (string, error) {
		headCalls++
		return "head-commit", nil
	}, func(q map[string]any, ref string) ([]map[string]any, error) {
		allQueries++
		allRefs = append(allRefs, ref)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if headCalls != 1 || allQueries != 1 || len(allRefs) != 1 || allRefs[0] != "head-commit" {
		t.Fatalf("All-Projects: head=%d queries=%d refs=%v, want 1/1/[head-commit]", headCalls, allQueries, allRefs)
	}

	// Query failures propagate unchanged.
	sentinel := errors.New("boom")
	_, err = fetchGraph(GraphOptions{ProjectID: "Project/p1"}, func() (string, error) {
		return "head-commit", nil
	}, func(q map[string]any, ref string) ([]map[string]any, error) {
		return nil, sentinel
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("query error must propagate, got %v", err)
	}
}

// graphClosureRoundTripFunc adapts a function to http.RoundTripper for request counting.
type graphClosureRoundTripFunc func(*http.Request) (*http.Response, error)

func (f graphClosureRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// countGraphWOQLRequests runs fn with c's HTTP transport wrapped, returning the
// number of /api/woql requests. It is the live N+1 regression assertion.
func countGraphWOQLRequests(t *testing.T, c *Client, fn func() error) int {
	t.Helper()
	orig := c.hc.Transport
	base := orig
	if base == nil {
		base = http.DefaultTransport
	}
	count := 0
	c.hc.Transport = graphClosureRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Path, "/api/woql/") {
			count++
		}
		return base.RoundTrip(r)
	})
	defer func() { c.hc.Transport = orig }()
	if err := fn(); err != nil {
		t.Fatal(err)
	}
	return count
}

// TestGraphClosureQueryAST pins the WOQL shapes that replaced PathPlus: an
// Artifact-typed direct-seed query, a one-query all-artifact edge snapshot,
// and a Member filter over the resolved ids.
func TestGraphClosureQueryAST(t *testing.T) {
	// Direct seeds: produced/mentions/about + Activity/Knowledge references,
	// constrained to Artifact-typed objects.
	seed := graphArtifactSeed("Seed", "Project/p1")
	seedAnd := seed["and"].([]map[string]any)
	if len(seedAnd) != 2 {
		t.Fatalf("seed query must be And(direct, isa): %v", seed)
	}
	directOrs := seedAnd[0]["or"].([]map[string]any)
	wantPred := []string{"produced", "mentions", "about", "references", "references"}
	if len(directOrs) != len(wantPred) {
		t.Fatalf("direct scope must have %d disjuncts: %v", len(wantPred), directOrs)
	}
	for i, want := range wantPred {
		and := directOrs[i]["and"].([]map[string]any)
		triple := and[0]
		if triple["predicate"].(map[string]any)["node"] != want ||
			triple["object"].(map[string]any)["variable"] != "Seed" {
			t.Fatalf("direct disjunct %d must be (? %s Seed): %v", i, want, directOrs[i])
		}
	}
	isa := seedAnd[1]
	if isa["subject"].(map[string]any)["variable"] != "Seed" ||
		isa["predicate"].(map[string]any)["node"] != "rdf:type" ||
		isa["object"].(map[string]any)["node"] != "@schema:Artifact" {
		t.Fatalf("seed must be Artifact-typed: %v", isa)
	}

	// Resolved-closure scope: one Member over the ids (empty list is legal).
	for _, ids := range [][]string{{"Artifact/a1", "Artifact/a2"}, nil} {
		scope := graphArtifactScope("D", ids)
		if scope["@type"] != "Member" {
			t.Fatalf("artifact scope must be Member: %v", scope)
		}
		if scope["member"].(map[string]any)["variable"] != "D" {
			t.Fatalf("Member must test D: %v", scope)
		}
		list := scope["list"].(map[string]any)["list"].([]map[string]any)
		if len(list) != len(ids) {
			t.Fatalf("Member list = %v, want %d ids", list, len(ids))
		}
		for i, id := range ids {
			if list[i]["node"] != id {
				t.Fatalf("Member list[%d] = %v, want %s", i, list[i], id)
			}
		}
	}
	// A nil closure must serialize as an empty JSON array, never null.
	emptyJSON, err := json.Marshal(graphArtifactScope("D", nil))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(emptyJSON), `"list":[]`) || strings.Contains(string(emptyJSON), "null") {
		t.Fatalf("empty Member list must serialize as []: %s", emptyJSON)
	}

	// Edge snapshot: two Artifact isa constraints + Or(references, part_of)
	// in one query. Both endpoints are typed, so Activity/Knowledge
	// references and Concept objects cannot enter the adjacency map.
	q := graphArtifactEdges()
	and := q["and"].([]map[string]any)
	if len(and) != 3 || and[0]["@type"] != "Triple" || and[1]["@type"] != "Triple" || and[2]["@type"] != "Or" {
		t.Fatalf("edge query must be And(isa From, isa To, Or): %v", q)
	}
	for i, v := range []string{"From", "To"} {
		tr := and[i]
		if tr["subject"].(map[string]any)["variable"] != v ||
			tr["predicate"].(map[string]any)["node"] != "rdf:type" ||
			tr["object"].(map[string]any)["node"] != "@schema:Artifact" {
			t.Fatalf("edge endpoint %d must be Artifact-typed: %v", i, tr)
		}
	}
	edges := and[2]["or"].([]map[string]any)
	if len(edges) != 2 {
		t.Fatalf("edge snapshot must walk two predicates: %v", edges)
	}
	for i, pred := range []string{"references", "part_of"} {
		tr := edges[i]
		if tr["subject"].(map[string]any)["variable"] != "From" ||
			tr["predicate"].(map[string]any)["node"] != pred ||
			tr["object"].(map[string]any)["variable"] != "To" {
			t.Fatalf("edge %d must be From -%s-> To: %v", i, pred, tr)
		}
	}
}

// graphArtifactScopePathForTest is the legacy migration-007 scope: direct
// seeds plus PathPlus(PathOr(references, part_of)). It exists only so the
// equivalence test can run the old semantics against the same fixtures.
func graphArtifactScopePathForTest(v, projectID string) map[string]any {
	seed := v + "OS"
	return woqlOr(
		graphArtifactDirect(v, projectID),
		woqlAnd(
			graphArtifactDirect(seed, projectID),
			woqlPath(
				woqlValueVar(seed),
				woqlPathPlus(woqlPathOr(
					woqlPathPredicate("references"),
					woqlPathPredicate("part_of"),
				)),
				woqlValueVar(v),
			),
		),
	)
}

func graphNodeSet(g GraphJSON) map[string]bool {
	m := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		m[n.ID] = true
	}
	return m
}

func graphLinkSet(g GraphJSON) map[string]bool {
	m := make(map[string]bool, len(g.Links))
	for _, l := range g.Links {
		m[l.Source+"|"+l.Rel+"|"+l.Target] = true
	}
	return m
}

func assertSameGraph(t *testing.T, got, want GraphJSON) {
	t.Helper()
	gotNodes, wantNodes := graphNodeSet(got), graphNodeSet(want)
	if len(gotNodes) != len(wantNodes) {
		t.Fatalf("node sets differ: got %d %v, want %d %v", len(gotNodes), gotNodes, len(wantNodes), wantNodes)
	}
	for id := range wantNodes {
		if !gotNodes[id] {
			t.Fatalf("missing node %s: got %v, want %v", id, gotNodes, wantNodes)
		}
	}
	gotLinks, wantLinks := graphLinkSet(got), graphLinkSet(want)
	if len(gotLinks) != len(wantLinks) {
		t.Fatalf("link sets differ: got %d %v, want %d %v", len(gotLinks), gotLinks, len(wantLinks), wantLinks)
	}
	for l := range wantLinks {
		if !gotLinks[l] {
			t.Fatalf("missing link %s: got %v, want %v", l, gotLinks, wantLinks)
		}
	}
}

// fetchGraphLegacyPathForTest runs the pre-fix graph query with the legacy
// PathPlus artifact scope at the same cutoff/ref, for equivalence tests.
func fetchGraphLegacyPathForTest(c *Client, opts GraphOptions) (GraphJSON, error) {
	cutoff := ""
	if opts.Days > 0 {
		cutoff = timeNowUTCAddDays(-opts.Days)
	}
	docs, err := c.woqlDocsAt(
		graphWoqlQueryWithArtifactScope(opts, cutoff, graphArtifactScopePathForTest, nil), opts.Ref)
	if err != nil {
		return GraphJSON{}, err
	}
	return buildGraphFromDocs(docs), nil
}

// TestResolveArtifactClosureEquivalenceLive proves the constant-round-trip
// resolver is node-set equivalent to the legacy PathPlus semantics on cycles,
// shared objects across projects, repository scope, direct-only artifacts
// and no-leak cases. The old query runs on a small fixture, where path
// enumeration is cheap; the comparison is over full graph node/link sets.
func TestResolveArtifactClosureEquivalenceLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())

	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/p1", "name": "p1",
			"repositories": []any{"Repository/project-only"}},
		{"@type": "Project", "@id": "Project/p2", "name": "p2"},
		{"@type": "Session", "@id": "Session/p1-s", "actor": "Actor/hermes",
			"project": "Project/p1", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Session", "@id": "Session/p2-s", "actor": "Actor/hermes",
			"project": "Project/p2", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Repository", "@id": "Repository/project-only", "name": "project-only"},
		{"@type": "Repository", "@id": "Repository/direct-repo", "name": "direct-repo"},
		{"@type": "Repository", "@id": "Repository/cycle-repo", "name": "cycle-repo"},
		{"@type": "Repository", "@id": "Repository/shared-repo", "name": "shared-repo"},
		{"@type": "Repository", "@id": "Repository/p2-repo", "name": "p2-repo"},
		// direct-only: a produced artifact with no outgoing object edges.
		{"@type": "Artifact", "@id": "Artifact/direct-only", "locator": "direct://only",
			"at": "2026-12-01T09:00:00Z", "repository": "Repository/direct-repo"},
		// cycle-a -> cycle-b -> cycle-c -> cycle-a (references|part_of).
		{"@type": "Artifact", "@id": "Artifact/cycle-a", "locator": "cycle://a",
			"at": "2026-12-01T09:00:00Z", "references": []any{"Artifact/cycle-b"}},
		{"@type": "Artifact", "@id": "Artifact/cycle-b", "locator": "cycle://b",
			"at": "2026-12-01T09:00:00Z", "references": []any{"Artifact/cycle-c"}},
		{"@type": "Artifact", "@id": "Artifact/cycle-c", "locator": "cycle://c",
			"at": "2026-12-01T09:00:00Z", "part_of": "Artifact/cycle-a",
			"repository": "Repository/cycle-repo"},
		// shared: seeded by both projects; shared-child is reachable from it.
		{"@type": "Artifact", "@id": "Artifact/shared", "locator": "shared://root",
			"at": "2026-12-01T09:00:00Z", "references": []any{"Artifact/shared-child"}},
		{"@type": "Artifact", "@id": "Artifact/shared-child", "locator": "shared://child",
			"at": "2026-12-01T09:00:00Z", "repository": "Repository/shared-repo"},
		{"@type": "Artifact", "@id": "Artifact/knowledge-direct", "locator": "knowledge://direct",
			"at": "2026-12-01T09:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/p2-private", "locator": "p2://private",
			"at": "2026-12-01T09:00:00Z", "references": []any{"Artifact/p2-leaf"},
			"repository": "Repository/p2-repo"},
		{"@type": "Artifact", "@id": "Artifact/p2-leaf", "locator": "p2://leaf",
			"at": "2026-12-01T09:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/unreachable", "locator": "nowhere://object",
			"at": "2026-12-01T09:00:00Z"},
		{"@type": "Activity", "@id": "Activity/p1-a", "kind": "implement",
			"summary": "p1 work", "at": "2026-12-01T10:00:00Z", "session": "Session/p1-s",
			"produced":   []any{"Artifact/direct-only"},
			"references": []any{"Artifact/cycle-a", "Artifact/shared"}},
		{"@type": "Knowledge", "@id": "Knowledge/p1-k", "statement": "p1 lesson",
			"at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/p1-a",
			"references": []any{"Artifact/knowledge-direct"}},
		{"@type": "Activity", "@id": "Activity/p2-a", "kind": "fix",
			"summary": "p2 work", "at": "2026-12-01T10:00:00Z", "session": "Session/p2-s",
			"references": []any{"Artifact/shared", "Artifact/p2-private"}},
	}
	if _, err := c.Post(docs, "tester", "seed closure equivalence", false); err != nil {
		t.Fatal(err)
	}

	wantP1 := []string{
		"Artifact/cycle-a", "Artifact/cycle-b", "Artifact/cycle-c",
		"Artifact/direct-only", "Artifact/knowledge-direct",
		"Artifact/shared", "Artifact/shared-child",
	}
	wantP2 := []string{
		"Artifact/p2-leaf", "Artifact/p2-private",
		"Artifact/shared", "Artifact/shared-child",
	}
	head, err := c.HeadCommit()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		project string
		want    []string
	}{
		{"Project/p1", wantP1},
		{"Project/p2", wantP2},
	} {
		got, err := resolveArtifactClosure(c, tc.project, head)
		if err != nil {
			t.Fatalf("%s closure: %v", tc.project, err)
		}
		if len(got) != len(tc.want) {
			t.Fatalf("%s closure = %v, want %v", tc.project, got, tc.want)
		}
		for i := range tc.want {
			if got[i] != tc.want[i] {
				t.Fatalf("%s closure = %v, want %v", tc.project, got, tc.want)
			}
		}
	}

	// Explicit scope/no-leak/repository assertions on the new path.
	g1, err := FetchGraph(c, GraphOptions{ProjectID: "Project/p1"})
	if err != nil {
		t.Fatal(err)
	}
	p1 := graphNodeSet(g1)
	for _, id := range []string{
		"Project/p1", "Actor/hermes", "Session/p1-s", "Activity/p1-a", "Knowledge/p1-k",
		"Artifact/direct-only", "Artifact/cycle-a", "Artifact/cycle-b", "Artifact/cycle-c",
		"Artifact/shared", "Artifact/shared-child", "Artifact/knowledge-direct",
		"Repository/project-only", "Repository/direct-repo", "Repository/cycle-repo", "Repository/shared-repo",
	} {
		if !p1[id] {
			t.Fatalf("p1 missing %s: %v", id, p1)
		}
	}
	for _, id := range []string{
		"Project/p2", "Session/p2-s", "Activity/p2-a",
		"Artifact/p2-private", "Artifact/p2-leaf", "Artifact/unreachable",
		"Repository/p2-repo",
	} {
		if p1[id] {
			t.Fatalf("p1 leaked %s: %v", id, p1)
		}
	}

	g2, err := FetchGraph(c, GraphOptions{ProjectID: "Project/p2"})
	if err != nil {
		t.Fatal(err)
	}
	p2 := graphNodeSet(g2)
	for _, id := range []string{
		"Project/p2", "Artifact/shared", "Artifact/shared-child",
		"Artifact/p2-private", "Artifact/p2-leaf",
		"Repository/shared-repo", "Repository/p2-repo",
	} {
		if !p2[id] {
			t.Fatalf("p2 missing %s: %v", id, p2)
		}
	}
	for _, id := range []string{
		"Project/p1", "Artifact/direct-only", "Artifact/cycle-a", "Artifact/cycle-b",
		"Artifact/cycle-c", "Artifact/knowledge-direct", "Artifact/unreachable",
		"Repository/project-only", "Repository/direct-repo", "Repository/cycle-repo",
	} {
		if p2[id] {
			t.Fatalf("p2 leaked %s: %v", id, p2)
		}
	}

	// Full node-set/link-set equivalence with the legacy PathPlus query.
	for _, project := range []string{"Project/p1", "Project/p2"} {
		oldDocs, err := c.woqlDocsAt(
			graphWoqlQueryWithArtifactScope(GraphOptions{ProjectID: project}, "", graphArtifactScopePathForTest, nil), "")
		if err != nil {
			t.Fatalf("%s legacy query: %v", project, err)
		}
		oldGraph := buildGraphFromDocs(oldDocs)
		newGraph, err := FetchGraph(c, GraphOptions{ProjectID: project})
		if err != nil {
			t.Fatalf("%s new query: %v", project, err)
		}
		assertSameGraph(t, newGraph, oldGraph)
	}
}

// TestFetchGraphEmptyClosureLive pins the empty-closure path while another
// project has artifacts: no artifact ids leak into the scoped graph, and the
// Member list serializes as [] rather than null.
func TestFetchGraphEmptyClosureLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/empty", "name": "empty"},
		{"@type": "Session", "@id": "Session/empty-s", "actor": "Actor/hermes",
			"project": "Project/empty", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Project", "@id": "Project/busy", "name": "busy"},
		{"@type": "Session", "@id": "Session/busy-s", "actor": "Actor/hermes",
			"project": "Project/busy", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/busy-art", "locator": "busy://artifact",
			"kind": "probe", "at": "2026-12-01T09:00:00Z", "references": []string{}},
		{"@type": "Activity", "@id": "Activity/busy-a", "kind": "implement",
			"summary": "busy work", "at": "2026-12-01T10:00:00Z", "session": "Session/busy-s",
			"references": []string{"Artifact/busy-art"}},
	}
	if _, err := c.Post(docs, "tester", "seed empty closure", false); err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadCommit()
	if err != nil {
		t.Fatal(err)
	}
	closure, err := resolveArtifactClosure(c, "Project/empty", head)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != 0 {
		t.Fatalf("empty project closure = %v, want []", closure)
	}
	scopeJSON, err := json.Marshal(graphArtifactScope("D", closure))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(scopeJSON), `"list":[]`) || strings.Contains(string(scopeJSON), "null") {
		t.Fatalf("empty Member list must serialize as []: %s", scopeJSON)
	}

	var g GraphJSON
	queries := countGraphWOQLRequests(t, c, func() error {
		var err error
		g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/empty"})
		return err
	})
	if queries != 5 {
		t.Fatalf("empty-closure FetchGraph used %d WOQL queries, want 5 (artifact seed + edges + concept seed + edges + main)", queries)
	}
	nodes := graphNodeSet(g)
	if !nodes["Project/empty"] {
		t.Fatalf("empty project graph missing its project node: %v", nodes)
	}
	for _, n := range g.Nodes {
		if n.Type == "Artifact" {
			t.Fatalf("empty project leaked artifact %s: %v", n.ID, nodes)
		}
	}
	if nodes["Artifact/busy-art"] {
		t.Fatalf("empty project leaked another project's artifact: %v", nodes)
	}
}

// TestArtifactClosureSeedTypeLive pins the seed type constraint: mentions and
// about are Concept-valued, so a project with only concept links must produce
// an empty artifact closure (Concept nodes still render through the Concept
// branch). Another project's artifacts must not leak in.
func TestArtifactClosureSeedTypeLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/concept", "name": "concept"},
		{"@type": "Session", "@id": "Session/concept-s", "actor": "Actor/hermes",
			"project": "Project/concept", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Concept", "@id": "Concept/idea", "label": "idea"},
		{"@type": "Activity", "@id": "Activity/concept-a", "kind": "implement",
			"summary": "concept work", "at": "2026-12-01T10:00:00Z", "session": "Session/concept-s",
			"mentions": []string{"Concept/idea"}},
		{"@type": "Knowledge", "@id": "Knowledge/concept-k", "statement": "concept lesson",
			"at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/concept-a",
			"about": []string{"Concept/idea"}},
		{"@type": "Project", "@id": "Project/other", "name": "other"},
		{"@type": "Session", "@id": "Session/other-s", "actor": "Actor/hermes",
			"project": "Project/other", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/other-art", "locator": "other://artifact",
			"kind": "probe", "at": "2026-12-01T09:00:00Z", "references": []string{}},
		{"@type": "Activity", "@id": "Activity/other-a", "kind": "implement",
			"summary": "other work", "at": "2026-12-01T10:00:00Z", "session": "Session/other-s",
			"references": []string{"Artifact/other-art"}},
	}
	if _, err := c.Post(docs, "tester", "seed concept-only closure", false); err != nil {
		t.Fatal(err)
	}
	head, err := c.HeadCommit()
	if err != nil {
		t.Fatal(err)
	}
	closure, err := resolveArtifactClosure(c, "Project/concept", head)
	if err != nil {
		t.Fatal(err)
	}
	if len(closure) != 0 {
		t.Fatalf("concept-only closure = %v, want no artifact ids", closure)
	}
	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/concept"})
	if err != nil {
		t.Fatal(err)
	}
	nodes := graphNodeSet(g)
	if !nodes["Concept/idea"] {
		t.Fatalf("concept-only project must still render its Concept node: %v", nodes)
	}
	for _, n := range g.Nodes {
		if n.Type == "Artifact" {
			t.Fatalf("concept-only project leaked artifact %s: %v", n.ID, nodes)
		}
	}
	if nodes["Artifact/other-art"] {
		t.Fatalf("concept-only project leaked another project's artifact: %v", nodes)
	}
}

// TestFetchGraphClosureEquivalenceDaysRefLive extends the legacy-PathPlus
// equivalence gate to the days window and commit-pinned reads, including the
// combination. days stays on Activity/Knowledge only, and a ref excludes
// writes committed after it.
func TestFetchGraphClosureEquivalenceDaysRefLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	now := time.Now().UTC()
	recent := now.Add(-24 * time.Hour).Format(time.RFC3339)
	old := now.AddDate(0, 0, -30).Format(time.RFC3339)

	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/p1", "name": "p1"},
		{"@type": "Session", "@id": "Session/p1-s", "actor": "Actor/hermes",
			"project": "Project/p1", "started_at": recent},
		{"@type": "Artifact", "@id": "Artifact/recent-root", "locator": "recent://root",
			"kind": "probe", "at": recent, "references": []string{"Artifact/recent-leaf"}},
		{"@type": "Artifact", "@id": "Artifact/recent-leaf", "locator": "recent://leaf",
			"kind": "probe", "at": recent, "references": []string{}},
		{"@type": "Artifact", "@id": "Artifact/old-root", "locator": "old://root",
			"kind": "probe", "at": old, "references": []string{"Artifact/old-leaf"}},
		{"@type": "Artifact", "@id": "Artifact/old-leaf", "locator": "old://leaf",
			"kind": "probe", "at": old, "references": []string{}},
		{"@type": "Artifact", "@id": "Artifact/recent-k-art", "locator": "recent://knowledge",
			"kind": "probe", "at": recent, "references": []string{}},
		{"@type": "Artifact", "@id": "Artifact/old-k-art", "locator": "old://knowledge",
			"kind": "probe", "at": old, "references": []string{}},
		{"@type": "Activity", "@id": "Activity/recent-a", "kind": "implement",
			"summary": "recent work", "at": recent, "session": "Session/p1-s",
			"references": []string{"Artifact/recent-root"}},
		{"@type": "Activity", "@id": "Activity/old-a", "kind": "implement",
			"summary": "old work", "at": old, "session": "Session/p1-s",
			"references": []string{"Artifact/old-root"}},
		{"@type": "Knowledge", "@id": "Knowledge/recent-k", "statement": "recent lesson",
			"at": recent, "discovered_in": "Activity/recent-a",
			"references": []string{"Artifact/recent-k-art"}},
		{"@type": "Knowledge", "@id": "Knowledge/old-k", "statement": "old lesson",
			"at": old, "discovered_in": "Activity/old-a",
			"references": []string{"Artifact/old-k-art"}},
	}
	if _, err := c.Post(docs, "tester", "seed days/ref equivalence", false); err != nil {
		t.Fatal(err)
	}
	baseRef, err := c.HeadCommit()
	if err != nil {
		t.Fatal(err)
	}
	lateDocs := []map[string]any{
		{"@type": "Artifact", "@id": "Artifact/late-root", "locator": "late://root",
			"kind": "probe", "at": recent, "references": []string{"Artifact/late-leaf"}},
		{"@type": "Artifact", "@id": "Artifact/late-leaf", "locator": "late://leaf",
			"kind": "probe", "at": recent, "references": []string{}},
		{"@type": "Activity", "@id": "Activity/late-a", "kind": "implement",
			"summary": "late work", "at": recent, "session": "Session/p1-s",
			"references": []string{"Artifact/late-root"}},
	}
	if _, err := c.Post(lateDocs, "tester", "seed late write", false); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		opts    GraphOptions
		present []string
		absent  []string
	}{
		{
			name: "days",
			opts: GraphOptions{ProjectID: "Project/p1", Days: 7},
			present: []string{
				"Activity/recent-a", "Knowledge/recent-k",
				"Artifact/recent-root", "Artifact/recent-leaf",
				// Untyped nodes are not windowed: the old activity's
				// artifacts stay in the closure even though the activity
				// itself is outside the days window.
				"Artifact/old-root", "Artifact/old-leaf",
			},
			absent: []string{"Activity/old-a", "Knowledge/old-k"},
		},
		{
			name: "ref",
			opts: GraphOptions{ProjectID: "Project/p1", Ref: baseRef},
			present: []string{
				"Activity/recent-a", "Activity/old-a",
				"Artifact/recent-root", "Artifact/old-root",
			},
			absent: []string{
				"Activity/late-a", "Artifact/late-root", "Artifact/late-leaf",
			},
		},
		{
			name: "days+ref",
			opts: GraphOptions{ProjectID: "Project/p1", Days: 7, Ref: baseRef},
			present: []string{
				"Activity/recent-a", "Knowledge/recent-k",
				"Artifact/recent-root", "Artifact/old-root",
			},
			absent: []string{
				"Activity/old-a", "Knowledge/old-k",
				"Activity/late-a", "Artifact/late-root", "Artifact/late-leaf",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			oldGraph, err := fetchGraphLegacyPathForTest(c, tc.opts)
			if err != nil {
				t.Fatalf("legacy query: %v", err)
			}
			newGraph, err := FetchGraph(c, tc.opts)
			if err != nil {
				t.Fatalf("new query: %v", err)
			}
			assertSameGraph(t, newGraph, oldGraph)
			nodes := graphNodeSet(newGraph)
			for _, id := range tc.present {
				if !nodes[id] {
					t.Fatalf("missing %s: %v", id, nodes)
				}
			}
			for _, id := range tc.absent {
				if nodes[id] {
					t.Fatalf("unexpected %s: %v", id, nodes)
				}
			}
		})
	}
}

// seedDenseClosure writes n artifacts and edgeTarget references/part_of edges
// plus one in-scope activity referencing Artifact/<prefix>-000. The cyclic
// shape has a directed cycle through every node plus chords; the DAG shape is
// layered (20 layers of 5) so its path count is exponential while its
// diameter stays 20.
func seedDenseClosure(t *testing.T, prefix string, n, edgeTarget int, cyclic bool) {
	t.Helper()
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/" + prefix, "name": prefix},
		{"@type": "Session", "@id": "Session/" + prefix + "-s", "actor": "Actor/hermes",
			"project": "Project/" + prefix, "started_at": "2026-12-01T09:00:00Z"},
	}
	ids := make([]string, n)
	for i := 0; i < n; i++ {
		ids[i] = fmt.Sprintf("Artifact/%s-%03d", prefix, i)
	}
	type edge struct {
		from, to int
		pred     string
	}
	seen := map[[2]int]bool{}
	var edges []edge
	add := func(from, to int, pred string) {
		if from == to {
			return
		}
		k := [2]int{from, to}
		if seen[k] {
			return
		}
		seen[k] = true
		edges = append(edges, edge{from, to, pred})
	}
	if cyclic {
		for i := 0; i < n; i++ {
			add(i, (i+1)%n, "part_of")
		}
		for k := 0; len(edges) < edgeTarget; k++ {
			add((k*7+k/n)%n, (k*13+k/n*3+1)%n, "references")
			if k > edgeTarget*1000 {
				t.Fatalf("could not generate %d edges", edgeTarget)
			}
		}
	} else {
		layers, perLayer := 20, 5
		for j := 0; j < perLayer; j++ {
			add(0, 1+j, "references")
		}
		for l := 1; l < layers; l++ {
			src := 1 + (l-1)*perLayer
			dst := 1 + l*perLayer
			for s := 0; s < perLayer; s++ {
				for k := 1; k < perLayer; k++ {
					add(src+s, dst+(s+k)%perLayer, "references")
				}
			}
		}
		// 5 + 19*20 = 385; six more reaches exactly 391.
		for l := 1; l <= 6; l++ {
			add(1+(l-1)*perLayer, 1+l*perLayer, "references")
		}
	}
	if len(edges) != edgeTarget {
		t.Fatalf("generated %d edges, want %d", len(edges), edgeTarget)
	}
	refs := make([][]string, n)
	partOf := make([]string, n)
	for _, e := range edges {
		if e.pred == "references" {
			refs[e.from] = append(refs[e.from], ids[e.to])
		} else {
			partOf[e.from] = ids[e.to]
		}
	}
	for i := 0; i < n; i++ {
		d := map[string]any{
			"@type": "Artifact", "@id": ids[i],
			"locator": fmt.Sprintf("%s://%03d", prefix, i),
			"kind":    "probe", "at": "2026-12-01T09:00:00Z",
			"references": refs[i],
		}
		if len(refs[i]) == 0 {
			// A nil []string stored in an interface is not == nil, so the
			// old guard was dead and the last DAG layer serialized
			// references:null. len catches it; the empty literal keeps the
			// wire shape references: [].
			d["references"] = []string{}
		}
		raw, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(raw), `"references":null`) {
			t.Fatalf("artifact %s serialized references:null: %s", ids[i], raw)
		}
		if partOf[i] != "" {
			d["part_of"] = partOf[i]
		}
		docs = append(docs, d)
	}
	docs = append(docs, map[string]any{
		"@type": "Activity", "@id": "Activity/" + prefix + "-a",
		"kind": "implement", "summary": "dense probe", "at": "2026-12-01T10:00:00Z",
		"session": "Session/" + prefix + "-s", "references": []string{ids[0]},
	})
	if _, err := c.Post(docs, "tester", "seed dense closure", false); err != nil {
		t.Fatal(err)
	}
}

// TestFetchGraphDenseClosureLive is the performance regression gate. The old
// PathPlus scope exceeded the 30s client timeout on both shapes; the
// constant-round-trip closure must answer in a small fraction of that. The
// latency threshold is deliberately generous (15s) so a slow CI still
// passes, while the old implementation fails it (either by timeout or by
// exceeding the threshold). The query-count assertion (3: seed + edges +
// main) fails any N+1/frontier-per-round regression even if it is fast.
func TestFetchGraphDenseClosureLive(t *testing.T) {
	for _, tc := range []struct {
		name   string
		n      int
		edges  int
		cyclic bool
	}{
		{"cyclic-51-201", 51, 201, true},
		{"dag-101-391", 101, 391, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setupCmdDB(t)
			seedDenseClosure(t, "dense", tc.n, tc.edges, tc.cyclic)
			c := NewClient(LoadConfig())
			var g GraphJSON
			start := time.Now()
			queries := countGraphWOQLRequests(t, c, func() error {
				var err error
				g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/dense"})
				return err
			})
			elapsed := time.Since(start)
			if queries != 5 {
				t.Fatalf("FetchGraph used %d WOQL queries, want 5 (artifact seed + edges + concept seed + edges + main)", queries)
			}
			artifacts := 0
			for _, n := range g.Nodes {
				if n.Type == "Artifact" {
					artifacts++
				}
			}
			if artifacts != tc.n {
				t.Fatalf("artifact nodes = %d, want %d", artifacts, tc.n)
			}
			if elapsed > 15*time.Second {
				t.Fatalf("FetchGraph took %v, want < 15s", elapsed)
			}
			t.Logf("%s: %v, %d WOQL queries, %d artifact nodes, %d total nodes", tc.name, elapsed, queries, artifacts, len(g.Nodes))
		})
	}
}

// TestFetchGraphLongChainClosureLive benchmarks a 100-artifact linear
// references chain — the shape that made the old frontier fixpoint cost N+2
// round trips. The constant-round-trip resolver must reach the last artifact
// in exactly 3 WOQL queries.
func TestFetchGraphLongChainClosureLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	const n = 100
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/chain", "name": "chain"},
		{"@type": "Session", "@id": "Session/chain-s", "actor": "Actor/hermes",
			"project": "Project/chain", "started_at": "2026-12-01T09:00:00Z"},
	}
	for i := 0; i < n; i++ {
		d := map[string]any{
			"@type": "Artifact", "@id": fmt.Sprintf("Artifact/chain-%03d", i),
			"locator": fmt.Sprintf("chain://%03d", i),
			"kind":    "probe", "at": "2026-12-01T09:00:00Z",
			"references": []string{},
		}
		if i+1 < n {
			d["references"] = []string{fmt.Sprintf("Artifact/chain-%03d", i+1)}
		}
		docs = append(docs, d)
	}
	docs = append(docs, map[string]any{
		"@type": "Activity", "@id": "Activity/chain-a", "kind": "implement",
		"summary": "chain probe", "at": "2026-12-01T10:00:00Z",
		"session": "Session/chain-s", "references": []string{"Artifact/chain-000"},
	})
	if _, err := c.Post(docs, "tester", "seed long chain", false); err != nil {
		t.Fatal(err)
	}

	var g GraphJSON
	start := time.Now()
	queries := countGraphWOQLRequests(t, c, func() error {
		var err error
		g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/chain"})
		return err
	})
	elapsed := time.Since(start)
	if queries != 5 {
		t.Fatalf("chain FetchGraph used %d WOQL queries, want 5 (artifact seed + edges + concept seed + edges + main)", queries)
	}
	artifacts := 0
	last := false
	for _, node := range g.Nodes {
		if node.Type == "Artifact" {
			artifacts++
		}
		if node.ID == "Artifact/chain-099" {
			last = true
		}
	}
	if artifacts != n || !last {
		t.Fatalf("chain closure: %d artifacts, last present=%v, want %d and true", artifacts, last, n)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("FetchGraph took %v, want < 15s", elapsed)
	}
	t.Logf("chain-%d: %v, %d WOQL queries, %d artifact nodes, %d total nodes", n, elapsed, queries, artifacts, len(g.Nodes))
}
