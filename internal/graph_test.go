package internal

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestBuildGraph(t *testing.T) {
	actors := []Actor{parseActor(map[string]any{"@id": "Actor/hermes", "name": "hermes"})}
	projects := []Project{parseProject(map[string]any{"@id": "Project/p1", "name": "p1"})}
	sessions := []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
		"project": "Project/p1", "started_at": "2026-11-29T09:00:00Z"})}
	activities := []Activity{parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "s", "at": "2026-11-29T10:00:00Z", "session": "Session/s1",
		"mentions": []any{"Concept/c1"}})}
	concepts := []Concept{parseConcept(map[string]any{"@id": "Concept/c1", "label": "c1"})}
	g := BuildGraph(actors, projects, sessions, activities, nil, concepts, nil, nil, nil)
	if len(g.Nodes) != 5 {
		t.Fatalf("expected 5 nodes, got %d: %+v", len(g.Nodes), g.Nodes)
	}
	wantLinks := map[string]bool{
		"Session/s1|actor|Actor/hermes":   false,
		"Session/s1|project|Project/p1":   false,
		"Activity/a1|session|Session/s1":  false,
		"Activity/a1|mentions|Concept/c1": false,
	}
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if _, ok := wantLinks[k]; ok {
			wantLinks[k] = true
		}
	}
	for k, seen := range wantLinks {
		if !seen {
			t.Fatalf("missing link %s in %+v", k, g.Links)
		}
	}
	// empty graph must serialize as [] — never null (API contract, spec §3.1)
	b, err := json.Marshal(BuildGraph(nil, nil, nil, nil, nil, nil, nil, nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"nodes":[]`) || !strings.Contains(string(b), `"links":[]`) {
		t.Fatalf("empty graph JSON must be arrays, got: %s", b)
	}
}

// TestBuildGraphDiscoveredInDirection pins the discovered_in edge direction
// (spec §3.2: edge direction = triple direction — source is the subject,
// target the object; Knowledge is the subject of discovered_in).
func TestBuildGraphDiscoveredInDirection(t *testing.T) {
	activities := []Activity{parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "s", "at": "2026-11-29T10:00:00Z", "session": "Session/s1"})}
	knowledge := []Knowledge{parseKnowledge(map[string]any{"@id": "Knowledge/k1",
		"statement": "ElapsedRaw is seconds", "at": "2026-11-29T10:05:00Z",
		"discovered_in": "Activity/a1", "about": []any{}})}
	g := BuildGraph(nil, nil, nil, activities, knowledge, nil, nil, nil, nil)
	want := "Knowledge/k1|discovered_in|Activity/a1"
	for _, l := range g.Links {
		if l.Rel != "discovered_in" {
			continue
		}
		if got := l.Source + "|" + l.Rel + "|" + l.Target; got != want {
			t.Fatalf("discovered_in direction: got %s, want %s (source must be the subject)", got, want)
		}
		return
	}
	t.Fatalf("no discovered_in link emitted in %+v", g.Links)
}

// TestFetchGraphFiltersLive pins FetchGraph's project/days filter semantics
// against the live server — the migration police for the WOQL pushdown:
// project scope follows the session→activity→discovered_in chain, days cuts
// activities+knowledge only, and the node/link sets are exactly these.
func TestFetchGraphFiltersLive(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Graph One"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "fix", "--summary", "in graph one"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"graph one lesson", "--about", "graphone"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Graph Two"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "fix", "--summary", "in graph two"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"graph two lesson", "--about", "graphtwo"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	// backdated docs (five years old) to make the days window discriminate
	old := "2020-01-01T00:00:00Z"
	if _, err := c.Post([]map[string]any{
		{"@type": "Concept", "@id": "Concept/old-concept", "label": "old concept"},
		{"@type": "Activity", "@id": "Activity/old", "kind": "fix", "summary": "ancient act",
			"at": old, "session": st.SessionID, "mentions": []any{"Concept/old-concept"}, "produced": []any{}, "related_to": []any{}},
		{"@type": "Knowledge", "@id": "Knowledge/oldk", "statement": "ancient lesson",
			"at": old, "discovered_in": "Activity/old", "about": []any{}},
	}, "tester", "backdate", false); err != nil {
		t.Fatal(err)
	}

	ids := func(g GraphJSON) map[string]bool {
		m := map[string]bool{}
		for _, n := range g.Nodes {
			m[n.ID] = true
		}
		return m
	}

	// unfiltered: everything, both projects
	g, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	all := ids(g)
	for _, id := range []string{"Project/graph-one", "Project/graph-two", "Activity/old", "Knowledge/oldk"} {
		if !all[id] {
			t.Fatalf("unfiltered graph missing %s: %v", id, all)
		}
	}

	// project filter: project-one's chain only. The scoped project is the
	// only Project node; other projects' untyped nodes are out of scope
	// (the leak this test now pins shut); the in-scope session actor stays.
	g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/graph-one"})
	if err != nil {
		t.Fatal(err)
	}
	p1 := ids(g)
	if p1["Project/graph-two"] {
		t.Fatalf("project filter must exclude other projects: %v", p1)
	}
	if !p1["Actor/hermes"] {
		t.Fatalf("project filter must keep the in-scope session actor: %v", p1)
	}
	// graph-one's knowledge is about Concept/graphone; graph-two's is about
	// Concept/graphtwo. Only the linked concept is in scope.
	if !p1["Concept/graphone"] || p1["Concept/graphtwo"] {
		t.Fatalf("project filter must scope concepts to in-scope links: %v", p1)
	}
	// the backdated activity's concept is project-linked, so it stays in
	// scope even though the activity itself is outside any days window
	if !p1["Concept/old-concept"] {
		t.Fatalf("project filter must keep concepts linked by in-scope activities: %v", p1)
	}
	// the backdated docs hang off graph one's session, so they stay in
	// scope; graph two's activity+knowledge must be gone
	if !p1["Activity/old"] || !p1["Knowledge/oldk"] {
		t.Fatalf("project filter dropped graph-one chain docs: %v", p1)
	}
	oneActs, oneKs := 0, 0
	for id := range p1 {
		switch {
		case strings.HasPrefix(id, "Activity/"):
			oneActs++
		case strings.HasPrefix(id, "Knowledge/"):
			oneKs++
		}
	}
	if oneActs != 2 || oneKs != 2 {
		t.Fatalf("project graph-one must have 2 activities + 2 knowledge (fresh + backdated), got %d/%d: %v", oneActs, oneKs, p1)
	}

	// days filter: backdated activity+knowledge drop, everything else stays
	g, err = FetchGraph(c, GraphOptions{Days: 365})
	if err != nil {
		t.Fatal(err)
	}
	fresh := ids(g)
	if fresh["Activity/old"] || fresh["Knowledge/oldk"] {
		t.Fatalf("days filter must drop backdated docs: %v", fresh)
	}
	if !fresh["Project/graph-one"] || !fresh["Actor/hermes"] {
		t.Fatalf("days filter must keep projects/agents/sessions: %v", fresh)
	}
	// untyped nodes stay under a days-only filter (All Projects semantics)
	if !fresh["Concept/graphone"] || !fresh["Concept/graphtwo"] {
		t.Fatalf("days filter must keep untyped nodes: %v", fresh)
	}

	// project + days: the days window limits Activity/Knowledge nodes only;
	// untyped nodes stay (spec: days applies per-document to
	// Activity/Knowledge, never to the untyped nodes scoped through them).
	g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/graph-one", Days: 365})
	if err != nil {
		t.Fatal(err)
	}
	windowed := ids(g)
	if windowed["Activity/old"] || windowed["Knowledge/oldk"] {
		t.Fatalf("days must drop backdated docs from the project graph: %v", windowed)
	}
	if !windowed["Concept/old-concept"] || !windowed["Concept/graphone"] {
		t.Fatalf("days must not window untyped nodes: %v", windowed)
	}

	// both filters at once: project scope + days window
	g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/graph-two", Days: 365})
	if err != nil {
		t.Fatal(err)
	}
	both := ids(g)
	if both["Activity/old"] || both["Project/graph-one"] {
		t.Fatalf("combined filters wrong: %v", both)
	}
	if !both["Concept/graphtwo"] || both["Concept/graphone"] {
		t.Fatalf("combined filters must scope concepts to graph-two's chain: %v", both)
	}
	twoKs := 0
	for id := range both {
		if strings.HasPrefix(id, "Knowledge/") {
			twoKs++
		}
	}
	if twoKs != 1 {
		t.Fatalf("project graph-two must have exactly 1 knowledge, got %d: %v", twoKs, both)
	}
}

// TestFetchGraphProjectScopesLinkedNodesLive pins the project-scoped
// untyped-node semantics: concepts/artifacts are global in All Projects but
// in a project graph appear IFF an in-scope node links to them; repositories
// follow the scoped project's repositories rel and in-scope artifacts;
// actors follow in-scope sessions (+ operated_by owners); only the scoped
// Project node is present. Two projects share one concept and each has
// private concepts/artifacts, so the shared one must appear in both scoped
// graphs while the private ones stay home.
func TestFetchGraphProjectScopesLinkedNodesLive(t *testing.T) {
	setupCmdDB(t)

	// Project one: activity mentions shared+private concepts and produces a
	// private artifact; knowledge is about shared + a private concept.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Scope One",
		"--repo", "scope-repo-one", "--repo-remote", "https://example.com/one.git"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "implement", "--summary", "scope one work",
		"--mentions", "shared-scope,one-private", "--artifacts", "one.txt",
		"--repo", "scope-repo-one"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"scope one lesson", "--about", "shared-scope,one-k-private"}); err != nil {
		t.Fatal(err)
	}
	// an artifact whose repository is linked ONLY through the artifact
	// (not through Project.repositories)
	if err := CmdLog([]string{"--kind", "implement", "--summary", "artifact-only repo",
		"--artifacts", "extra.txt", "--repo", "artifact-only"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}

	// Project two: same shape, sharing only Concept/shared-scope.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Scope Two",
		"--repo", "scope-repo-two", "--repo-remote", "https://example.com/two.git"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "fix", "--summary", "scope two work",
		"--mentions", "shared-scope,two-private", "--artifacts", "two.txt",
		"--repo", "scope-repo-two"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"scope two lesson", "--about", "shared-scope,two-k-private"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}

	c := NewClient(LoadConfig())
	// A repository linked ONLY through Project.repositories (no artifact
	// references it) — the other repository inclusion path.
	if _, err := c.Post([]map[string]any{
		{"@type": "Repository", "@id": "Repository/project-only", "name": "project-only"},
	}, "tester", "seed project-only repo", false); err != nil {
		t.Fatal(err)
	}
	// Project.repositories is not CLI-settable — seed it directly (the
	// TestFetchGraphRepositoryLive precedent).
	for projectID, repoIDs := range map[string][]any{
		"Project/scope-one": {"Repository/scope-repo-one", "Repository/project-only"},
		"Project/scope-two": {"Repository/scope-repo-two"},
	} {
		proj, found, err := c.GetOne(projectID)
		if err != nil || !found {
			t.Fatalf("project %s missing: found=%v err=%v", projectID, found, err)
		}
		proj["repositories"] = repoIDs
		if err := c.Replace(proj, "tester", "seed project.repositories"); err != nil {
			t.Fatal(err)
		}
	}

	ids := func(g GraphJSON) map[string]bool {
		m := map[string]bool{}
		for _, n := range g.Nodes {
			m[n.ID] = true
		}
		return m
	}
	oneArtifact, twoArtifact := ArtifactID("one.txt"), ArtifactID("two.txt")
	extraArtifact := ArtifactID("extra.txt")

	// project one: shared + one-private concepts, both artifacts, all three
	// repositories (project rel + artifact rel), the scoped project only.
	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/scope-one"})
	if err != nil {
		t.Fatal(err)
	}
	p1 := ids(g)
	for _, id := range []string{
		"Project/scope-one", "Actor/hermes",
		"Concept/shared-scope", "Concept/one-private", "Concept/one-k-private",
		oneArtifact, extraArtifact,
		"Repository/scope-repo-one", "Repository/artifact-only", "Repository/project-only",
	} {
		if !p1[id] {
			t.Fatalf("project scope-one missing %s: %v", id, p1)
		}
	}
	for _, id := range []string{
		"Project/scope-two",
		"Concept/two-private", "Concept/two-k-private",
		twoArtifact, "Repository/scope-repo-two",
	} {
		if p1[id] {
			t.Fatalf("project scope-one leaked %s: %v", id, p1)
		}
	}

	// project two: the shared concept appears here too; project one's
	// private concepts/artifacts/repo stay out.
	g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/scope-two"})
	if err != nil {
		t.Fatal(err)
	}
	p2 := ids(g)
	for _, id := range []string{
		"Project/scope-two", "Actor/hermes",
		"Concept/shared-scope", "Concept/two-private", "Concept/two-k-private",
		twoArtifact, "Repository/scope-repo-two",
	} {
		if !p2[id] {
			t.Fatalf("project scope-two missing %s: %v", id, p2)
		}
	}
	for _, id := range []string{
		"Project/scope-one",
		"Concept/one-private", "Concept/one-k-private",
		oneArtifact, extraArtifact,
		"Repository/scope-repo-one", "Repository/artifact-only", "Repository/project-only",
	} {
		if p2[id] {
			t.Fatalf("project scope-two leaked %s: %v", id, p2)
		}
	}

	// All Projects: unchanged — every project's untyped nodes are present.
	g, err = FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	all := ids(g)
	for _, id := range []string{
		"Project/scope-one", "Project/scope-two",
		"Concept/shared-scope", "Concept/one-private", "Concept/one-k-private",
		"Concept/two-private", "Concept/two-k-private",
		oneArtifact, twoArtifact, extraArtifact,
		"Repository/scope-repo-one", "Repository/scope-repo-two",
		"Repository/artifact-only", "Repository/project-only",
	} {
		if !all[id] {
			t.Fatalf("All Projects graph missing %s: %v", id, all)
		}
	}
}

// TestFetchGraphProjectScopesActorTenancyLive pins the actor/identity half
// of the project scope: in-scope sessions' actors plus their operated_by
// owners (so no tenancy link dangles), and IdentityEntry scoped to those
// actors via the Actor.identities relation (migration 006).
func TestFetchGraphProjectScopesActorTenancyLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "jamie", "actor_type": "human",
			"identities": []any{"IdentityEntry/jamie-gh"}},
		{"@type": "IdentityEntry", "@id": "IdentityEntry/jamie-gh", "handle": "kj4tbt", "context": "github"},
		{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/jamie", "identities": []any{"IdentityEntry/hermes-gh"}},
		{"@type": "IdentityEntry", "@id": "IdentityEntry/hermes-gh", "handle": "hermes-bot", "context": "github"},
		{"@type": "Actor", "@id": "Actor/other", "name": "other", "actor_type": "human",
			"identities": []any{"IdentityEntry/other-gh"}},
		{"@type": "IdentityEntry", "@id": "IdentityEntry/other-gh", "handle": "other-bot", "context": "github"},
		{"@type": "Project", "@id": "Project/tenancy", "name": "Tenancy"},
		{"@type": "Project", "@id": "Project/other", "name": "Other"},
		{"@type": "Session", "@id": "Session/tenancy-1", "actor": "Actor/jamie/hermes",
			"project": "Project/tenancy", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Session", "@id": "Session/other-1", "actor": "Actor/other",
			"project": "Project/other", "started_at": "2026-12-01T09:00:00Z"},
	}, "tester", "seed tenancy", false); err != nil {
		t.Fatal(err)
	}

	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/tenancy"})
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]Node{}
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	agent, ok := nodes["Actor/jamie/hermes"]
	if !ok {
		t.Fatalf("in-scope session actor missing: %v", nodes)
	}
	owner, ok := nodes["Actor/jamie"]
	if !ok {
		t.Fatalf("operated_by owner missing (dangling tenancy link): %v", nodes)
	}
	if _, ok := nodes["Actor/other"]; ok {
		t.Fatalf("other project's actor leaked: %v", nodes)
	}
	// IdentityEntry scoped to the in-scope actors materializes on them.
	if len(agent.Identities) != 1 || agent.Identities[0].Handle != "hermes-bot" {
		t.Fatalf("agent identities must materialize from in-scope entries: %+v", agent.Identities)
	}
	if len(owner.Identities) != 1 || owner.Identities[0].Handle != "kj4tbt" {
		t.Fatalf("owner identities must materialize from in-scope entries: %+v", owner.Identities)
	}
	// the tenancy edge resolves inside the scoped node set
	seen := false
	for _, l := range g.Links {
		if l.Source == "Actor/jamie/hermes" && l.Rel == "operated_by" && l.Target == "Actor/jamie" {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("operated_by link missing from scoped graph: %+v", g.Links)
	}
}

// TestBuildGraphParentLink pins the 13th link predicate (spec §3.2
// amendment): Session.parent — the optional single-valued Session→Session
// delegation edge. Source = the child session, target = the parent (triple
// direction); an absent parent emits no link.
func TestBuildGraphParentLink(t *testing.T) {
	sessions := []Session{
		parseSession(map[string]any{"@id": "Session/s0", "actor": "Actor/hermes",
			"project": "Project/p1", "started_at": "2026-12-01T09:00:00Z"}),
		parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
			"project": "Project/p1", "started_at": "2026-12-01T10:00:00Z", "parent": "Session/s0"}),
	}
	g := BuildGraph(nil, nil, sessions, nil, nil, nil, nil, nil, nil)
	want := "Session/s1|parent|Session/s0"
	seen := false
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if l.Rel == "parent" && k != want {
			t.Fatalf("unexpected parent link %q in %+v", k, g.Links)
		}
		if k == want {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("parent link %q missing in %+v", want, g.Links)
	}
	// an unset parent must not emit an empty-target link
	for _, l := range g.Links {
		if l.Target == "" || l.Source == "" {
			t.Fatalf("link with empty endpoint leaked: %+v", l)
		}
	}
}

// TestFetchGraphParentLinkLive is the parent-rel live parity gate (spec §3.2
// amendment): a session seeded with --parent-session must render from the
// real server as {source: <child>, target: <parent>, rel: "parent"} — the
// parent rides in the session branch's ReadDocument, so only the link
// builder decides — and no rel outside the 21-rel normative set may leak.
func TestFetchGraphParentLinkLive(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Parent Graph"}); err != nil {
		t.Fatal(err)
	}
	parent, _, _ := ReadState()
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Parent Graph",
		"--parent-session", parent.SessionID}); err != nil {
		t.Fatal(err)
	}
	child, _, _ := ReadState()
	c := NewClient(LoadConfig())
	g, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	want := child.SessionID + "|parent|" + parent.SessionID
	allowedRels := map[string]bool{
		"actor": true, "project": true, "session": true, "part_of": true,
		"mentions": true, "produced": true, "related_to": true,
		"discovered_in": true, "about": true, "supersedes": true,
		"repositories": true, "repository": true, "parent": true,
		"actors": true, "co_mention": true, "operated_by": true,
		"references": true, "provider": true, "model": true,
		"activity": true, "instance_of": true, // 21 rels (§3.2)
	}
	seen := false
	for _, l := range g.Links {
		if !allowedRels[l.Rel] {
			t.Fatalf("leaked link rel %q: %+v", l.Rel, l)
		}
		if l.Source+"|"+l.Rel+"|"+l.Target == want {
			seen = true
		}
	}
	if !seen {
		t.Fatalf("seeded parent edge must render as %q, links: %+v", want, g.Links)
	}
}

// TestBuildGraphRepository pins the Repository node mapping (kind
// "Repository", label = name) and EXACTLY three new link predicates —
// Project.repositories, Session.repository, Artifact.repository (Task 18e).
// No other new rel may leak into the payload.
func TestBuildGraphRepository(t *testing.T) {
	projects := []Project{parseProject(map[string]any{"@id": "Project/p1", "name": "p1",
		"repositories": []any{"Repository/aglog"}})}
	sessions := []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
		"project": "Project/p1", "started_at": "2026-12-01T09:00:00Z", "repository": "Repository/aglog"})}
	artifacts := []Artifact{parseArtifact(map[string]any{"@id": "Artifact/a1",
		"locator": "64a61b1", "at": "2026-12-01T10:00:00Z", "repository": "Repository/aglog"})}
	repositories := []Repository{parseRepository(map[string]any{"@id": "Repository/aglog",
		"name": "aglog", "remote": "https://example.com/aglog.git"})}
	g := BuildGraph(nil, projects, sessions, nil, nil, nil, artifacts, repositories, nil)

	var repoNode *Node
	for i, n := range g.Nodes {
		if n.ID == "Repository/aglog" {
			repoNode = &g.Nodes[i]
		}
	}
	if repoNode == nil {
		t.Fatalf("Repository node missing: %+v", g.Nodes)
	}
	if repoNode.Type != "Repository" || repoNode.Label != "aglog" {
		t.Fatalf("repo node must be kind Repository with label = name, got %+v", repoNode)
	}

	want := map[string]bool{
		"Project/p1|repositories|Repository/aglog": false,
		"Session/s1|repository|Repository/aglog":   false,
		"Artifact/a1|repository|Repository/aglog":  false,
	}
	allowedRels := map[string]bool{
		"actor": true, "project": true, "session": true, "part_of": true,
		"mentions": true, "produced": true, "related_to": true,
		"discovered_in": true, "about": true, "supersedes": true,
		"repositories": true, "repository": true,
		"parent": true, // 13th rel (spec §3.2 amendment): Session→Session delegation
		"actors": true, "co_mention": true, "operated_by": true,
		"references": true, "provider": true, "model": true,
		"activity": true, "instance_of": true, // 21-rel normative set
	}
	for _, l := range g.Links {
		if !allowedRels[l.Rel] {
			t.Fatalf("leaked link rel %q: %+v", l.Rel, l)
		}
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if _, ok := want[k]; ok {
			want[k] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("missing repo link %s in %+v", k, g.Links)
		}
	}
}

// TestGraphWoqlQueryAST pins the pushed-down filters in the generated WOQL
// AST: one Or over per-type branches (rdf:type + ReadDocument), project
// scope as join triples on the session→activity→discovered_in chain, days
// as a Gte over a typed xsd:dateTime literal.
func TestGraphWoqlQueryAST(t *testing.T) {
	testClosure := []string{"Artifact/a1", "Artifact/a2"}
	// no filters: 13 plain branches (7 document types + Repository, Task
	// 18e, + IdentityEntry, migration 006 — the handle entries materialize
	// into Actor nodes, never graph nodes — + the four migration-008
	// shared model-telemetry classes)
	q := graphWoqlQuery(GraphOptions{}, "", nil, nil)
	ors := q["or"].([]map[string]any)
	if len(ors) != 13 {
		t.Fatalf("expected 13 type branches, got %d", len(ors))
	}
	first := ors[0]["and"].([]map[string]any)
	if first[0]["@type"] != "Triple" || first[len(first)-1]["@type"] != "ReadDocument" {
		t.Fatalf("branch must be isa-triple + conds + ReadDocument: %v", first)
	}
	class := first[0]["object"].(map[string]any)["node"]
	if class != "@schema:Actor" {
		t.Fatalf("first branch must be Agent, got %v", class)
	}
	// 8th branch: Repository — isa-triple + ReadDocument, no filters
	last := ors[7]["and"].([]map[string]any)
	if last[0]["object"].(map[string]any)["node"] != "@schema:Repository" ||
		last[len(last)-1]["@type"] != "ReadDocument" || len(last) != 2 {
		t.Fatalf("8th branch must be plain Repository (isa + read): %v", last)
	}
	// 9th branch: IdentityEntry — plain (isa + read), the migration 006
	// handle entries; BuildGraph materializes them into Actor nodes
	ninth := ors[8]["and"].([]map[string]any)
	if ninth[0]["object"].(map[string]any)["node"] != "@schema:IdentityEntry" ||
		ninth[len(ninth)-1]["@type"] != "ReadDocument" || len(ninth) != 2 {
		t.Fatalf("9th branch must be plain IdentityEntry (isa + read): %v", ninth)
	}
	// 10th-13th branches (migration 008): Provider, Model, ModelUsage and
	// AgentHarness — plain (isa + read) for All-Projects, so unlinked
	// globals are discoverable.
	for i, class := range []string{"Provider", "Model", "ModelUsage", "AgentHarness"} {
		branch := ors[9+i]["and"].([]map[string]any)
		if branch[0]["object"].(map[string]any)["node"] != "@schema:"+class ||
			branch[len(branch)-1]["@type"] != "ReadDocument" || len(branch) != 2 {
			t.Fatalf("branch %d must be plain %s (isa + read): %v", 9+i, class, branch)
		}
	}

	// project filter: session branch pins project, activity/knowledge chain through S/A
	q = graphWoqlQuery(GraphOptions{ProjectID: "Project/p1"}, "", testClosure, nil)
	ors = q["or"].([]map[string]any)
	if len(ors) != 13 {
		t.Fatalf("expected 13 type branches, got %d", len(ors))
	}
	branchConds := func(i int) []map[string]any {
		return ors[i]["and"].([]map[string]any)
	}
	// branch order: Agent(0) Project(1) Session(2) Activity(3) Knowledge(4) Concept(5) Artifact(6)
	// Repository(7) IdentityEntry(8) Provider(9) Model(10) ModelUsage(11) AgentHarness(12)
	// sessions branch: Triple(D, project, "Project/p1")
	sess := branchConds(2)
	proj := sess[1]["object"].(map[string]any)
	if proj["node"] != "Project/p1" {
		t.Fatalf("session branch not project-pinned: %v", sess)
	}
	// activities branch: session join + project on S
	acts := branchConds(3)
	if len(acts) != 4 { // isa, session-join, project-on-S, read
		t.Fatalf("activity branch conds: %v", acts)
	}
	if acts[1]["object"].(map[string]any)["variable"] != "S" {
		t.Fatalf("activity branch must join via session var S: %v", acts)
	}
	if acts[2]["subject"].(map[string]any)["variable"] != "S" ||
		acts[2]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("activity branch must pin S's project: %v", acts)
	}
	// knowledge branch: discovered_in → A, A.session → S, S.project → p1
	kn := branchConds(4)
	if len(kn) != 5 {
		t.Fatalf("knowledge branch conds: %v", kn)
	}
	if kn[1]["object"].(map[string]any)["variable"] != "A" ||
		kn[2]["subject"].(map[string]any)["variable"] != "A" ||
		kn[3]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("knowledge branch chain wrong: %v", kn)
	}

	// untyped-node branches: scoped to the project's own linked subgraph
	// project branch: D pinned to the scoped project (only that Project node)
	projBranch := branchConds(1)
	if len(projBranch) != 3 || projBranch[1]["@type"] != "Equals" {
		t.Fatalf("project branch must pin D to the scoped project: %v", projBranch)
	}
	// actor branch: Or(session actor, operated_by owner, in-scope activity
	// actors, those activity actors' operated_by owners)
	actorBranch := branchConds(0)
	if len(actorBranch) != 3 {
		t.Fatalf("actor branch must carry scope conditions: %v", actorBranch)
	}
	actorOr := actorBranch[1]["or"].([]map[string]any)
	if len(actorOr) != 4 {
		t.Fatalf("actor branch must have 4 disjuncts: %v", actorOr)
	}
	// concept branch: Or(activity mentions, knowledge about)
	conceptBranch := branchConds(5)
	if len(conceptBranch) != 3 {
		t.Fatalf("concept branch must carry scope conditions: %v", conceptBranch)
	}
	conceptOr := conceptBranch[1]["or"].([]map[string]any)
	if len(conceptOr) != 2 {
		t.Fatalf("concept branch must have 2 disjuncts: %v", conceptOr)
	}
	cAct := conceptOr[0]["and"].([]map[string]any)
	if cAct[0]["predicate"].(map[string]any)["node"] != "mentions" ||
		cAct[0]["object"].(map[string]any)["variable"] != "D" {
		t.Fatalf("concept activity disjunct must be (activity mentions D): %v", cAct)
	}
	cKn := conceptOr[1]["and"].([]map[string]any)
	if cKn[0]["predicate"].(map[string]any)["node"] != "about" ||
		cKn[0]["object"].(map[string]any)["variable"] != "D" {
		t.Fatalf("concept knowledge disjunct must be (knowledge about D): %v", cKn)
	}
	// artifact branch (migration 007): the resolved closure as one Member
	// filter — no Path/PathPlus simple-path enumeration.
	artifactBranch := branchConds(6)
	if len(artifactBranch) != 3 {
		t.Fatalf("artifact branch must be isa + scope + read: %v", artifactBranch)
	}
	if artifactBranch[1]["@type"] != "Member" {
		t.Fatalf("artifact scope must be a Member filter: %v", artifactBranch[1])
	}
	if artifactBranch[1]["member"].(map[string]any)["variable"] != "D" {
		t.Fatalf("artifact Member must test D: %v", artifactBranch[1])
	}
	closureList := artifactBranch[1]["list"].(map[string]any)["list"].([]map[string]any)
	if len(closureList) != len(testClosure) {
		t.Fatalf("artifact Member list must carry the resolved closure: %v", closureList)
	}
	for i, want := range testClosure {
		if closureList[i]["node"] != want {
			t.Fatalf("artifact Member list[%d] = %v, want %s", i, closureList[i], want)
		}
	}
	// repository branch: Or(project repositories, session repository,
	// in-scope artifact repository)
	repoBranch := branchConds(7)
	if len(repoBranch) != 3 {
		t.Fatalf("repository branch must carry scope conditions: %v", repoBranch)
	}
	repoOr := repoBranch[1]["or"].([]map[string]any)
	if len(repoOr) != 3 {
		t.Fatalf("repository branch must have 3 disjuncts: %v", repoOr)
	}
	if repoOr[0]["subject"].(map[string]any)["node"] != "Project/p1" ||
		repoOr[0]["predicate"].(map[string]any)["node"] != "repositories" {
		t.Fatalf("repository branch must include the scoped project's repositories rel: %v", repoOr[0])
	}
	// session repository disjunct: (SR repository D) AND (SR project p1)
	sessRepo := repoOr[1]["and"].([]map[string]any)
	if len(sessRepo) != 2 ||
		sessRepo[0]["predicate"].(map[string]any)["node"] != "repository" ||
		sessRepo[0]["object"].(map[string]any)["variable"] != "D" ||
		sessRepo[1]["subject"].(map[string]any)["variable"] != "SR" ||
		sessRepo[1]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("repository branch must include in-scope Session.repository: %v", repoOr[1])
	}
	// artifact repository disjunct: (RA repository D) AND Member(RA, closure)
	repoArtifact := repoOr[2]["and"].([]map[string]any)
	if len(repoArtifact) != 2 || repoArtifact[1]["@type"] != "Member" {
		t.Fatalf("repository artifact disjunct must be (repository triple, Member): %v", repoOr[2])
	}
	if repoArtifact[1]["member"].(map[string]any)["variable"] != "RA" {
		t.Fatalf("repository Member must test RA: %v", repoArtifact[1])
	}
	// identity branch: Or(session actor identities, operated_by owner
	// identities, activity actor identities, activity actor owner identities)
	identityBranch := branchConds(8)
	if len(identityBranch) != 3 {
		t.Fatalf("identity branch must carry scope conditions: %v", identityBranch)
	}
	identityOr := identityBranch[1]["or"].([]map[string]any)
	if len(identityOr) != 4 {
		t.Fatalf("identity branch must have 4 disjuncts: %v", identityOr)
	}

	// Migration-008 branches: project-scoped reachability, never the
	// whole global set.
	providerBranch := branchConds(9)
	if len(providerBranch) != 8 ||
		providerBranch[1]["object"].(map[string]any)["node"] != "@schema:Model" ||
		providerBranch[2]["predicate"].(map[string]any)["node"] != "provider" {
		t.Fatalf("provider branch must be reached through Model.provider: %v", providerBranch)
	}
	modelBranch := branchConds(10)
	if len(modelBranch) != 6 ||
		modelBranch[1]["object"].(map[string]any)["node"] != "@schema:ModelUsage" ||
		modelBranch[2]["predicate"].(map[string]any)["node"] != "model" {
		t.Fatalf("model branch must be reached through ModelUsage.model: %v", modelBranch)
	}
	usageBranch := branchConds(11)
	if len(usageBranch) != 4 ||
		usageBranch[1]["predicate"].(map[string]any)["node"] != "session" {
		t.Fatalf("model-usage branch must be scoped through its session: %v", usageBranch)
	}
	harnessBranch := branchConds(12)
	if len(harnessBranch) != 3 {
		t.Fatalf("harness branch must carry actor-scope conditions: %v", harnessBranch)
	}
	harnessAnd := harnessBranch[1]["and"].([]map[string]any)
	if len(harnessAnd) != 2 || harnessAnd[0]["@type"] != "Or" ||
		harnessAnd[1]["predicate"].(map[string]any)["node"] != "instance_of" {
		t.Fatalf("harness branch must be an in-scope actor's instance_of: %v", harnessBranch)
	}

	// project + days: the days window stays on Activity/Knowledge only —
	// untyped-node scope disjuncts carry no days condition (spec: days
	// limits Activity/Knowledge nodes; untyped nodes are not windowed).
	q = graphWoqlQuery(GraphOptions{ProjectID: "Project/p1"}, "2026-11-24T12:00:00Z", testClosure, nil)
	ors = q["or"].([]map[string]any)
	hasGte := func(cond map[string]any) bool {
		and, ok := cond["and"].([]map[string]any)
		return ok && len(and) == 2 && and[1]["@type"] == "Gte"
	}
	lastHasGte := func(d map[string]any) bool {
		conds, _ := d["and"].([]map[string]any)
		if len(conds) == 0 {
			return false
		}
		return hasGte(conds[len(conds)-1])
	}
	for _, i := range []int{0, 5, 7, 8} {
		or := ors[i]["and"].([]map[string]any)[1]["or"].([]map[string]any)
		for j, d := range or {
			if lastHasGte(d) {
				t.Fatalf("branch %d disjunct %d must not carry a days condition: %v", i, j, d)
			}
		}
	}
	// Migration-008 branches are also unwindowed (days limits
	// Activity/Knowledge nodes only; ModelUsage.at is never windowed).
	for _, i := range []int{9, 10, 11, 12} {
		branchJSON, _ := json.Marshal(ors[i])
		if strings.Contains(string(branchJSON), `"@type":"Gte"`) {
			t.Fatalf("branch %d must not carry a days condition: %s", i, branchJSON)
		}
	}
	// The artifact branch is a Member filter now; it must carry neither a
	// days condition nor a Path/PathPlus walk.
	artifactJSON, _ := json.Marshal(ors[6])
	if strings.Contains(string(artifactJSON), `"@type":"Gte"`) ||
		strings.Contains(string(artifactJSON), `"@type":"Path"`) {
		t.Fatalf("artifact branch must be a plain Member filter: %s", artifactJSON)
	}
	// And the whole project query must be free of path enumeration.
	wholeJSON, _ := json.Marshal(q)
	if strings.Contains(string(wholeJSON), "PathPlus") || strings.Contains(string(wholeJSON), `"@type":"Path"`) {
		t.Fatalf("project graph query must not enumerate paths: %s", wholeJSON)
	}

	// days filter: Gte with a typed dateTime literal on activity+knowledge branches
	q = graphWoqlQuery(GraphOptions{}, "2026-11-24T12:00:00Z", nil, nil)
	ors = q["or"].([]map[string]any)
	for _, i := range []int{3, 4} {
		conds := ors[i]["and"].([]map[string]any)
		gte := conds[1]["and"].([]map[string]any)[1]
		if gte["@type"] != "Gte" {
			t.Fatalf("days filter must be Gte: %v", gte)
		}
		lit := gte["right"].(map[string]any)["data"].(map[string]any)
		if lit["@type"] != "xsd:dateTime" || lit["@value"] != "2026-11-24T12:00:00Z" {
			t.Fatalf("cutoff literal must be typed xsd:dateTime: %v", lit)
		}
	}
	// unfiltered branches must NOT carry a days condition
	q = graphWoqlQuery(GraphOptions{}, "2026-11-24T12:00:00Z", nil, nil)
	ors = q["or"].([]map[string]any)
	for _, i := range []int{0, 1, 2, 5, 6, 7, 8, 9, 10, 11, 12} {
		if conds := ors[i]["and"].([]map[string]any); len(conds) != 2 {
			t.Fatalf("branch %d must stay unfiltered: %v", i, conds)
		}
	}
}

// assertGraphLinkEndpointsPresent pins the graph-wide invariant (spec §3.2): every
// emitted link has both endpoints in the node set. A scoped graph proves it
// by construction; this makes the contract explicit for any payload.
func assertGraphLinkEndpointsPresent(t *testing.T, g GraphJSON) {
	t.Helper()
	nodes := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		nodes[n.ID] = true
	}
	for _, l := range g.Links {
		if !nodes[l.Source] || !nodes[l.Target] {
			t.Fatalf("dangling link %s|%s|%s (nodes: %v)", l.Source, l.Rel, l.Target, nodes)
		}
	}
}

// TestBuildGraphLinkEndpointInvariant pins the link-set invariant in the
// pure builder: references to documents outside the supplied node set are
// not serialized. The scoped project's co_mention to another project and
// cross-project supersedes/parent/part_of/related_to links all suppress;
// links whose endpoints exist stay.
func TestBuildGraphLinkEndpointInvariant(t *testing.T) {
	actors := []Actor{
		parseActor(map[string]any{"@id": "Actor/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/jamie", "identities": []any{"IdentityEntry/hermes-gh"}}),
		parseActor(map[string]any{"@id": "Actor/jamie", "name": "jamie", "actor_type": "human"}),
	}
	projects := []Project{parseProject(map[string]any{"@id": "Project/p1", "name": "p1",
		"repositories": []any{"Repository/r1", "Repository/missing"},
		"co_mention":   []any{"Project/p2"}})}
	sessions := []Session{parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
		"project": "Project/p1", "repository": "Repository/r1", "parent": "Session/other",
		"started_at": "2026-12-01T09:00:00Z"})}
	activities := []Activity{parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix",
		"summary": "s", "at": "2026-12-01T10:00:00Z", "session": "Session/s1",
		"actors": []any{"Actor/hermes", "Actor/jamie"}, "part_of": "Activity/other",
		"related_to": []any{"Activity/other"}, "mentions": []any{"Concept/c1", "Concept/missing"}})}
	knowledge := []Knowledge{parseKnowledge(map[string]any{"@id": "Knowledge/k1",
		"statement": "s", "at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/a1",
		"about": []any{"Concept/c1", "Concept/missing"}, "supersedes": "Knowledge/other"})}
	concepts := []Concept{parseConcept(map[string]any{"@id": "Concept/c1", "label": "c1"})}
	artifacts := []Artifact{parseArtifact(map[string]any{"@id": "Artifact/a1",
		"path": "x", "at": "2026-12-01T10:30:00Z", "repository": "Repository/r1"})}
	repositories := []Repository{parseRepository(map[string]any{"@id": "Repository/r1", "name": "r1"})}
	identityEntries := []IdentityEntry{parseIdentityEntry(map[string]any{
		"@id": "IdentityEntry/hermes-gh", "handle": "hermes-bot", "context": "github"})}

	g := BuildGraph(actors, projects, sessions, activities, knowledge, concepts, artifacts,
		repositories, identityEntries)
	assertGraphLinkEndpointsPresent(t, g)

	want := map[string]bool{
		"Session/s1|repository|Repository/r1":   false,
		"Activity/a1|actors|Actor/jamie":        false,
		"Actor/hermes|operated_by|Actor/jamie":  false,
		"Knowledge/k1|about|Concept/c1":         false,
		"Project/p1|repositories|Repository/r1": false,
	}
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if _, ok := want[k]; ok {
			want[k] = true
		}
		switch l.Rel {
		case "co_mention", "supersedes", "parent", "part_of", "related_to":
			t.Fatalf("out-of-scope %s link must be suppressed: %+v", l.Rel, l)
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("missing in-scope link %s in %+v", k, g.Links)
		}
	}
}

// TestBuildGraphAllProjectsCrossProjectLinksPreserved pins the All-Projects
// behavior: with every document in the node set, co_mention and the
// cross-project typed links resolve and are emitted unchanged.
func TestBuildGraphAllProjectsCrossProjectLinksPreserved(t *testing.T) {
	projects := []Project{
		parseProject(map[string]any{"@id": "Project/p1", "name": "p1", "co_mention": []any{"Project/p2"}}),
		parseProject(map[string]any{"@id": "Project/p2", "name": "p2"}),
	}
	sessions := []Session{
		parseSession(map[string]any{"@id": "Session/s1", "project": "Project/p1",
			"started_at": "2026-12-01T09:00:00Z", "parent": "Session/s2"}),
		parseSession(map[string]any{"@id": "Session/s2", "project": "Project/p2",
			"started_at": "2026-12-01T09:00:00Z"}),
	}
	activities := []Activity{
		parseActivity(map[string]any{"@id": "Activity/a1", "kind": "fix", "summary": "s",
			"at": "2026-12-01T10:00:00Z", "session": "Session/s1",
			"part_of": "Activity/a2", "related_to": []any{"Activity/a2"}}),
		parseActivity(map[string]any{"@id": "Activity/a2", "kind": "fix", "summary": "s",
			"at": "2026-12-01T10:00:00Z", "session": "Session/s2"}),
	}
	knowledge := []Knowledge{
		parseKnowledge(map[string]any{"@id": "Knowledge/k1", "statement": "s",
			"at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/a1", "supersedes": "Knowledge/k2"}),
		parseKnowledge(map[string]any{"@id": "Knowledge/k2", "statement": "s",
			"at": "2026-12-01T10:30:00Z", "discovered_in": "Activity/a2"}),
	}
	g := BuildGraph(nil, projects, sessions, activities, knowledge, nil, nil, nil, nil)
	assertGraphLinkEndpointsPresent(t, g)
	want := map[string]bool{
		"Project/p1|co_mention|Project/p2":     false,
		"Session/s1|parent|Session/s2":         false,
		"Activity/a1|part_of|Activity/a2":      false,
		"Activity/a1|related_to|Activity/a2":   false,
		"Knowledge/k1|supersedes|Knowledge/k2": false,
	}
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if _, ok := want[k]; ok {
			want[k] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("All-Projects graph dropped %s: %+v", k, g.Links)
		}
	}
}

// TestFetchGraphProjectScopeLinkTargetInclusionLive is the live scope gate
// for the two inclusion fixes: a Session.repository target that is NOT in
// Project.repositories still appears, and a deviating Activity.actors target
// (not the session actor or its owner) appears with its identity. It also
// pins the no-dangling invariant and the co_mention / cross-project typed
// link suppression, plus the unchanged All-Projects graph.
func TestFetchGraphProjectScopeLinkTargetInclusionLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if _, err := c.Post([]map[string]any{
		{"@type": "IdentityEntry", "@id": "IdentityEntry/deviating-gh", "handle": "deviating", "context": "github"},
		{"@type": "IdentityEntry", "@id": "IdentityEntry/deviating-owner-gh", "handle": "deviating-owner", "context": "github"},
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Actor", "@id": "Actor/deviating-owner", "name": "deviating-owner", "actor_type": "human",
			"identities": []any{"IdentityEntry/deviating-owner-gh"}},
		{"@type": "Actor", "@id": "Actor/deviating", "name": "deviating", "actor_type": "human",
			"identities": []any{"IdentityEntry/deviating-gh"}, "operated_by": "Actor/deviating-owner"},
		{"@type": "Actor", "@id": "Actor/other", "name": "other", "actor_type": "human"},
		{"@type": "Project", "@id": "Project/other", "name": "Other"},
		{"@type": "Project", "@id": "Project/scoped", "name": "Scoped",
			"co_mention": []any{"Project/other"}},
		{"@type": "Repository", "@id": "Repository/session-only", "name": "session-only"},
		{"@type": "Session", "@id": "Session/other-1", "actor": "Actor/other",
			"project": "Project/other", "started_at": "2026-12-01T09:00:00Z"},
		{"@type": "Session", "@id": "Session/scoped-1", "actor": "Actor/hermes",
			"project": "Project/scoped", "repository": "Repository/session-only",
			"started_at": "2026-12-01T09:00:00Z", "parent": "Session/other-1"},
		{"@type": "Activity", "@id": "Activity/other-act", "kind": "fix", "summary": "other",
			"at": "2026-12-01T10:00:00Z", "session": "Session/other-1",
			"actors": []any{"Actor/other"}, "mentions": []any{}, "produced": []any{}},
		{"@type": "Activity", "@id": "Activity/scoped-act", "kind": "fix", "summary": "scoped",
			"at": "2026-12-01T10:00:00Z", "session": "Session/scoped-1",
			"actors": []any{"Actor/deviating"}, "mentions": []any{}, "produced": []any{},
			"part_of": "Activity/other-act", "related_to": []any{"Activity/other-act"}},
		{"@type": "Knowledge", "@id": "Knowledge/other-k", "statement": "other k",
			"at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/other-act", "about": []any{}},
		{"@type": "Knowledge", "@id": "Knowledge/scoped-k", "statement": "scoped k",
			"at": "2026-12-01T11:00:00Z", "discovered_in": "Activity/scoped-act",
			"about": []any{}, "supersedes": "Knowledge/other-k"},
	}, "tester", "seed scope edge cases", false); err != nil {
		t.Fatal(err)
	}

	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/scoped"})
	if err != nil {
		t.Fatal(err)
	}
	nodes := map[string]Node{}
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	if _, ok := nodes["Repository/session-only"]; !ok {
		t.Fatalf("Session.repository target missing from project scope: %v", nodes)
	}
	deviating, ok := nodes["Actor/deviating"]
	if !ok {
		t.Fatalf("deviating Activity.actors target missing from project scope: %v", nodes)
	}
	if len(deviating.Identities) != 1 || deviating.Identities[0].Handle != "deviating" {
		t.Fatalf("activity actor identity must materialize from in-scope entry: %+v", deviating.Identities)
	}
	// The activity actor's own operated_by owner is in scope too: the actor
	// branch's activity-actor owner disjunct must include it, its identity
	// must materialize, and the tenancy link must resolve.
	owner, ok := nodes["Actor/deviating-owner"]
	if !ok {
		t.Fatalf("activity actor's operated_by owner missing from project scope: %v", nodes)
	}
	if deviating.OperatedBy != "Actor/deviating-owner" {
		t.Fatalf("deviating actor operated_by = %q, want Actor/deviating-owner", deviating.OperatedBy)
	}
	if len(owner.Identities) != 1 || owner.Identities[0].Handle != "deviating-owner" {
		t.Fatalf("activity actor owner identity must materialize: %+v", owner.Identities)
	}
	for _, id := range []string{"Project/other", "Actor/other", "Activity/other-act", "Knowledge/other-k"} {
		if _, ok := nodes[id]; ok {
			t.Fatalf("out-of-scope %s leaked into project graph: %v", id, nodes)
		}
	}
	assertGraphLinkEndpointsPresent(t, g)

	want := map[string]bool{
		"Session/scoped-1|repository|Repository/session-only":  false,
		"Activity/scoped-act|actors|Actor/deviating":           false,
		"Actor/deviating|operated_by|Actor/deviating-owner":    false,
		"Session/scoped-1|project|Project/scoped":              false,
		"Knowledge/scoped-k|discovered_in|Activity/scoped-act": false,
	}
	forbidden := map[string]bool{
		"Project/scoped|co_mention|Project/other":           true,
		"Session/scoped-1|parent|Session/other-1":           true,
		"Activity/scoped-act|part_of|Activity/other-act":    true,
		"Activity/scoped-act|related_to|Activity/other-act": true,
		"Knowledge/scoped-k|supersedes|Knowledge/other-k":   true,
	}
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if _, ok := want[k]; ok {
			want[k] = true
		}
		if forbidden[k] {
			t.Fatalf("out-of-scope link must be suppressed: %s", k)
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("missing in-scope link %s in %+v", k, g.Links)
		}
	}

	// All Projects: unchanged — every cross-project typed link and the
	// co_mention edge resolve because both endpoints are in the node set.
	all, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	assertGraphLinkEndpointsPresent(t, all)
	allLinks := map[string]bool{}
	for _, l := range all.Links {
		allLinks[l.Source+"|"+l.Rel+"|"+l.Target] = true
	}
	for k := range forbidden {
		if !allLinks[k] {
			t.Fatalf("All-Projects graph must keep %s: %+v", k, all.Links)
		}
	}
}

// TestFetchGraphRepositoryLive is the Task 18e live parity gate: a seeded
// repo + the three edge kinds must come back from the real server as a
// Repository node with the right label, all three link kinds present, and
// no node kinds beyond the expected fixture set. Migration 008 adds
// AgentHarness here because session start derives a harness for the agent
// actor; Provider/Model/ModelUsage stay absent because no model/provider
// was supplied.
func TestFetchGraphRepositoryLive(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Repo Graph",
		"--repo", "aglog", "--repo-remote", "https://example.com/aglog.git",
		"--repo-path", "/Volumes/Development/hermes-rw/aglog"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdLog([]string{"--kind", "implement", "--summary", "commit abc1234 (aglog)",
		"--artifacts", "abc1234", "--repo", "aglog"}); err != nil {
		t.Fatal(err)
	}
	// Project.repositories is not CLI-settable (many-to-many; curated by
	// link/review passes) — seed it directly for the parity gate.
	c := NewClient(LoadConfig())
	proj, found, err := c.GetOne("Project/repo-graph")
	if err != nil || !found {
		t.Fatalf("project missing: found=%v err=%v", found, err)
	}
	proj["repositories"] = []any{"Repository/aglog"}
	if err := c.Replace(proj, "tester", "seed project.repositories"); err != nil {
		t.Fatal(err)
	}

	g, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	kinds := map[string]bool{}
	var repoNode *Node
	for i, n := range g.Nodes {
		kinds[n.Type] = true
		if n.ID == "Repository/aglog" {
			repoNode = &g.Nodes[i]
		}
	}
	if repoNode == nil {
		t.Fatalf("Repository node missing from live graph: %+v", g.Nodes)
	}
	if repoNode.Type != "Repository" || repoNode.Label != "aglog" {
		t.Fatalf("repo node must be kind Repository, label = name, got %+v", repoNode)
	}
	wantKinds := map[string]bool{"Actor": true, "Project": true, "Session": true,
		"Activity": true, "Artifact": true, "Repository": true, "AgentHarness": true}
	for k := range kinds {
		if !wantKinds[k] {
			t.Fatalf("leaked node kind %q (12-type normative set; fixture expects 7): %v", k, kinds)
		}
	}
	for k := range wantKinds {
		if !kinds[k] {
			t.Fatalf("missing node kind %q: %v", k, kinds)
		}
	}

	wantLinks := map[string]bool{
		"Project/repo-graph|repositories|Repository/aglog": false,
	}
	st, _, _ := ReadState()
	sessRepo := st.SessionID + "|repository|Repository/aglog"
	artRepo := ArtifactID("abc1234") + "|repository|Repository/aglog"
	seenSess, seenArt := false, false
	for _, l := range g.Links {
		k := l.Source + "|" + l.Rel + "|" + l.Target
		if k == sessRepo {
			seenSess = true
		}
		if k == artRepo {
			seenArt = true
		}
		if _, ok := wantLinks[k]; ok {
			wantLinks[k] = true
		}
	}
	for k, seen := range wantLinks {
		if !seen {
			t.Fatalf("missing link %s in %+v", k, g.Links)
		}
	}
	if !seenSess {
		t.Fatalf("session.repository link missing (%s) in %+v", sessRepo, g.Links)
	}
	if !seenArt {
		t.Fatalf("artifact.repository link missing (%s) in %+v", artRepo, g.Links)
	}
}

// TestWorkstreamWoqlQueryAST pins the workstream traversal AST: 3 branches
// (sessions of project; activities via session; knowledge via discovered_in
// + session), days pushed onto activity+knowledge only.
func TestWorkstreamWoqlQueryAST(t *testing.T) {
	q := workstreamWoqlQuery("Project/p1", "")
	ors := q["or"].([]map[string]any)
	if len(ors) != 3 {
		t.Fatalf("expected 3 branches, got %d", len(ors))
	}
	sess := ors[0]["and"].([]map[string]any)
	if sess[1]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("session branch not project-pinned: %v", sess)
	}
	acts := ors[1]["and"].([]map[string]any)
	if acts[1]["object"].(map[string]any)["variable"] != "S" ||
		acts[2]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("activity branch must join session→project: %v", acts)
	}
	kn := ors[2]["and"].([]map[string]any)
	if kn[1]["object"].(map[string]any)["variable"] != "A" ||
		kn[2]["object"].(map[string]any)["variable"] != "S" ||
		kn[3]["object"].(map[string]any)["node"] != "Project/p1" {
		t.Fatalf("knowledge branch chain wrong: %v", kn)
	}
	// days: activity+knowledge get the Gte condition, sessions stay unfiltered
	q = workstreamWoqlQuery("Project/p1", "2026-11-24T12:00:00Z")
	ors = q["or"].([]map[string]any)
	if conds := ors[0]["and"].([]map[string]any); len(conds) != 3 {
		t.Fatalf("session branch must not carry a days filter: %v", conds)
	}
	for _, i := range []int{1, 2} {
		conds := ors[i]["and"].([]map[string]any)
		gte := conds[len(conds)-2]["and"].([]map[string]any)[1]
		if gte["@type"] != "Gte" {
			t.Fatalf("branch %d missing days filter: %v", i, conds)
		}
	}
}

// TestCollectWorkstreamSortsLive pins the documented /timeline sorts
// (sessions by started_at asc, activities+knowledge by at asc) against the
// live server, with deliberately out-of-order documents.
func TestCollectWorkstreamSortsLive(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Sort Pin"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	// insert out of chronological order: late session first, early second
	if _, err := c.Post([]map[string]any{
		{"@type": "Session", "@id": "Session/late", "actor": "Actor/hermes",
			"project": "Project/sort-pin", "started_at": "2026-06-02T09:00:00Z", "summary": "late"},
		{"@type": "Session", "@id": "Session/early", "actor": "Actor/hermes",
			"project": "Project/sort-pin", "started_at": "2026-06-01T09:00:00Z", "summary": "early"},
		{"@type": "Activity", "@id": "Activity/late-act", "kind": "fix", "summary": "late act",
			"at": "2026-06-02T10:00:00Z", "session": "Session/late", "mentions": []any{}, "produced": []any{}, "related_to": []any{}},
		{"@type": "Activity", "@id": "Activity/early-act", "kind": "fix", "summary": "early act",
			"at": "2026-06-01T10:00:00Z", "session": "Session/early", "mentions": []any{}, "produced": []any{}, "related_to": []any{}},
		{"@type": "Knowledge", "@id": "Knowledge/late-k", "statement": "late lesson",
			"at": "2026-06-02T11:00:00Z", "discovered_in": "Activity/late-act", "about": []any{}},
		{"@type": "Knowledge", "@id": "Knowledge/early-k", "statement": "early lesson",
			"at": "2026-06-01T11:00:00Z", "discovered_in": "Activity/early-act", "about": []any{}},
	}, "tester", "sort pin", false); err != nil {
		t.Fatal(err)
	}
	d, err := CollectWorkstream(c, "Project/sort-pin", 0, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Sessions) != 3 || d.Sessions[0].ID() != "Session/early" || d.Sessions[1].ID() != "Session/late" {
		t.Fatalf("sessions not started_at asc: %+v", d.Sessions)
	}
	if len(d.Activities) != 2 || d.Activities[0].ID() != "Activity/early-act" {
		t.Fatalf("activities not at asc: %+v", d.Activities)
	}
	if len(d.Knowledge) != 2 || d.Knowledge[0].ID() != "Knowledge/early-k" {
		t.Fatalf("knowledge not at asc: %+v", d.Knowledge)
	}
	_ = st
}

// TestFetchGraphArtifactClosureScopingLive pins the migration-007 object
// graph scoping rule with an AWS-shaped fixture: an in-scope activity's
// referenced instance pulls its AMI, role, account and the role's policy
// (transitive references|part_of closure); a knowledge-referenced object is
// a direct seed; the other project's objects stay excluded. All-Projects
// still sees everything.
func TestFetchGraphArtifactClosureScopingLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())

	addArtifact := func(locator, kind, label string) string {
		t.Helper()
		id := ArtifactID(locator)
		if _, err := captureStdoutErr(t, func() error {
			return CmdArtifactAdd([]string{"--kind", kind, "--locator", locator, "--label", label})
		}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	link := func(subject, pred, object string) {
		t.Helper()
		if _, err := ApplyLink(c, subject, pred, object, "tester"); err != nil {
			t.Fatal(err)
		}
	}

	// Project one: the referenced instance and its object closure.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "AWS One"}); err != nil {
		t.Fatal(err)
	}
	account := addArtifact("arn:aws:organizations::123456789012:account/o-abc/111111111111", "aws:account", "prod account")
	ami := addArtifact("arn:aws:ec2:us-east-1:123456789012:image/ami-0abc", "aws:ec2:image", "base ami")
	policy := addArtifact("arn:aws:iam::123456789012:policy/ReadOnly", "aws:iam:policy", "read only")
	role := addArtifact("arn:aws:iam::123456789012:role/app", "aws:iam:role", "app role")
	instance := addArtifact("arn:aws:ec2:us-east-1:123456789012:instance/i-0abc", "aws:ec2:instance", "web")
	bucket := addArtifact("arn:aws:s3:::aws-one-bucket", "aws:s3:bucket", "bucket")

	link(instance, "references", ami)
	link(instance, "references", role)
	link(instance, "part_of", account)
	link(role, "references", policy)
	link(role, "part_of", account)

	if err := CmdLog([]string{"--kind", "implement", "--summary", "aws one work",
		"--references", instance}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"aws one lesson", "--seed"}); err != nil {
		t.Fatal(err)
	}
	knowledgeID := SeedKnowledgeID("aws one lesson", []string{})
	link(knowledgeID, "references", bucket)
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}

	// Project two: a separate object graph, linked to its own activity.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "AWS Two"}); err != nil {
		t.Fatal(err)
	}
	otherAccount := addArtifact("arn:aws:organizations::999999999999:account/o-xyz/222222222222", "aws:account", "other account")
	otherPolicy := addArtifact("arn:aws:iam::999999999999:policy/Admin", "aws:iam:policy", "other policy")
	otherInstance := addArtifact("arn:aws:ec2:us-east-1:999999999999:instance/i-other", "aws:ec2:instance", "other")
	link(otherInstance, "references", otherPolicy)
	link(otherInstance, "part_of", otherAccount)
	if err := CmdLog([]string{"--kind", "fix", "--summary", "aws two work",
		"--references", otherInstance}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"end"}); err != nil {
		t.Fatal(err)
	}

	ids := func(g GraphJSON) map[string]bool {
		m := map[string]bool{}
		for _, n := range g.Nodes {
			m[n.ID] = true
		}
		return m
	}
	hasLink := func(g GraphJSON, source, rel, target string) bool {
		for _, l := range g.Links {
			if l.Source == source && l.Rel == rel && l.Target == target {
				return true
			}
		}
		return false
	}

	g, err := FetchGraph(c, GraphOptions{ProjectID: "Project/aws-one"})
	if err != nil {
		t.Fatal(err)
	}
	p1 := ids(g)
	for _, id := range []string{
		"Project/aws-one", instance, ami, role, policy, account, bucket, knowledgeID,
	} {
		if !p1[id] {
			t.Fatalf("project AWS One missing %s: %v", id, p1)
		}
	}
	for _, id := range []string{"Project/aws-two", otherInstance, otherPolicy, otherAccount} {
		if p1[id] {
			t.Fatalf("project AWS One leaked %s: %v", id, p1)
		}
	}
	// The graph renders the new edges: Activity/Knowledge.references and
	// Artifact.references/part_of.
	activityID := ""
	for _, n := range g.Nodes {
		if n.Type == "Activity" {
			activityID = n.ID
		}
	}
	if activityID == "" {
		t.Fatal("project AWS One must include the referencing activity")
	}
	for _, want := range []struct{ source, rel, target string }{
		{activityID, "references", instance},
		{knowledgeID, "references", bucket},
		{instance, "references", ami},
		{instance, "references", role},
		{instance, "part_of", account},
		{role, "references", policy},
	} {
		if !hasLink(g, want.source, want.rel, want.target) {
			t.Fatalf("missing link %s --%s--> %s: %v", want.source, want.rel, want.target, g.Links)
		}
	}

	// All-Projects: unchanged — both object graphs are present.
	g, err = FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	all := ids(g)
	for _, id := range []string{
		"Project/aws-one", "Project/aws-two",
		instance, ami, role, policy, account, bucket,
		otherInstance, otherPolicy, otherAccount,
	} {
		if !all[id] {
			t.Fatalf("All Projects graph missing %s: %v", id, all)
		}
	}
	// Days semantics are unchanged: a recent window keeps the closure.
	g, err = FetchGraph(c, GraphOptions{ProjectID: "Project/aws-one", Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	recent := ids(g)
	for _, id := range []string{instance, ami, role, policy, account, bucket} {
		if !recent[id] {
			t.Fatalf("days-windowed project graph missing %s: %v", id, recent)
		}
	}
}

// TestBuildGraphArtifactLabelFallbackAndKind pins the migration-007 graph
// presentation: Artifact.label wins over locator for the node label (both
// truncated), and `kind` is projected only when the artifact carries one
// (omitempty keeps kind-less node shapes byte-identical).
func TestBuildGraphArtifactLabelFallbackAndKind(t *testing.T) {
	longLabel := strings.Repeat("x", 60)
	artifacts := []Artifact{
		parseArtifact(map[string]any{"@id": "Artifact/labeled",
			"locator": "arn:aws:ec2:us-east-1:123:instance/i-1",
			"label":   "web-2", "kind": "aws:ec2:instance"}),
		parseArtifact(map[string]any{"@id": "Artifact/fallback",
			"locator": "s3://bucket/x", "kind": "aws:s3:bucket"}),
		parseArtifact(map[string]any{"@id": "Artifact/plain", "locator": "plain.txt"}),
		parseArtifact(map[string]any{"@id": "Artifact/long",
			"locator": "loc", "label": longLabel}),
	}
	g := BuildGraph(nil, nil, nil, nil, nil, nil, artifacts, nil, nil)
	nodes := map[string]Node{}
	for _, n := range g.Nodes {
		nodes[n.ID] = n
	}
	if n := nodes["Artifact/labeled"]; n.Label != "web-2" || n.Kind != "aws:ec2:instance" {
		t.Fatalf("labeled artifact node = %+v, want label=web-2 kind=aws:ec2:instance", n)
	}
	if n := nodes["Artifact/fallback"]; n.Label != "s3://bucket/x" || n.Kind != "aws:s3:bucket" {
		t.Fatalf("label-less artifact must fall back to locator: %+v", n)
	}
	if n := nodes["Artifact/plain"]; n.Label != "plain.txt" || n.Kind != "" {
		t.Fatalf("plain artifact node = %+v, want locator label and no kind", n)
	}
	// omitempty: the kind-less node's JSON must not carry the field.
	raw, err := json.Marshal(nodes["Artifact/plain"])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), `"kind"`) {
		t.Fatalf("kind-less artifact must omit kind from the wire shape: %s", raw)
	}
	if n := nodes["Artifact/long"]; n.Label != truncate(longLabel, 44) {
		t.Fatalf("label must stay truncated to 44 runes: %q", n.Label)
	}
}
