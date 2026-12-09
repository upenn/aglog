package internal

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// seedKnowledgeCorpus builds the /knowledge test corpus: two projects with
// private + shared concepts, activities attributed to different actors, old
// and recent knowledge, a supersedes chain, one knowledge with no
// discovered_in, and one whose session has no project (the derived-context
// edge cases). All dates are relative to now so the days filter is stable.
func seedKnowledgeCorpus(t *testing.T) (*Client, *httptest.Server) {
	t.Helper()
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	now := time.Now().UTC()
	at := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	recent := at(-time.Hour)
	older := at(-10 * 24 * time.Hour)
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "alice", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/bob", "name": "bob", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/alpha", "name": "Alpha"},
		{"@type": "Project", "@id": "Project/beta", "name": "Beta"},
		{"@type": "Concept", "@id": "Concept/shared", "label": "shared"},
		{"@type": "Concept", "@id": "Concept/alpha-only", "label": "alpha-only"},
		{"@type": "Concept", "@id": "Concept/beta-only", "label": "beta-only"},
		{"@type": "Session", "@id": "Session/alpha-1", "actor": "Actor/alice",
			"project": "Project/alpha", "started_at": recent},
		{"@type": "Session", "@id": "Session/beta-1", "actor": "Actor/bob",
			"project": "Project/beta", "started_at": recent},
		// A session with no project: knowledge reached through it has an
		// empty derived project but still resolves its activity actors.
		{"@type": "Session", "@id": "Session/noproject", "actor": "Actor/bob", "started_at": recent},
		{"@type": "Activity", "@id": "Activity/alpha-1", "kind": "fix", "summary": "alpha one",
			"at": recent, "session": "Session/alpha-1", "mentions": []any{}, "produced": []any{},
			"actors": []any{"Actor/alice"}},
		{"@type": "Activity", "@id": "Activity/alpha-2", "kind": "fix", "summary": "alpha two",
			"at": recent, "session": "Session/alpha-1", "mentions": []any{}, "produced": []any{},
			"actors": []any{"Actor/bob"}},
		{"@type": "Activity", "@id": "Activity/beta-1", "kind": "investigate", "summary": "beta one",
			"at": older, "session": "Session/beta-1", "mentions": []any{}, "produced": []any{},
			"actors": []any{"Actor/alice", "Actor/bob"}},
		{"@type": "Activity", "@id": "Activity/noproject-1", "kind": "fix", "summary": "no project",
			"at": recent, "session": "Session/noproject", "mentions": []any{}, "produced": []any{},
			"actors": []any{"Actor/bob"}},
		{"@type": "Knowledge", "@id": "Knowledge/k1", "statement": "Alpha baseline",
			"detail": "first detail", "at": at(-time.Hour), "discovered_in": "Activity/alpha-1",
			"about": []any{"Concept/shared"}},
		{"@type": "Knowledge", "@id": "Knowledge/k2", "statement": "Alpha replacement",
			"detail": "Contains Needle in detail", "at": at(-2 * time.Hour),
			"discovered_in": "Activity/alpha-2",
			"about":         []any{"Concept/shared", "Concept/alpha-only"}, "supersedes": "Knowledge/k1"},
		{"@type": "Knowledge", "@id": "Knowledge/k3", "statement": "Beta needle statement",
			"detail": "beta detail", "at": older, "discovered_in": "Activity/beta-1",
			"about": []any{"Concept/shared", "Concept/beta-only"}},
		{"@type": "Knowledge", "@id": "Knowledge/k4", "statement": "Beta private",
			"detail": "Nothing to see", "at": "2020-01-01T00:00:00Z", "discovered_in": "Activity/beta-1",
			"about": []any{"Concept/beta-only"}},
		// No discovered_in: the all-knowledge read must still return it,
		// with an empty derived project and an empty actors array.
		{"@type": "Knowledge", "@id": "Knowledge/k5", "statement": "Orphan note (draft) [v2]",
			"at": at(-3 * time.Hour), "about": []any{}},
		// Same at as k5: the id tiebreak must order k5 before k6.
		{"@type": "Knowledge", "@id": "Knowledge/k6", "statement": "No project context",
			"at": at(-3 * time.Hour), "discovered_in": "Activity/noproject-1",
			"about": []any{"Concept/shared"}},
	}
	if _, err := c.Post(docs, "tester", "seed knowledge corpus", false); err != nil {
		t.Fatalf("seed knowledge corpus: %v", err)
	}
	ts := httptest.NewServer(BuildMux(c, ""))
	t.Cleanup(ts.Close)
	return c, ts
}

// getKnowledge calls the endpoint and decodes the array. A nil slice means
// the server answered null, which the contract forbids (empty must be []).
func getKnowledge(t *testing.T, ts *httptest.Server, query string) []map[string]any {
	t.Helper()
	code, body := httpBody(t, ts.URL+"/api/v1/knowledge"+query)
	if code != http.StatusOK {
		t.Fatalf("GET /knowledge%s: %d %s", query, code, body)
	}
	var items []map[string]any
	if err := json.Unmarshal([]byte(body), &items); err != nil {
		t.Fatalf("decode /knowledge%s: %v\n%s", query, err, body)
	}
	if items == nil {
		t.Fatalf("GET /knowledge%s must be [] — never null: %s", query, body)
	}
	return items
}

func knowledgeIDs(items []map[string]any) []string {
	ids := make([]string, len(items))
	for i, item := range items {
		ids[i], _ = item["@id"].(string)
	}
	return ids
}

func knowledgeByID(items []map[string]any, id string) map[string]any {
	for _, item := range items {
		if item["@id"] == id {
			return item
		}
	}
	return nil
}

func stringSlice(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, e := range arr {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func assertIDs(t *testing.T, got []map[string]any, want ...string) {
	t.Helper()
	ids := knowledgeIDs(got)
	if len(ids) != len(want) {
		t.Fatalf("ids = %v, want %v", ids, want)
	}
	for i := range want {
		if ids[i] != want[i] {
			t.Fatalf("ids = %v, want %v", ids, want)
		}
	}
}

// TestKnowledgeEndpointAllAndDerivedContext pins the no-parameter
// all-knowledge read: every document (including one without discovered_in),
// full raw fields, derived project/actors, and the deterministic
// newest-first order with the id tiebreak.
func TestKnowledgeEndpointAllAndDerivedContext(t *testing.T) {
	_, ts := seedKnowledgeCorpus(t)
	items := getKnowledge(t, ts, "")
	assertIDs(t, items,
		"Knowledge/k1", // -1h
		"Knowledge/k2", // -2h
		"Knowledge/k5", // -3h, id tiebreak before k6
		"Knowledge/k6", // -3h
		"Knowledge/k3", // -10d
		"Knowledge/k4", // 2020
	)

	k1 := knowledgeByID(items, "Knowledge/k1")
	if k1 == nil || k1["statement"] != "Alpha baseline" || k1["detail"] != "first detail" ||
		k1["discovered_in"] != "Activity/alpha-1" {
		t.Fatalf("k1 must carry the full raw document: %v", k1)
	}
	if k1["project"] != "Project/alpha" {
		t.Fatalf("k1 derived project = %v, want Project/alpha", k1["project"])
	}
	if got := stringSlice(k1["actors"]); len(got) != 1 || got[0] != "Actor/alice" {
		t.Fatalf("k1 derived actors = %v, want [Actor/alice]", got)
	}

	k3 := knowledgeByID(items, "Knowledge/k3")
	if got := stringSlice(k3["actors"]); len(got) != 2 || got[0] != "Actor/alice" || got[1] != "Actor/bob" {
		t.Fatalf("k3 derived actors = %v, want sorted [Actor/alice Actor/bob]", got)
	}
	if k3["project"] != "Project/beta" {
		t.Fatalf("k3 derived project = %v, want Project/beta", k3["project"])
	}

	// The supersedes chain is visible in the raw document.
	k2 := knowledgeByID(items, "Knowledge/k2")
	if k2 == nil || k2["supersedes"] != "Knowledge/k1" {
		t.Fatalf("k2 must carry supersedes: %v", k2)
	}
	if about := stringSlice(k2["about"]); len(about) != 2 {
		t.Fatalf("k2 about = %v, want both concepts", about)
	}

	// No discovered_in -> empty derived context, but still a full document.
	k5 := knowledgeByID(items, "Knowledge/k5")
	if k5 == nil || k5["project"] != "" {
		t.Fatalf("k5 derived project must be empty: %v", k5)
	}
	if actors, ok := k5["actors"].([]any); !ok || len(actors) != 0 {
		t.Fatalf("k5 actors must be [] (never null): %v", k5["actors"])
	}

	// Session without project -> empty project, activity actors still derived.
	k6 := knowledgeByID(items, "Knowledge/k6")
	if k6 == nil || k6["project"] != "" {
		t.Fatalf("k6 derived project must be empty: %v", k6)
	}
	if got := stringSlice(k6["actors"]); len(got) != 1 || got[0] != "Actor/bob" {
		t.Fatalf("k6 derived actors = %v, want [Actor/bob]", got)
	}
}

// TestKnowledgeEndpointFilters pins each filter independently. The filter
// executes in WOQL; the assertions only observe the resulting id set.
func TestKnowledgeEndpointFilters(t *testing.T) {
	_, ts := seedKnowledgeCorpus(t)
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"project", "?project=Project/alpha", []string{"Knowledge/k1", "Knowledge/k2"}},
		{"concept", "?concept=Concept/shared",
			[]string{"Knowledge/k1", "Knowledge/k2", "Knowledge/k6", "Knowledge/k3"}},
		{"actor", "?actor=Actor/bob",
			[]string{"Knowledge/k2", "Knowledge/k6", "Knowledge/k3", "Knowledge/k4"}},
		{"days", "?days=7", []string{"Knowledge/k1", "Knowledge/k2", "Knowledge/k5", "Knowledge/k6"}},
		{"q matches statement", "?q=" + url.QueryEscape("beta NEEDLE"),
			[]string{"Knowledge/k3"}},
		{"q matches detail", "?q=" + url.QueryEscape("contains needle"),
			[]string{"Knowledge/k2"}},
		{"q is case-insensitive", "?q=" + url.QueryEscape("ALPHA BASE"),
			[]string{"Knowledge/k1"}},
		{"q treats regex metacharacters literally", "?q=" + url.QueryEscape("(draft) [v2]"),
			[]string{"Knowledge/k5"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertIDs(t, getKnowledge(t, ts, tc.query), tc.want...)
		})
	}
}

// TestKnowledgeConceptFilterWithoutDiscoveredInChain pins the corrected
// concept-only semantics (spec §3.2): `concept` tests the Knowledge.about set
// alone, while `project` and `actor` require the discovered_in chain. A
// chainless Knowledge with an about concept therefore matches ?concept= but
// is excluded by every project/actor filter.
func TestKnowledgeConceptFilterWithoutDiscoveredInChain(t *testing.T) {
	c, ts := seedKnowledgeCorpus(t)
	if _, err := c.Post([]map[string]any{{
		"@type": "Knowledge", "@id": "Knowledge/chainless",
		"statement": "chainless concept note", "at": time.Now().UTC().Format(time.RFC3339),
		"about": []any{"Concept/shared"},
	}}, "tester", "seed chainless concept-only knowledge", false); err != nil {
		t.Fatalf("seed chainless knowledge: %v", err)
	}

	item := knowledgeByID(getKnowledge(t, ts, "?concept=Concept/shared"), "Knowledge/chainless")
	if item == nil {
		t.Fatal("concept filter must match a chainless Knowledge via about alone")
	}
	// No discovered_in -> no derived context, but the concept match stands.
	if item["project"] != "" {
		t.Fatalf("chainless derived project = %v, want empty", item["project"])
	}
	if actors, ok := item["actors"].([]any); !ok || len(actors) != 0 {
		t.Fatalf("chainless derived actors = %v, want []", item["actors"])
	}

	for _, query := range []string{
		"?project=Project/alpha", "?project=Project/beta",
		"?actor=Actor/alice", "?actor=Actor/bob",
	} {
		if knowledgeByID(getKnowledge(t, ts, query), "Knowledge/chainless") != nil {
			t.Fatalf("chainless Knowledge must not match %s (requires discovered_in chain)", query)
		}
	}
}

// TestKnowledgeEndpointCombinedFiltersAndEmpty pins filter composition and
// the empty-array contract (an empty result is a normal 200 []).
func TestKnowledgeEndpointCombinedFiltersAndEmpty(t *testing.T) {
	_, ts := seedKnowledgeCorpus(t)

	// All five filters at once: project + concept + actor + days + q.
	q := "?project=Project/alpha&concept=Concept/shared&actor=Actor/alice&days=7&q=" + url.QueryEscape("baseline")
	assertIDs(t, getKnowledge(t, ts, q), "Knowledge/k1")

	// A second combination across the beta project and two actors.
	q = "?project=Project/beta&actor=Actor/bob&q=" + url.QueryEscape("needle")
	assertIDs(t, getKnowledge(t, ts, q), "Knowledge/k3")

	// No matches: HTTP 200 with an empty JSON array, never null/error.
	code, body := httpBody(t, ts.URL+"/api/v1/knowledge?q=no-such-text-xyz")
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("empty result must be 200 []: %d %s", code, body)
	}
	code, body = httpBody(t, ts.URL+"/api/v1/knowledge?project=Project/missing")
	if code != http.StatusOK || strings.TrimSpace(body) != "[]" {
		t.Fatalf("unknown project must be 200 []: %d %s", code, body)
	}
}

// TestKnowledgeEndpointRefPinning pins revision reads: a ref captured before
// a later commit returns the earlier knowledge set, head includes it, and an
// unknown ref is 404 not_found (the shared resolveRef behavior).
func TestKnowledgeEndpointRefPinning(t *testing.T) {
	c, ts := seedKnowledgeCorpus(t)
	rev1, err := c.HeadCommit()
	if err != nil || rev1 == "" {
		t.Fatalf("HeadCommit: %q %v", rev1, err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := c.Post([]map[string]any{{
		"@type": "Knowledge", "@id": "Knowledge/k7", "statement": "After the pin",
		"at": now, "discovered_in": "Activity/alpha-1", "about": []any{"Concept/shared"},
	}}, "tester", "post-pin knowledge", false); err != nil {
		t.Fatalf("post k7: %v", err)
	}

	head := getKnowledge(t, ts, "")
	if knowledgeByID(head, "Knowledge/k7") == nil {
		t.Fatal("head must include the post-pin knowledge")
	}
	pinned := getKnowledge(t, ts, "?ref="+url.QueryEscape(rev1))
	if knowledgeByID(pinned, "Knowledge/k7") != nil {
		t.Fatal("ref-pinned read must not include post-pin knowledge")
	}
	assertIDs(t, pinned,
		"Knowledge/k1", "Knowledge/k2", "Knowledge/k5", "Knowledge/k6", "Knowledge/k3", "Knowledge/k4")

	code, body := httpBody(t, ts.URL+"/api/v1/knowledge?ref=deadbeefdeadbeefdeadbeefdeadbeef")
	if code != http.StatusNotFound || !strings.Contains(body, `"code": "not_found"`) {
		t.Fatalf("unknown ref must be 404 not_found: %d %s", code, body)
	}
}

// TestKnowledgeEndpointAuth pins the route behind the same bearer wrapper as
// every other GET endpoint.
func TestKnowledgeEndpointAuth(t *testing.T) {
	c, _ := seedKnowledgeCorpus(t)
	ts := httptest.NewServer(BuildMux(c, "sekrit"))
	defer ts.Close()

	code, _ := httpBody(t, ts.URL+"/api/v1/knowledge")
	if code != http.StatusUnauthorized {
		t.Fatalf("missing token must be 401: %d", code)
	}
	req, err := http.NewRequest("GET", ts.URL+"/api/v1/knowledge", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer sekrit")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"Knowledge/k1"`) {
		t.Fatalf("authorized request: %d %s", resp.StatusCode, b)
	}
}

// TestKnowledgeOrderingFractionalSecondChronology pins the chronological
// ordering rule for RFC3339 timestamps with fractional seconds. Lexical
// string order puts "12:00:00Z" after "12:00:00.500Z" ('Z' > '.'), which
// would report the earlier instant first; the builder must compare parsed
// instants instead.
func TestKnowledgeOrderingFractionalSecondChronology(t *testing.T) {
	rows := []knowledgeRow{
		{doc: map[string]any{"@id": "Knowledge/whole", "@type": "Knowledge",
			"statement": "whole second", "at": "2026-11-30T12:00:00Z", "about": []any{}}},
		{doc: map[string]any{"@id": "Knowledge/fractional", "@type": "Knowledge",
			"statement": "fractional second", "at": "2026-11-30T12:00:00.500Z", "about": []any{}}},
	}
	items := buildKnowledgeItems(rows)
	if len(items) != 2 {
		t.Fatalf("expected 2 items, got %d", len(items))
	}
	if idOf(items[0]) != "Knowledge/fractional" || idOf(items[1]) != "Knowledge/whole" {
		t.Fatalf("fractional-second order wrong: %s then %s (want fractional then whole)",
			idOf(items[0]), idOf(items[1]))
	}
}

// TestKnowledgeOrderingMalformedAndMissingAt pins newestFirst's total order
// beyond valid timestamps: valid instants sort ahead of malformed ones,
// malformed values sort lexically (descending), and missing/equal `at`
// values fall back to the ascending @id tiebreak. Every case is checked
// with the input reversed to prove the order is deterministic, not stable
// input order.
func TestKnowledgeOrderingMalformedAndMissingAt(t *testing.T) {
	assertOrder := func(t *testing.T, rows []knowledgeRow, want ...string) {
		t.Helper()
		check := func(rows []knowledgeRow) {
			t.Helper()
			items := buildKnowledgeItems(rows)
			got := make([]string, len(items))
			for i, item := range items {
				got[i] = idOf(item)
			}
			if strings.Join(got, "\x00") != strings.Join(want, "\x00") {
				t.Fatalf("order = %v, want %v", got, want)
			}
		}
		check(rows)
		reversed := make([]knowledgeRow, len(rows))
		for i := range rows {
			reversed[len(rows)-1-i] = rows[i]
		}
		check(reversed)
	}
	row := func(id, at string) knowledgeRow {
		doc := map[string]any{"@id": id, "@type": "Knowledge", "statement": id}
		if at != "" {
			doc["at"] = at
		}
		return knowledgeRow{doc: doc}
	}

	t.Run("valid before malformed", func(t *testing.T) {
		assertOrder(t, []knowledgeRow{
			row("Knowledge/valid", "2026-11-30T12:00:00Z"),
			row("Knowledge/malformed", "not-a-time"),
		}, "Knowledge/valid", "Knowledge/malformed")
	})
	t.Run("malformed lexical descending", func(t *testing.T) {
		assertOrder(t, []knowledgeRow{
			row("Knowledge/mal-a", "aaa"),
			row("Knowledge/mal-z", "zzz"),
		}, "Knowledge/mal-z", "Knowledge/mal-a")
	})
	t.Run("missing at id ascending", func(t *testing.T) {
		assertOrder(t, []knowledgeRow{
			row("Knowledge/b", ""),
			row("Knowledge/a", ""),
		}, "Knowledge/a", "Knowledge/b")
	})
	t.Run("equal malformed at id ascending", func(t *testing.T) {
		assertOrder(t, []knowledgeRow{
			row("Knowledge/b", "bad"),
			row("Knowledge/a", "bad"),
		}, "Knowledge/a", "Knowledge/b")
	})
	t.Run("total order across valid malformed missing", func(t *testing.T) {
		assertOrder(t, []knowledgeRow{
			row("Knowledge/missing-b", ""),
			row("Knowledge/mal-a", "aaa"),
			row("Knowledge/valid", "2026-11-30T12:00:00Z"),
			row("Knowledge/missing-a", ""),
			row("Knowledge/mal-z", "zzz"),
		}, "Knowledge/valid", "Knowledge/mal-z", "Knowledge/mal-a", "Knowledge/missing-a", "Knowledge/missing-b")
	})
}

// TestKnowledgeQRejectsNULAndControlChars pins the q input guard: an
// embedded NUL (and other control characters) must be rejected with 400
// bad_request before WOQL/PCRE, while regex metacharacters stay literal.
func TestKnowledgeQRejectsNULAndControlChars(t *testing.T) {
	_, ts := seedKnowledgeCorpus(t)
	for _, q := range []string{"%00", "a%00b", "%01"} {
		code, body := httpBody(t, ts.URL+"/api/v1/knowledge?q="+q)
		if code != http.StatusBadRequest || !strings.Contains(body, `"code": "bad_request"`) {
			t.Fatalf("q=%s must be 400 bad_request: %d %s", q, code, body)
		}
	}
	// Escaping is unchanged: regexp metacharacters are literal text.
	assertIDs(t, getKnowledge(t, ts, "?q="+url.QueryEscape("(draft) [v2]")), "Knowledge/k5")
}

// TestKnowledgeFixtureLiveReadBackConformance is the live-vs-fixture conformance
// gate: seed the fixture corpus into a real database, read /knowledge, and
// compare it to the committed golden. It catches read-back drift the
// in-memory renderer cannot see — notably that TerminusDB does not persist
// an empty Set, so Knowledge/k1's `about: []` is absent from the live
// response (and therefore absent from the fixture).
func TestKnowledgeFixtureLiveReadBackConformance(t *testing.T) {
	// Read the golden before setupCmdDB: that helper chdirs to a temp
	// directory, so the repo-relative fixture path must be resolved first.
	fixturePath := filepath.Join("..", "spec", "fixtures", "v1", "knowledge.json")
	b, err := os.ReadFile(fixturePath)
	if err != nil {
		t.Fatalf("read committed fixture: %v", err)
	}
	var want []map[string]any
	if err := json.Unmarshal(b, &want); err != nil {
		t.Fatalf("decode committed fixture: %v", err)
	}

	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedFixtureCorpus(t, c)

	ts := httptest.NewServer(BuildMux(c, ""))
	t.Cleanup(ts.Close)
	got := getKnowledge(t, ts, "")

	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.MarshalIndent(got, "", "  ")
		wantJSON, _ := json.MarshalIndent(want, "", "  ")
		t.Fatalf("live /knowledge does not match %s:\nlive:\n%s\nfixture:\n%s",
			fixturePath, gotJSON, wantJSON)
	}
}
