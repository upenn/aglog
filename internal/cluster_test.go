package internal

// Tests for GET /api/v1/cluster (Desktop API semantic clustering, plan
// Task 21 M2.5b): the deterministic clustering core over the §3.3 fixture
// corpus with stubbed vector hits (fixtures are in-memory, no network), the
// k coercion contract, and the live endpoint on a throwaway database.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"testing"
	"time"
)

// TestClusterKBounds pins the ?k coercion (spec §3.2 parameter table):
// omitted → 5, valid values honored, >100 clamped to 100, and every bad
// value (non-integer, <1) falls back to the default — the API coerces
// numeric parameters, it never rejects them (the days precedent).
func TestClusterKBounds(t *testing.T) {
	cases := []struct{ raw, want string }{
		{"", "5"},       // omitted → default
		{"3", "3"},      // honored verbatim
		{"1", "1"},      // lower bound
		{"100", "100"},  // upper bound
		{"101", "100"},  // clamp
		{"1000", "100"}, // clamp
		{"abc", "5"},    // non-integer → default
		{"2.5", "5"},    // non-integer → default
		{"0", "5"},      // <1 → default
		{"-3", "5"},     // negative → default
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/api/v1/cluster?k="+tc.raw, nil)
		if got := fmt.Sprint(clusterK(r)); got != tc.want {
			t.Errorf("clusterK(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

// TestClusterFixtureCorpus pins the clustering core over the §3.3 fixture
// corpus with the stubbed vector hits cluster.json commits: k=2 splits the
// embedded set into its two subject groups ({a1,k1,k2,sacct} the
// sacct/parser-elapsed family — the Concept joins its subject — and
// {a2,a3,a4,xdmod} the csv-export workstream, joined by the usage-analytics
// Project) and leaves every non-embedded node a singleton, with clusters
// ordered by smallest member id. This is the migration-003 universe: the
// corpus's Concept + Project now cluster semantically (they carry vectors)
// while the four thin types stay singletons.
func TestClusterFixtureCorpus(t *testing.T) {
	g := fixtureCorpusGraph(t)
	nodeIDs := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}
	assignments, clusters := BuildClusterAssignments(nodeIDs, clusterFixtureVectorHits(), 2)
	// The two semantic groups are unchanged by migration 008: the
	// sacct/parser + elapsed-semantics family (joined by its Concept, 003)
	// and the csv-export workstream (joined by its Projects, 003 + 008's
	// second project).
	want := map[string][]string{
		"C1": {"Activity/a1", "Knowledge/k1", "Knowledge/k2", "Concept/sacct"},
		"C2": {"Activity/a2", "Activity/a3", "Activity/a4", "Project/xdmod", "Project/model-eval"},
	}
	members := map[string][]string{}
	for id, cid := range assignments {
		members[cid] = append(members[cid], id)
	}
	for cid := range members {
		sort.Strings(members[cid])
	}
	for cid, ids := range want {
		sorted := append([]string{}, ids...)
		sort.Strings(sorted)
		if fmt.Sprint(members[cid]) != fmt.Sprint(sorted) {
			t.Fatalf("cluster %s = %v, want %v", cid, members[cid], sorted)
		}
	}
	// Every other node — including migration 008's Provider/Model/
	// ModelUsage/AgentHarness thin types (§3.3: singleton assignments) —
	// clusters alone: a cluster id with exactly one member.
	if len(assignments) != len(g.Nodes) {
		t.Fatalf("assignments must cover every node: %d vs %d", len(assignments), len(g.Nodes))
	}
	for cid, ids := range members {
		if _, known := want[cid]; known {
			continue
		}
		if len(ids) != 1 {
			t.Fatalf("cluster %s must be a singleton, got %v", cid, ids)
		}
	}
	// Two semantic clusters + one singleton per remaining node.
	wantClusters := len(g.Nodes) - (len(want["C1"]) - 1) - (len(want["C2"]) - 1)
	if clusters != wantClusters {
		t.Fatalf("clusters = %d, want %d (assignments %v)", clusters, wantClusters, assignments)
	}
	// The four new thin types are explicitly part of the universe.
	for _, prefix := range []string{"Provider/", "Model/", "ModelUsage/", "AgentHarness/"} {
		found := false
		for _, id := range nodeIDs {
			if strings.HasPrefix(id, prefix) {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("fixture corpus graph missing thin type %s: %v", prefix, nodeIDs)
		}
	}
}

// TestClusterDeterminism pins the M2.5b determinism contract: identical
// inputs serialize byte-identically, and neither hit-list order nor node
// order may leak into the output — only the (distance, id) ranking, the
// smallest-member cluster ordering, and Go's sorted-key map serialization
// may decide the bytes.
func TestClusterDeterminism(t *testing.T) {
	g := fixtureCorpusGraph(t)
	nodeIDs := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		nodeIDs = append(nodeIDs, n.ID)
	}

	a1, c1 := BuildClusterAssignments(nodeIDs, clusterFixtureVectorHits(), 2)
	a2, c2 := BuildClusterAssignments(nodeIDs, clusterFixtureVectorHits(), 2)
	j1, err := json.Marshal(a1)
	if err != nil {
		t.Fatal(err)
	}
	j2, err := json.Marshal(a2)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(j1, j2) || c1 != c2 {
		t.Fatalf("two identical calls differ:\n%s\n%s (%d vs %d clusters)", j1, j2, c1, c2)
	}

	// Reversed input orders (hits and nodes) must produce identical bytes.
	shuffled := map[string][]clusterNeighbor{}
	for id, hs := range clusterFixtureVectorHits() {
		rev := make([]clusterNeighbor, len(hs))
		for i, h := range hs {
			rev[len(hs)-1-i] = h
		}
		shuffled[id] = rev
	}
	revNodes := make([]string, len(nodeIDs))
	for i, n := range nodeIDs {
		revNodes[len(nodeIDs)-1-i] = n
	}
	a3, c3 := BuildClusterAssignments(revNodes, shuffled, 2)
	j3, err := json.Marshal(a3)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(j1, j3) || c3 != c1 {
		t.Fatalf("input order leaked into the output:\n%s\n%s (%d vs %d clusters)", j1, j3, c1, c3)
	}
}

// TestClusterTieBreak pins the stable tie-break on the selection boundary:
// with k=1 and two equally-distant candidates, the lexically smaller node
// id wins — regardless of the order the hits arrived in. This is the rule
// that makes fixture regeneration byte-stable when the vectorizer reports
// equal distances.
func TestClusterTieBreak(t *testing.T) {
	nodes := []string{"Activity/x-b", "Activity/x-c", "Activity/x-a", "Concept/zz"}
	hits := map[string][]clusterNeighbor{
		"Activity/x-a": {
			{"Activity/x-c", 0.5}, {"Activity/x-b", 0.5}, {"Activity/x-a", 0.0},
		},
	}
	assignments, clusters := BuildClusterAssignments(nodes, hits, 1)
	want := map[string]string{
		"Activity/x-a": "C1", "Activity/x-b": "C1", // tied at 0.5 → id order picks x-b
		"Activity/x-c": "C2", // the tied loser stays outside the component
		"Concept/zz":   "C3",
	}
	if clusters != 3 || len(assignments) != 4 {
		t.Fatalf("clusters=%d assignments=%v", clusters, assignments)
	}
	for id, cid := range want {
		if assignments[id] != cid {
			t.Errorf("assignments[%s] = %q, want %q", id, assignments[id], cid)
		}
	}
	// The same input with the tied hits swapped must not change anything.
	hits["Activity/x-a"] = []clusterNeighbor{
		{"Activity/x-b", 0.5}, {"Activity/x-c", 0.5}, {"Activity/x-a", 0.0},
	}
	assignments2, _ := BuildClusterAssignments(nodes, hits, 1)
	if fmt.Sprint(assignments2) != fmt.Sprint(assignments) {
		t.Fatalf("tie-break is input-order sensitive:\n%v\n%v", assignments, assignments2)
	}
}

// TestClusterSingletonsAndEmpty pins the universe rules: nodes without
// embeddings (or without hits — index catch-up lag) cluster singly, and an
// empty universe returns a non-nil empty map ({} on the wire, never null).
func TestClusterSingletonsAndEmpty(t *testing.T) {
	nodes := []string{"Project/p", "Actor/a", "Session/s"}
	assignments, clusters := BuildClusterAssignments(nodes, nil, 5)
	want := map[string]string{"Actor/a": "C1", "Project/p": "C2", "Session/s": "C3"}
	if clusters != 3 || fmt.Sprint(assignments) != fmt.Sprint(want) {
		t.Fatalf("non-embedded nodes must cluster singly in id order: %v (%d)", assignments, clusters)
	}

	// An embedded node whose search came back empty (index lag) is a
	// singleton like any other unembedded node.
	assignments, clusters = BuildClusterAssignments([]string{"Activity/a1", "Concept/c"},
		map[string][]clusterNeighbor{"Activity/a1": {}}, 5)
	want = map[string]string{"Activity/a1": "C1", "Concept/c": "C2"}
	if clusters != 2 || fmt.Sprint(assignments) != fmt.Sprint(want) {
		t.Fatalf("index-lagged node must be a singleton: %v (%d)", assignments, clusters)
	}

	// Empty database: {} with zero clusters, never nil (null on the wire).
	assignments, clusters = BuildClusterAssignments(nil, nil, 5)
	if assignments == nil || len(assignments) != 0 || clusters != 0 {
		t.Fatalf("empty universe must be {} with 0 clusters, got %v (%d)", assignments, clusters)
	}
}

// TestClusterEmbeddingText pins the schema-template mirrors the
// equivalence test reproduces the search path with: the query text for an
// embedded node is exactly the string the engine's Handlebars template
// renders ("{{summary}}. {{detail}}" / "{{statement}}. {{detail}}"),
// verified live against /api/document?format=embedding.
func TestClusterEmbeddingText(t *testing.T) {
	a := parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "fixed parser regex", "detail": "anchored the pattern", "at": "2026-11-29T10:00:00Z"})
	if got := activityEmbeddingText(a); got != "fixed parser regex. anchored the pattern" {
		t.Fatalf("activityEmbeddingText = %q", got)
	}
	a2 := parseActivity(map[string]any{"@id": "Activity/a2", "kind": "implement",
		"summary": "built csv export", "at": "2026-11-29T11:00:00Z"})
	if got := activityEmbeddingText(a2); got != "built csv export. " {
		t.Fatalf("activityEmbeddingText without detail = %q", got)
	}
	k := parseKnowledge(map[string]any{"@id": "Knowledge/k1",
		"statement": "ElapsedRaw is seconds", "detail": "wall-clock, not cpu", "at": "2026-11-29T10:05:00Z"})
	if got := knowledgeEmbeddingText(k); got != "ElapsedRaw is seconds. wall-clock, not cpu" {
		t.Fatalf("knowledgeEmbeddingText = %q", got)
	}
}

// activityEmbeddingText mirrors the Activity @metadata.embedding template
// (internal/schema.go: "{{summary}}. {{detail}}") — the exact string the
// engine renders and embeds (verified against /api/document?format=
// embedding). Test-only: it reconstructs the per-node search queries the
// bulk-vector equivalence test compares against.
func activityEmbeddingText(a Activity) string { return a.Summary() + ". " + a.Detail() }

// knowledgeEmbeddingText mirrors the Knowledge template
// ("{{statement}}. {{detail}}"). Test-only (see activityEmbeddingText).
func knowledgeEmbeddingText(k Knowledge) string { return k.Statement() + ". " + k.Detail() }

// waitForVectors polls the stored-vector view (the one /cluster reads) until
// want documents of typ carry vectors, tolerating the transient
// indexing-in-progress answer (ErrNotIndexed). Skips on any other plugin
// error (no vector stack on this machine); fatals on deadline.
func waitForVectors(t *testing.T, c *Client, typ string, want, timeoutSecs int) {
	t.Helper()
	deadline := time.Now().Add(time.Duration(timeoutSecs) * time.Second)
	for {
		v, err := c.Embeddings(typ)
		if err != nil {
			if errors.Is(err, ErrNotIndexed) && time.Now().Before(deadline) {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			t.Skipf("embeddings plugin unavailable on this stack (%v) — vector stack required", err)
		}
		if len(v) >= want {
			return
		}
		if !time.Now().Before(deadline) {
			t.Fatalf("stored vectors did not consolidate %d %s docs after %ds (have %d)",
				want, typ, timeoutSecs, len(v))
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// TestClusterBulkVectorEquivalenceLive pins the equivalence contract that
// lets /cluster read the STORED vectors in bulk (Client.Embeddings, two
// calls) instead of running one embed-backed /api/search per node: the
// search path's reported distance is exactly HALF the cosine distance
// between the stored vectors — search_distance = (1-cos)/2, measured exact
// to 6 decimals on 12.1.0-rc3 — a strictly monotone transform, so neighbor
// rankings, id tie-breaks and assignments are identical on ANY corpus.
// Skips when the vector stack is unavailable (the live-test pattern).
func TestClusterBulkVectorEquivalenceLive(t *testing.T) {
	setupCmdDB(t)
	// Migration 003 widened the embedded set: the corpus project now carries a
	// vector too, so its prose must be group-aligned (a bare test-label name
	// embeds to a near-arbitrary vector whose top-k neighbors can bridge
	// the two subject groups — the exact failure mode the coverage analysis
	// warns about for identifier-shaped text).
	if err := CmdSession([]string{"start", "--actor", "hermes",
		"--project", "Vacuum Bench",
		"--project-desc", "postgresql vacuum tuning benchmark suite"}); err != nil {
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
	all := append(append([]string{}, pg...), tsx...)
	for _, s := range all {
		if err := CmdLog([]string{"--kind", "implement", "--summary", s}); err != nil {
			t.Fatal(err)
		}
	}
	c := NewClient(LoadConfig())

	// Both views must be consolidated: the search index (full hit lists)
	// AND the stored-vector set the bulk path reads.
	waitForVectors(t, c, "Activity", len(all), 60)
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		hits, err := c.Search(all[0], SearchVector, []string{"Activity", "Knowledge"}, len(all)+1)
		if err != nil {
			t.Skipf("vector search unavailable on this stack (%v) — vector stack required", err)
		}
		if len(hits) >= len(all) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Search path: per-node hit distances, each node's own rendered text
	// as the query (the construction /cluster originally used).
	acts, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	searchDist := map[string]map[string]float64{}
	for _, a := range acts {
		hits, err := c.Search(activityEmbeddingText(a), SearchVector, []string{"Activity", "Knowledge"}, len(all)+1)
		if err != nil {
			t.Fatal(err)
		}
		searchDist[a.ID()] = map[string]float64{}
		for _, h := range hits {
			searchDist[a.ID()][h.ID] = h.Distance
		}
	}

	// Bulk path: stored vectors, local cosine distance.
	vecs := map[string][]float64{}
	for _, typ := range []string{"Activity", "Knowledge"} {
		v, err := c.Embeddings(typ)
		if err != nil {
			t.Fatal(err)
		}
		for id, e := range v {
			vecs[id] = e
		}
	}
	unit := map[string][]float64{}
	for id, v := range vecs {
		s := 0.0
		for _, x := range v {
			s += x * x
		}
		s = math.Sqrt(s)
		if s == 0 {
			continue
		}
		u := make([]float64, len(v))
		for i, x := range v {
			u[i] = x / s
		}
		unit[id] = u
	}

	// (1) The metric relation: |2*search − cosine| ≈ 0 for every pair the
	// search path reported. A strict factor-2 means rank-identical.
	const eps = 1e-4
	pairs := 0
	for id, dists := range searchDist {
		for oid, sd := range dists {
			if oid == id || unit[id] == nil || unit[oid] == nil {
				continue
			}
			dot := 0.0
			for i := range unit[id] {
				dot += unit[id][i] * unit[oid][i]
			}
			if d := math.Abs(2*sd - (1 - dot)); d > eps {
				t.Errorf("metric relation broken for %s→%s: 2*search=%.6f, cosine=%.6f (Δ%.2e)",
					id, oid, 2*sd, 1-dot, d)
			}
			pairs++
		}
	}
	if pairs < len(all)*(len(all)-1) {
		t.Fatalf("compared only %d pairs — an index view is incomplete (search hits or stored vectors missing)", pairs)
	}

	// (2) Identical assignments through the same clustering core.
	g, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	nodes := make([]string, 0, len(g.Nodes))
	for _, n := range g.Nodes {
		nodes = append(nodes, n.ID)
	}
	searchHits := map[string][]clusterNeighbor{}
	for id, dists := range searchDist {
		for oid, d := range dists {
			searchHits[id] = append(searchHits[id], clusterNeighbor{ID: oid, Distance: d})
		}
	}
	bulkHits := map[string][]clusterNeighbor{}
	for id := range unit {
		for oid := range unit {
			if oid == id {
				continue
			}
			dot := 0.0
			for i := range unit[id] {
				dot += unit[id][i] * unit[oid][i]
			}
			bulkHits[id] = append(bulkHits[id], clusterNeighbor{ID: oid, Distance: 1 - dot})
		}
	}
	assignSearch, _ := BuildClusterAssignments(nodes, searchHits, 2)
	assignBulk, _ := BuildClusterAssignments(nodes, bulkHits, 2)
	if fmt.Sprint(assignSearch) != fmt.Sprint(assignBulk) {
		t.Fatalf("assignments differ between the search and bulk paths:\nsearch: %v\nbulk:   %v",
			assignSearch, assignBulk)
	}
	// The equivalence must be over a real split, not a trivial one-cluster
	// corpus: the two subject groups must occupy two different clusters.
	clusterOf := func(summary string) string {
		for _, a := range acts {
			if a.Summary() == summary {
				return assignBulk[a.ID()]
			}
		}
		t.Fatalf("seeded activity %q not found", summary)
		return ""
	}
	if clusterOf(pg[0]) == clusterOf(tsx[0]) {
		t.Fatalf("corpus collapsed into one cluster — equivalence check is vacuous (%v)", assignBulk)
	}
}

// TestClusterServeLive exercises the endpoint end to end on a throwaway
// database: two clearly-distinct subject groups must form two semantic
// clusters at k=2, the assignment universe must equal the /graph node set,
// a second call must return identical assignments, and the k coercions
// must be echoed. Skips when the vector stack is unavailable (the
// TestContextSearchPathLive pattern).
func TestClusterServeLive(t *testing.T) {
	setupCmdDB(t)
	// The corpus project must carry group-aligned prose (see the
	// TestClusterBulkVectorEquivalenceLive note): migration 003 embeds
	// projects, and a bare label would bridge the subject groups at k=2.
	if err := CmdSession([]string{"start", "--actor", "hermes",
		"--project", "Vacuum Ops",
		"--project-desc", "postgresql vacuum tuning operations"}); err != nil {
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
	for _, s := range append(append([]string{}, pg...), tsx...) {
		if err := CmdLog([]string{"--kind", "implement", "--summary", s}); err != nil {
			t.Fatal(err)
		}
	}
	c := NewClient(LoadConfig())

	// Vector indexing is asynchronous (the context tests' index catch-up
	// window), and a doc becomes searchable BEFORE the full corpus is
	// consolidated: clustering over a partially indexed set fabricates
	// cross-group edges. /cluster reads the STORED-vector view, so the gate
	// is that view: every seeded activity must have its vector before the
	// assertions run.
	all := append(append([]string{}, pg...), tsx...)
	waitForVectors(t, c, "Activity", len(all), 60)

	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)

	start := time.Now()
	code, body := httpBody(t, ts.URL+"/api/v1/cluster?k=2")
	elapsed := time.Since(start)
	if code != 200 {
		t.Fatalf("cluster: %d %s", code, body)
	}
	var resp ClusterJSON
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode cluster response: %v", err)
	}
	if resp.K != 2 {
		t.Fatalf("k echo: %d", resp.K)
	}

	// The assignment universe is exactly the /graph node set.
	code, gbody := httpBody(t, ts.URL+"/api/v1/graph")
	if code != 200 {
		t.Fatalf("graph: %d %s", code, gbody)
	}
	var g GraphJSON
	if err := json.Unmarshal([]byte(gbody), &g); err != nil {
		t.Fatalf("decode graph response: %v", err)
	}
	if len(g.Nodes) != len(resp.Assignments) {
		t.Fatalf("assignments cover %d nodes, /graph has %d", len(resp.Assignments), len(g.Nodes))
	}
	for _, n := range g.Nodes {
		if _, ok := resp.Assignments[n.ID]; !ok {
			t.Errorf("graph node %s has no cluster assignment", n.ID)
		}
	}
	distinct := map[string]bool{}
	for _, cid := range resp.Assignments {
		distinct[cid] = true
	}
	if resp.Counts.Nodes != len(resp.Assignments) || resp.Counts.Clusters != len(distinct) {
		t.Fatalf("counts inconsistent: %+v (%d assignments, %d distinct clusters)",
			resp.Counts, len(resp.Assignments), len(distinct))
	}

	// The two subject groups: each group shares one cluster id, and the
	// groups must not share it with each other.
	acts, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	clusterOf := func(summary string) string {
		for _, a := range acts {
			if a.Summary() == summary {
				return resp.Assignments[a.ID()]
			}
		}
		t.Fatalf("seeded activity %q not found in the activity list", summary)
		return ""
	}
	for _, group := range [][]string{pg, tsx} {
		for i := 1; i < len(group); i++ {
			if clusterOf(group[i]) != clusterOf(group[0]) {
				t.Errorf("subject group split: %q → %s, %q → %s",
					group[i], clusterOf(group[i]), group[0], clusterOf(group[0]))
			}
		}
	}
	if clusterOf(pg[0]) == clusterOf(tsx[0]) {
		t.Errorf("the two subject groups share cluster %s — they must not merge", clusterOf(pg[0]))
	}

	// Determinism (M2.5b first-class requirement): a second call returns
	// identical assignments.
	_, body2 := httpBody(t, ts.URL+"/api/v1/cluster?k=2")
	var resp2 ClusterJSON
	if err := json.Unmarshal([]byte(body2), &resp2); err != nil {
		t.Fatalf("decode second cluster response: %v", err)
	}
	if fmt.Sprint(resp.Assignments) != fmt.Sprint(resp2.Assignments) {
		t.Fatalf("assignments not stable across calls:\n%v\n%v", resp.Assignments, resp2.Assignments)
	}

	// k coercions echo the effective value (spec §3.2).
	for _, tc := range []struct{ q, wantK string }{
		{"", `"k": 5`},          // omitted → default
		{"?k=abc", `"k": 5`},    // non-integer → default
		{"?k=0", `"k": 5`},      // <1 → default
		{"?k=1000", `"k": 100`}, // clamp
		{"?k=7", `"k": 7`},      // honored verbatim
	} {
		code, body := httpBody(t, ts.URL+"/api/v1/cluster"+tc.q)
		if code != 200 || !strings.Contains(body, tc.wantK) {
			t.Errorf("k coercion %q: %d %s", tc.q, code, body)
		}
	}

	// Bearer gate: the route is auth-wrapped like every other endpoint.
	tsAuth := httptest.NewServer(BuildMux(NewClient(LoadConfig()), "sekrit"))
	defer tsAuth.Close()
	if code, _ := httpBody(t, tsAuth.URL+"/api/v1/cluster"); code != 401 {
		t.Fatalf("cluster bearer gate: %d", code)
	}
	t.Logf("cluster over %d embedded docs: %s (first call, cold index)", len(all), elapsed)
}

// TestClusterEmptyDBLive pins the empty-database response: no graph nodes →
// assignments {} (never null), k default 5, counts all zero.
func TestClusterEmptyDBLive(t *testing.T) {
	setupCmdDB(t) // fresh init — zero graph nodes
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)
	code, body := httpBody(t, ts.URL+"/api/v1/cluster")
	if code != 200 {
		t.Fatalf("cluster on empty DB: %d %s", code, body)
	}
	var resp ClusterJSON
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Assignments == nil || len(resp.Assignments) != 0 {
		t.Fatalf("empty DB must return {} assignments, got %v (nil would serialize as null)", resp.Assignments)
	}
	if resp.K != 5 || resp.Counts.Nodes != 0 || resp.Counts.Clusters != 0 {
		t.Fatalf("empty DB defaults/counts: %+v", resp)
	}
}

// TestClusterServerErrorPath pins the 500 server_error envelope when the
// database is unreachable (the TestServeServerErrorPath pattern).
func TestClusterServerErrorPath(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadURL := "http://" + l.Addr().String()
	l.Close()
	t.Setenv("AGLOG_URL", deadURL)
	ts := httptest.NewServer(BuildMux(NewClient(LoadConfig()), ""))
	t.Cleanup(ts.Close)
	code, body := httpBody(t, ts.URL+"/api/v1/cluster")
	if code != 500 || !strings.Contains(body, `"code": "server_error"`) {
		t.Fatalf("cluster server_error envelope: %d %s", code, body)
	}
}

// TestClusterPerfLive is the /cluster performance acceptance probe on a
// modest corpus (report + gate): ~100 embedded docs (70 activities + 30
// knowledge, a third with long details) in a throwaway DB, one full
// clustering pass must finish well inside a user-acceptable grouping
// action — the gate is 10s. Context: the per-node-search implementation
// this replaces cost a measured ~0.55s per /api/search against the live
// database (~54s for its ~99 embedded docs — and the response then died on
// the serve write timeout); the bulk-vector path is two plugin fetches plus
// a local O(n²) pass. Run:
//
//	AGLOG_CLUSTER_PERF=1 go test ./internal/ -run TestClusterPerfLive -count=1 -v
func TestClusterPerfLive(t *testing.T) {
	if os.Getenv("AGLOG_CLUSTER_PERF") == "" {
		t.Skip("set AGLOG_CLUSTER_PERF=1 to run the cluster perf probe (report + 10s gate)")
	}
	c := testClient(t)
	if err := c.CreateDB("cluster perf", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	base := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	subjects := []string{
		"postgresql vacuum tuning", "react typescript refactor", "terminusdb woql indexing",
		"go concurrency profiling", "sacct slurm accounting", "kubernetes ingress certificates",
	}
	long := strings.Repeat("The investigation also covered secondary effects on surrounding subsystems, ", 12)
	batch := []map[string]any{
		{"@type": "Actor", "@id": "Actor/perf", "name": "perf", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/cluster-perf", "name": "cluster-perf"},
		{"@type": "Session", "@id": "Session/perf", "actor": "Actor/perf",
			"project": "Project/cluster-perf", "started_at": base, "summary": "perf"},
	}
	const nAct, nKnow = 70, 30
	for i := 0; i < nAct; i++ {
		act := map[string]any{"@type": "Activity",
			"@id": fmt.Sprintf("Activity/g%03d", i), "kind": "implement",
			"summary": fmt.Sprintf("%s step %d in the ongoing workstream %d", subjects[i%len(subjects)], i, i),
			"at":      base, "session": "Session/perf",
			"mentions": []any{}, "produced": []any{}, "related_to": []any{},
			"actors": []any{"Actor/perf"}}
		if i%3 == 0 {
			act["detail"] = long
		}
		batch = append(batch, act)
	}
	for i := 0; i < nKnow; i++ {
		kn := map[string]any{"@type": "Knowledge",
			"@id":       fmt.Sprintf("Knowledge/g%03d", i),
			"statement": fmt.Sprintf("%s lesson %d: observed behavior in production %d", subjects[i%len(subjects)], i, i),
			"at":        base, "about": []any{}}
		if i%3 == 0 {
			kn["detail"] = long
		}
		batch = append(batch, kn)
	}
	if _, err := c.Post(batch, "cluster perf", "seed", false); err != nil {
		t.Fatal(err)
	}
	// Index catch-up (async embedding at commit): gate on the STORED-vector
	// view — every seeded doc must have its vector before timing.
	waitForVectors(t, c, "Activity", nAct, 120)
	waitForVectors(t, c, "Knowledge", nKnow, 120)

	start := time.Now()
	resp, err := FetchClusters(c, 5, time.Now().UTC())
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("cluster over %d embedded docs: %d nodes → %d clusters in %s",
		nAct+nKnow, resp.Counts.Nodes, resp.Counts.Clusters, elapsed)
	if elapsed > 10*time.Second {
		t.Fatalf("clustering %d embedded docs took %s — over the 10s grouping-action budget", nAct+nKnow, elapsed)
	}
}
