package internal

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// graph008Node returns the node with id, or nil.
func graph008Node(g GraphJSON, id string) *Node {
	for i := range g.Nodes {
		if g.Nodes[i].ID == id {
			return &g.Nodes[i]
		}
	}
	return nil
}

func graph008HasLink(g GraphJSON, source, rel, target string) bool {
	for _, l := range g.Links {
		if l.Source == source && l.Rel == rel && l.Target == target {
			return true
		}
	}
	return false
}

func graph008NodeIDs(g GraphJSON) map[string]bool {
	ids := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		ids[n.ID] = true
	}
	return ids
}

// TestBuildGraph008Payloads pins the additive node payloads and structural
// edges: Provider label/name + optional endpoint/kind, Model label/name +
// materialized provider, ModelUsage label/model/session/at with optional
// activity/reasoning_level (telemetry excluded), AgentHarness label/name and
// Actor.instance_of. ModelUsage has NO provider edge.
func TestBuildGraph008Payloads(t *testing.T) {
	actors := []Actor{
		parseActor(map[string]any{"@id": "Actor/jamie", "name": "jamie", "actor_type": "human"}),
		parseActor(map[string]any{"@id": "Actor/jamie/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/jamie", "instance_of": "AgentHarness/hermes"}),
	}
	sessions := []Session{parseSession(map[string]any{
		"@id": "Session/s1", "actor": "Actor/jamie/hermes", "project": "Project/p1",
		"started_at": "2026-12-01T09:00:00Z",
	})}
	activities := []Activity{parseActivity(map[string]any{
		"@id": "Activity/a1", "kind": "fix", "summary": "work", "at": "2026-12-01T10:00:00Z",
		"session": "Session/s1",
	})}
	providers := []Provider{
		parseProvider(map[string]any{"@id": "Provider/openai", "name": "OpenAI",
			"endpoint": "https://api.openai.com/v1", "kind": "openai"}),
		parseProvider(map[string]any{"@id": "Provider/azure", "name": "Azure"}),
		parseProvider(map[string]any{"@id": "Provider/unlinked", "name": "Unlinked"}),
	}
	models := []Model{
		parseModel(map[string]any{"@id": "Model/openai/gpt-4", "name": "gpt-4", "provider": "Provider/openai"}),
		// The same model name under a second provider is a distinct node
		// with its own Provider edge.
		parseModel(map[string]any{"@id": "Model/azure/gpt-4", "name": "gpt-4", "provider": "Provider/azure"}),
		parseModel(map[string]any{"@id": "Model/unlinked/m", "name": "m", "provider": "Provider/unlinked"}),
	}
	usages := []ModelUsage{
		parseModelUsage(map[string]any{"@id": "ModelUsage/u1", "model": "Model/openai/gpt-4",
			"session": "Session/s1", "at": "2026-12-01T09:00:00Z", "reasoning_level": "high",
			"telemetry": map[string]any{"tokens": 12}}),
		parseModelUsage(map[string]any{"@id": "ModelUsage/u2", "model": "Model/openai/gpt-4",
			"session": "Session/s1", "activity": "Activity/a1", "at": "2026-12-01T10:00:00Z"}),
	}
	harnesses := []AgentHarness{
		parseAgentHarness(map[string]any{"@id": "AgentHarness/hermes", "name": "hermes"}),
		parseAgentHarness(map[string]any{"@id": "AgentHarness/unlinked", "name": "unlinked"}),
	}

	g := BuildGraph(actors, nil, sessions, activities, nil, nil, nil, nil, nil,
		GraphExtra{Providers: providers, Models: models, ModelUsages: usages, AgentHarnesses: harnesses})

	provider := graph008Node(g, "Provider/openai")
	if provider == nil || provider.Type != "Provider" || provider.Label != "OpenAI" ||
		provider.Endpoint != "https://api.openai.com/v1" || provider.Kind != "openai" {
		t.Fatalf("provider payload wrong: %+v", provider)
	}
	model := graph008Node(g, "Model/openai/gpt-4")
	if model == nil || model.Type != "Model" || model.Label != "gpt-4" || model.Provider != "Provider/openai" {
		t.Fatalf("model payload wrong: %+v", model)
	}
	azureModel := graph008Node(g, "Model/azure/gpt-4")
	if azureModel == nil || azureModel.Label != "gpt-4" || azureModel.Provider != "Provider/azure" {
		t.Fatalf("same model name under a second provider must be a distinct node: %+v", azureModel)
	}
	u1 := graph008Node(g, "ModelUsage/u1")
	if u1 == nil || u1.Type != "ModelUsage" || u1.Label != "gpt-4" ||
		u1.Model != "Model/openai/gpt-4" || u1.Session != "Session/s1" ||
		u1.At != "2026-12-01T09:00:00Z" || u1.ReasoningLevel != "high" || u1.Activity != "" {
		t.Fatalf("session-level usage payload wrong: %+v", u1)
	}
	u2 := graph008Node(g, "ModelUsage/u2")
	if u2 == nil || u2.Activity != "Activity/a1" {
		t.Fatalf("activity-linked usage payload wrong: %+v", u2)
	}
	harness := graph008Node(g, "AgentHarness/hermes")
	if harness == nil || harness.Type != "AgentHarness" || harness.Label != "hermes" {
		t.Fatalf("harness payload wrong: %+v", harness)
	}
	agent := graph008Node(g, "Actor/jamie/hermes")
	if agent == nil || agent.InstanceOf != "AgentHarness/hermes" {
		t.Fatalf("actor instance_of payload wrong: %+v", agent)
	}
	// All-Projects includes unlinked globals.
	for _, id := range []string{"Provider/unlinked", "Model/unlinked/m", "AgentHarness/unlinked"} {
		if graph008Node(g, id) == nil {
			t.Fatalf("all-projects must include unlinked global %s: %v", id, graph008NodeIDs(g))
		}
	}

	// Structural edges, with ModelUsage having no provider edge.
	for _, want := range [][3]string{
		{"Model/openai/gpt-4", "provider", "Provider/openai"},
		{"Model/azure/gpt-4", "provider", "Provider/azure"},
		{"ModelUsage/u1", "model", "Model/openai/gpt-4"},
		{"ModelUsage/u1", "session", "Session/s1"},
		{"ModelUsage/u2", "activity", "Activity/a1"},
		{"Actor/jamie/hermes", "instance_of", "AgentHarness/hermes"},
	} {
		if !graph008HasLink(g, want[0], want[1], want[2]) {
			t.Fatalf("missing link %s|%s|%s in %+v", want[0], want[1], want[2], g.Links)
		}
	}
	for _, l := range g.Links {
		if l.Source == "ModelUsage/u1" && l.Rel == "provider" {
			t.Fatalf("ModelUsage must not have a provider edge: %+v", l)
		}
		if l.Rel == "model" && (strings.HasPrefix(l.Source, "Session/") || strings.HasPrefix(l.Source, "Activity/")) {
			t.Fatalf("no direct Session/Activity -> Model edge allowed: %+v", l)
		}
	}
	// Telemetry is never projected into /graph.
	encoded, err := json.Marshal(g)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "telemetry") {
		t.Fatalf("telemetry must stay out of the graph payload: %s", encoded)
	}
	assertGraphLinkEndpointsPresent(t, g)
}

// TestBuildGraph008ModelUsageLabelFallback covers the model-name fallback to
// the model id when the Model document is not in the payload.
func TestBuildGraph008ModelUsageLabelFallback(t *testing.T) {
	sessions := []Session{parseSession(map[string]any{
		"@id": "Session/s1", "actor": "Actor/hermes", "project": "Project/p1",
	})}
	usages := []ModelUsage{parseModelUsage(map[string]any{
		"@id": "ModelUsage/u1", "model": "Model/missing/m", "session": "Session/s1",
		"at": "2026-12-01T09:00:00Z",
	})}
	g := BuildGraph(nil, nil, sessions, nil, nil, nil, nil, nil, nil,
		GraphExtra{ModelUsages: usages})
	u := graph008Node(g, "ModelUsage/u1")
	if u == nil || u.Label != "Model/missing/m" {
		t.Fatalf("usage label must fall back to the model id: %+v", u)
	}
	// The model edge is suppressed by the endpoint invariant, not dangled.
	assertGraphLinkEndpointsPresent(t, g)
}

// TestBuildGraph008ProjectScope pins link-scoped projection: only
// ModelUsage->Model->Provider closure nodes and harnesses reached by an
// in-scope Actor.instance_of survive; unlinked globals are excluded.
func TestBuildGraph008ProjectScope(t *testing.T) {
	actors := []Actor{
		parseActor(map[string]any{"@id": "Actor/jamie", "name": "jamie", "actor_type": "human"}),
		parseActor(map[string]any{"@id": "Actor/jamie/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/jamie", "instance_of": "AgentHarness/hermes"}),
	}
	sessions := []Session{parseSession(map[string]any{
		"@id": "Session/s1", "actor": "Actor/jamie/hermes", "project": "Project/p1",
	})}
	providers := []Provider{
		parseProvider(map[string]any{"@id": "Provider/used", "name": "Used"}),
		parseProvider(map[string]any{"@id": "Provider/unlinked", "name": "Unlinked"}),
	}
	models := []Model{
		parseModel(map[string]any{"@id": "Model/used/m", "name": "m", "provider": "Provider/used"}),
		parseModel(map[string]any{"@id": "Model/unlinked/m", "name": "m", "provider": "Provider/unlinked"}),
	}
	usages := []ModelUsage{parseModelUsage(map[string]any{
		"@id": "ModelUsage/u1", "model": "Model/used/m", "session": "Session/s1",
		"at": "2026-12-01T09:00:00Z",
	})}
	harnesses := []AgentHarness{
		parseAgentHarness(map[string]any{"@id": "AgentHarness/hermes", "name": "hermes"}),
		parseAgentHarness(map[string]any{"@id": "AgentHarness/unlinked", "name": "unlinked"}),
	}

	g := BuildGraph(actors, nil, sessions, nil, nil, nil, nil, nil, nil,
		GraphExtra{Providers: providers, Models: models, ModelUsages: usages,
			AgentHarnesses: harnesses, ProjectScoped: true})

	for _, id := range []string{"Provider/used", "Model/used/m", "ModelUsage/u1", "AgentHarness/hermes"} {
		if graph008Node(g, id) == nil {
			t.Fatalf("project scope missing reached node %s: %v", id, graph008NodeIDs(g))
		}
	}
	for _, id := range []string{"Provider/unlinked", "Model/unlinked/m", "AgentHarness/unlinked"} {
		if graph008Node(g, id) != nil {
			t.Fatalf("project scope leaked unlinked global %s: %v", id, graph008NodeIDs(g))
		}
	}
	assertGraphLinkEndpointsPresent(t, g)
}

// TestBuildGraph008UsageNodeSetRule pins the per-read ModelUsage rule:
// session-level usage follows session presence; activity-linked usage
// follows activity presence; ModelUsage.at itself is not consulted.
func TestBuildGraph008UsageNodeSetRule(t *testing.T) {
	sessions := []Session{parseSession(map[string]any{
		"@id": "Session/s1", "actor": "Actor/hermes", "project": "Project/p1",
	})}
	activities := []Activity{parseActivity(map[string]any{
		"@id": "Activity/in", "kind": "fix", "summary": "in", "at": "2026-12-01T10:00:00Z",
		"session": "Session/s1",
	})}
	usages := []ModelUsage{
		parseModelUsage(map[string]any{"@id": "ModelUsage/session", "model": "Model/m",
			"session": "Session/s1", "at": "2020-01-01T00:00:00Z"}),
		parseModelUsage(map[string]any{"@id": "ModelUsage/in", "model": "Model/m",
			"session": "Session/s1", "activity": "Activity/in", "at": "2020-01-01T00:00:00Z"}),
		parseModelUsage(map[string]any{"@id": "ModelUsage/out", "model": "Model/m",
			"session": "Session/s1", "activity": "Activity/out", "at": "2026-12-01T10:00:00Z"}),
	}
	models := []Model{parseModel(map[string]any{"@id": "Model/m", "name": "m", "provider": "Provider/p"})}
	providers := []Provider{parseProvider(map[string]any{"@id": "Provider/p", "name": "p"})}

	g := BuildGraph(nil, nil, sessions, activities, nil, nil, nil, nil, nil,
		GraphExtra{Providers: providers, Models: models, ModelUsages: usages, ProjectScoped: true})
	if graph008Node(g, "ModelUsage/session") == nil {
		t.Fatal("session-level usage must follow session presence")
	}
	if graph008Node(g, "ModelUsage/in") == nil {
		t.Fatal("activity-linked usage must follow activity presence")
	}
	if graph008Node(g, "ModelUsage/out") != nil {
		t.Fatal("activity-linked usage must disappear when its activity is out of the payload")
	}
	// The out-of-payload activity's usage must not leave a dangling edge.
	if graph008HasLink(g, "ModelUsage/out", "activity", "Activity/out") {
		t.Fatal("out-of-scope usage activity edge must not be emitted")
	}
	assertGraphLinkEndpointsPresent(t, g)
}

// TestFetchGraph008SharedNodesScopingLive exercises the live query: two
// projects share Provider/Model/AgentHarness, All-Projects also discovers
// unlinked globals, and each project sees only what its own usages/actors
// reach — never the other project's actors, sessions, activities or usages.
func TestFetchGraph008SharedNodesScopingLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	old := "2020-01-01T00:00:00Z"
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "alice", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/alice/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/alice", "instance_of": "AgentHarness/hermes"},
		{"@type": "Actor", "@id": "Actor/bob", "name": "bob", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/bob/claude", "name": "claude", "actor_type": "agent",
			"operated_by": "Actor/bob", "instance_of": "AgentHarness/hermes"},
		{"@type": "Actor", "@id": "Actor/carol", "name": "carol", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/carol/helper", "name": "helper", "actor_type": "agent",
			"operated_by": "Actor/carol", "instance_of": "AgentHarness/helper"},
		{"@type": "Project", "@id": "Project/alpha", "name": "alpha"},
		{"@type": "Project", "@id": "Project/beta", "name": "beta"},
		{"@type": "Session", "@id": "Session/alpha-s", "actor": "Actor/alice/hermes",
			"project": "Project/alpha", "started_at": old},
		{"@type": "Session", "@id": "Session/beta-s", "actor": "Actor/bob/claude",
			"project": "Project/beta", "started_at": old},
		{"@type": "Activity", "@id": "Activity/alpha-a", "kind": "fix", "summary": "alpha work",
			"at": old, "session": "Session/alpha-s",
			"actors": []any{"Actor/alice/hermes", "Actor/carol/helper"}},
		{"@type": "Activity", "@id": "Activity/beta-a", "kind": "fix", "summary": "beta work",
			"at": old, "session": "Session/beta-s", "actors": []any{"Actor/bob/claude"}},
		{"@type": "Provider", "@id": "Provider/shared", "name": "Shared",
			"endpoint": "https://shared.example/v1", "kind": "shared"},
		{"@type": "Provider", "@id": "Provider/unlinked", "name": "Unlinked"},
		{"@type": "Model", "@id": "Model/shared/m", "name": "m", "provider": "Provider/shared"},
		{"@type": "Model", "@id": "Model/unlinked/m", "name": "m", "provider": "Provider/unlinked"},
		{"@type": "AgentHarness", "@id": "AgentHarness/hermes", "name": "hermes"},
		{"@type": "AgentHarness", "@id": "AgentHarness/helper", "name": "helper"},
		{"@type": "AgentHarness", "@id": "AgentHarness/unlinked", "name": "unlinked"},
		{"@type": "ModelUsage", "@id": "ModelUsage/alpha-u", "model": "Model/shared/m",
			"session": "Session/alpha-s", "at": old, "reasoning_level": "high"},
		{"@type": "ModelUsage", "@id": "ModelUsage/beta-u", "model": "Model/shared/m",
			"session": "Session/beta-s", "at": old},
	}
	if _, err := c.Post(docs, "tester", "seed graph 008 shared scoping", false); err != nil {
		t.Fatal(err)
	}

	all, err := FetchGraph(c, GraphOptions{})
	if err != nil {
		t.Fatal(err)
	}
	allIDs := graph008NodeIDs(all)
	for _, id := range []string{
		"Provider/shared", "Provider/unlinked", "Model/shared/m", "Model/unlinked/m",
		"ModelUsage/alpha-u", "ModelUsage/beta-u",
		"AgentHarness/hermes", "AgentHarness/helper", "AgentHarness/unlinked",
	} {
		if !allIDs[id] {
			t.Fatalf("all-projects missing %s: %v", id, allIDs)
		}
	}
	for _, want := range [][3]string{
		{"Model/shared/m", "provider", "Provider/shared"},
		{"ModelUsage/alpha-u", "model", "Model/shared/m"},
		{"ModelUsage/alpha-u", "session", "Session/alpha-s"},
		{"Actor/alice/hermes", "instance_of", "AgentHarness/hermes"},
		{"Actor/bob/claude", "instance_of", "AgentHarness/hermes"},
		{"Actor/carol/helper", "instance_of", "AgentHarness/helper"},
	} {
		if !graph008HasLink(all, want[0], want[1], want[2]) {
			t.Fatalf("all-projects missing link %v: %+v", want, all.Links)
		}
	}
	for _, l := range all.Links {
		if l.Rel == "model" && (strings.HasPrefix(l.Source, "Session/") || strings.HasPrefix(l.Source, "Activity/")) {
			t.Fatalf("no direct Session/Activity -> Model edge allowed: %+v", l)
		}
		if strings.HasPrefix(l.Source, "ModelUsage/") && l.Rel == "provider" {
			t.Fatalf("ModelUsage must not have a provider edge: %+v", l)
		}
	}
	assertGraphLinkEndpointsPresent(t, all)

	alpha, err := FetchGraph(c, GraphOptions{ProjectID: "Project/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	alphaIDs := graph008NodeIDs(alpha)
	for _, id := range []string{
		"Project/alpha", "Session/alpha-s", "Activity/alpha-a",
		"Actor/alice", "Actor/alice/hermes", "Actor/carol", "Actor/carol/helper",
		"Provider/shared", "Model/shared/m", "ModelUsage/alpha-u",
		"AgentHarness/hermes", "AgentHarness/helper",
	} {
		if !alphaIDs[id] {
			t.Fatalf("project alpha missing reached node %s: %v", id, alphaIDs)
		}
	}
	for _, id := range []string{
		"Project/beta", "Session/beta-s", "Activity/beta-a", "Actor/bob", "Actor/bob/claude",
		"ModelUsage/beta-u", "Provider/unlinked", "Model/unlinked/m",
		"AgentHarness/unlinked",
	} {
		if alphaIDs[id] {
			t.Fatalf("project alpha leaked %s: %v", id, alphaIDs)
		}
	}
	// The activity actor is in scope even though it is not the session
	// primary; its harness rides along through instance_of.
	if !graph008HasLink(alpha, "Activity/alpha-a", "actors", "Actor/carol/helper") {
		t.Fatalf("activity deviation edge to in-scope actor missing: %+v", alpha.Links)
	}
	if !graph008HasLink(alpha, "Actor/carol/helper", "instance_of", "AgentHarness/helper") {
		t.Fatalf("activity actor's harness must be in scope: %+v", alpha.Links)
	}
	assertGraphLinkEndpointsPresent(t, alpha)

	beta, err := FetchGraph(c, GraphOptions{ProjectID: "Project/beta"})
	if err != nil {
		t.Fatal(err)
	}
	betaIDs := graph008NodeIDs(beta)
	for _, id := range []string{
		"Project/beta", "Session/beta-s", "Activity/beta-a",
		"Actor/bob", "Actor/bob/claude",
		"Provider/shared", "Model/shared/m", "ModelUsage/beta-u", "AgentHarness/hermes",
	} {
		if !betaIDs[id] {
			t.Fatalf("project beta missing reached node %s: %v", id, betaIDs)
		}
	}
	for _, id := range []string{
		"Project/alpha", "Session/alpha-s", "Activity/alpha-a", "Actor/alice", "Actor/alice/hermes",
		"Actor/carol", "Actor/carol/helper",
		"ModelUsage/alpha-u", "Provider/unlinked", "Model/unlinked/m",
		"AgentHarness/helper", "AgentHarness/unlinked",
	} {
		if betaIDs[id] {
			t.Fatalf("project beta leaked %s: %v", id, betaIDs)
		}
	}
	assertGraphLinkEndpointsPresent(t, beta)
}

// TestFetchGraph008UsageWindowSemanticsLive pins the window rules: a
// session-level usage follows its session (always in scope, ModelUsage.at
// not windowed); an activity-linked usage follows its activity, so it
// disappears when that activity is outside the days window even if its own
// at is recent; days=0 is the authoritative all-time project read.
func TestFetchGraph008UsageWindowSemanticsLive(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	old := "2020-01-01T00:00:00Z"
	recent := time.Now().UTC().Format(time.RFC3339)
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "alice", "actor_type": "human"},
		{"@type": "Project", "@id": "Project/alpha", "name": "alpha"},
		{"@type": "Session", "@id": "Session/alpha-s", "actor": "Actor/alice",
			"project": "Project/alpha", "started_at": old},
		{"@type": "Activity", "@id": "Activity/old", "kind": "fix", "summary": "old work",
			"at": old, "session": "Session/alpha-s"},
		{"@type": "Activity", "@id": "Activity/new", "kind": "fix", "summary": "new work",
			"at": recent, "session": "Session/alpha-s"},
		{"@type": "Provider", "@id": "Provider/session-p", "name": "session-p"},
		{"@type": "Provider", "@id": "Provider/old-p", "name": "old-p"},
		{"@type": "Provider", "@id": "Provider/new-p", "name": "new-p"},
		{"@type": "Model", "@id": "Model/session-m", "name": "session-m", "provider": "Provider/session-p"},
		{"@type": "Model", "@id": "Model/old-m", "name": "old-m", "provider": "Provider/old-p"},
		{"@type": "Model", "@id": "Model/new-m", "name": "new-m", "provider": "Provider/new-p"},
		// Session-level usage: old ModelUsage.at must NOT be windowed.
		{"@type": "ModelUsage", "@id": "ModelUsage/session-u", "model": "Model/session-m",
			"session": "Session/alpha-s", "at": old, "reasoning_level": "low"},
		// Activity-linked usage with a RECENT ModelUsage.at but an old activity:
		// it must disappear with the activity.
		{"@type": "ModelUsage", "@id": "ModelUsage/old-u", "model": "Model/old-m",
			"session": "Session/alpha-s", "activity": "Activity/old", "at": recent},
		// Activity-linked usage with an OLD ModelUsage.at but a recent activity:
		// it must stay because ModelUsage.at is not windowed.
		{"@type": "ModelUsage", "@id": "ModelUsage/new-u", "model": "Model/new-m",
			"session": "Session/alpha-s", "activity": "Activity/new", "at": old},
	}
	if _, err := c.Post(docs, "tester", "seed graph 008 window semantics", false); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		opts GraphOptions
	}{
		{"all-projects", GraphOptions{Days: 7}},
		{"project", GraphOptions{Days: 7, ProjectID: "Project/alpha"}},
	} {
		g, err := FetchGraph(c, tc.opts)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		ids := graph008NodeIDs(g)
		for _, id := range []string{"Session/alpha-s", "Activity/new", "ModelUsage/session-u", "ModelUsage/new-u",
			"Model/session-m", "Model/new-m", "Provider/session-p", "Provider/new-p"} {
			if !ids[id] {
				t.Fatalf("%s windowed graph missing %s: %v", tc.name, id, ids)
			}
		}
		// The old activity and its activity-linked usage disappear in
		// both scopes. All-Projects still carries the global Model and
		// Provider (unlinked globals are always discoverable there), while
		// project scope drops them because no in-scope usage reaches them.
		if ids["Activity/old"] || ids["ModelUsage/old-u"] {
			t.Fatalf("%s windowed graph leaked out-of-window activity/usage: %v", tc.name, ids)
		}
		if tc.opts.ProjectID != "" && (ids["Model/old-m"] || ids["Provider/old-p"]) {
			t.Fatalf("%s windowed project graph leaked unreachable model/provider: %v", tc.name, ids)
		}
		if graph008HasLink(g, "ModelUsage/old-u", "activity", "Activity/old") {
			t.Fatalf("%s: out-of-window activity usage edge must be absent", tc.name)
		}
		assertGraphLinkEndpointsPresent(t, g)
	}

	// days=0 is authoritative all-time for project scope: every usage,
	// including activity-linked ones, and their model/provider closure.
	allTime, err := FetchGraph(c, GraphOptions{ProjectID: "Project/alpha"})
	if err != nil {
		t.Fatal(err)
	}
	allIDs := graph008NodeIDs(allTime)
	for _, id := range []string{
		"Activity/old", "Activity/new",
		"ModelUsage/session-u", "ModelUsage/old-u", "ModelUsage/new-u",
		"Model/session-m", "Model/old-m", "Model/new-m",
		"Provider/session-p", "Provider/old-p", "Provider/new-p",
	} {
		if !allIDs[id] {
			t.Fatalf("days=0 project graph missing %s: %v", id, allIDs)
		}
	}
	assertGraphLinkEndpointsPresent(t, allTime)
}
