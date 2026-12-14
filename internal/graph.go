package internal

import (
	"encoding/json"
	"flag"
	"os"
	"sort"
)

type Node struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Label string `json:"label"`
	// Kind is the namespaced type discriminator projected for Artifact
	// nodes (migration 007) and the optional provider kind (migration
	// 008). omitempty keeps every other node shape byte-identical.
	Kind string `json:"kind,omitempty"`
	// Identities materialize on Actor nodes only (migration 006): the
	// handles with their contexts — the identity display the client
	// inspector renders. nil on every other node and on identity-less
	// actors (omitempty).
	Identities []NodeIdentity `json:"identities,omitempty"`
	// OperatedBy (migration 006) is the tenancy edge — the human actor
	// whose context this agent runs in. Also rendered as an operated_by
	// link; "" omits the field.
	OperatedBy string `json:"operated_by,omitempty"`
	// InstanceOf (migration 008) is the AgentHarness this agent actor runs.
	// Also rendered as an instance_of link; "" omits the field.
	InstanceOf string `json:"instance_of,omitempty"`
	// Endpoint (migration 008) is the Provider's optional non-secret
	// endpoint metadata; "" omits the field.
	Endpoint string `json:"endpoint,omitempty"`
	// Provider (migration 008) is the materialized provider id on a Model
	// node; "" omits the field.
	Provider string `json:"provider,omitempty"`
	// Model, Session, At, Activity and ReasoningLevel (migration 008) are
	// the ModelUsage payload: model/session/at are required, activity and
	// reasoning_level optional. Telemetry is deliberately NOT projected.
	Model          string `json:"model,omitempty"`
	Session        string `json:"session,omitempty"`
	At             string `json:"at,omitempty"`
	Activity       string `json:"activity,omitempty"`
	ReasoningLevel string `json:"reasoning_level,omitempty"`
}

// GraphExtra carries the migration-008 typed documents into BuildGraph.
// Provider/Model/ModelUsage/AgentHarness are additive node kinds; keeping
// them in one typed struct preserves the existing BuildGraph signature via
// a variadic parameter (no raw map handling). ProjectScoped selects the
// link-scoped projection used by /graph?project=...: Provider/Model are
// reached only through in-scope ModelUsage records and AgentHarness only
// through in-scope Actor.instance_of; unlinked globals are excluded.
type GraphExtra struct {
	Providers      []Provider
	Models         []Model
	ModelUsages    []ModelUsage
	AgentHarnesses []AgentHarness
	ProjectScoped  bool
}

// NodeIdentity is one materialized identity handle on an Actor node
// (spec §3.2): the handle + the development context it belongs to.
type NodeIdentity struct {
	Handle  string `json:"handle"`
	Context string `json:"context,omitempty"`
}

type Link struct {
	Source string `json:"source"`
	Target string `json:"target"`
	Rel    string `json:"rel"`
}

// GraphJSON is the node-link wire DTO (Desktop API /graph, spec §3.2).
type GraphJSON struct {
	Nodes []Node `json:"nodes"`
	Links []Link `json:"links"`
}

// BuildGraph flattens the typed documents into node-link JSON.
// Edge direction = triple direction: (subject, predicate, object) → source→target.
// Activity→actor edges render ONLY on deviation from the session primary
// (Task 18g): every activity carries actors=[primary] by default, so
// rendering all of them would add an uninformative edge to nearly every
// node; the deviation edge is the signal. identityEntries (migration 006)
// materialize onto Actor nodes (unreferenced entry ids are skipped); the
// operated_by tenancy edge renders as the 16th link predicate.
func BuildGraph(actors []Actor, projects []Project, sessions []Session, activities []Activity,
	knowledge []Knowledge, concepts []Concept, artifacts []Artifact, repositories []Repository,
	identityEntries []IdentityEntry, extras ...GraphExtra) GraphJSON {
	// Merge the variadic typed extras. ProjectScoped is sticky: any caller
	// asking for the link-scoped projection gets it.
	var extra GraphExtra
	for _, e := range extras {
		extra.Providers = append(extra.Providers, e.Providers...)
		extra.Models = append(extra.Models, e.Models...)
		extra.ModelUsages = append(extra.ModelUsages, e.ModelUsages...)
		extra.AgentHarnesses = append(extra.AgentHarnesses, e.AgentHarnesses...)
		extra.ProjectScoped = extra.ProjectScoped || e.ProjectScoped
	}
	g := GraphJSON{Nodes: []Node{}, Links: []Link{}}
	add := func(doc Document, label string) {
		g.Nodes = append(g.Nodes, Node{ID: doc.ID(), Type: doc.Type(), Label: label})
	}
	// entryByID materializes Actor.identities (migration 006): the entries
	// carry handle+context; the actor doc carries only the entry-id refs.
	// Unmaterialized refs are skipped (the buildProjectsList precedent).
	entryByID := map[string]IdentityEntry{}
	for _, e := range identityEntries {
		entryByID[e.ID()] = e
	}
	for _, a := range actors {
		n := Node{ID: a.ID(), Type: a.Type(), Label: a.Name(), OperatedBy: a.OperatedBy(), InstanceOf: a.InstanceOf()}
		for _, eid := range a.Identities() {
			if e, ok := entryByID[eid]; ok {
				n.Identities = append(n.Identities, NodeIdentity{Handle: e.Handle(), Context: e.Context()})
			}
		}
		g.Nodes = append(g.Nodes, n)
	}
	for _, p := range projects {
		add(p, p.Name())
	}
	for _, s := range sessions {
		at := s.StartedAt()
		if len(at) >= 10 {
			at = at[:10]
		}
		add(s, "session "+at)
	}
	for _, a := range activities {
		add(a, a.Kind()+": "+truncate(a.Summary(), 44))
	}
	for _, k := range knowledge {
		add(k, truncate(k.Statement(), 56))
	}
	for _, c := range concepts {
		add(c, c.Label())
	}
	for _, art := range artifacts {
		// Label (migration 007): the human display name when set, else
		// the locator — both truncated to the graph's node-label bound.
		label := art.Label()
		if label == "" {
			label = art.Locator()
		}
		g.Nodes = append(g.Nodes, Node{
			ID: art.ID(), Type: art.Type(), Label: truncate(label, 44), Kind: art.Kind(),
		})
	}
	for _, r := range repositories {
		add(r, r.Name()) // 8th node kind (Task 18e): label = canonical name
	}

	// --- Migration-008 node selection -------------------------------
	// Base node ids are the pre-008 nodes already appended; they decide
	// ModelUsage presence before the new nodes are added.
	baseNodeIDs := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		baseNodeIDs[n.ID] = true
	}
	// modelNameByID resolves the ModelUsage label even when the model node
	// itself is out of scope (label = model name, fallback model id).
	modelNameByID := make(map[string]string, len(extra.Models))
	for _, m := range extra.Models {
		modelNameByID[m.ID()] = m.Name()
	}
	usages := make([]ModelUsage, 0, len(extra.ModelUsages))
	for _, u := range extra.ModelUsages {
		// In every /graph read a usage is present only when its session and
		// optional activity are in the payload. ModelUsage.at is NOT
		// windowed: a session-level usage follows its session, while an
		// activity-linked usage follows its activity (which is day-filtered).
		if !baseNodeIDs[u.SessionID()] {
			continue
		}
		if u.ActivityID() != "" && !baseNodeIDs[u.ActivityID()] {
			continue
		}
		usages = append(usages, u)
	}
	models := extra.Models
	providers := extra.Providers
	harnesses := extra.AgentHarnesses
	if extra.ProjectScoped {
		// Model is reached only through an in-scope usage; its required
		// Provider rides along. Unlinked globals are excluded.
		usedModels := make(map[string]bool, len(usages))
		for _, u := range usages {
			usedModels[u.ModelID()] = true
		}
		scopedModels := make([]Model, 0, len(models))
		for _, m := range models {
			if usedModels[m.ID()] {
				scopedModels = append(scopedModels, m)
			}
		}
		models = scopedModels
		usedProviders := make(map[string]bool, len(models))
		for _, m := range models {
			if m.ProviderID() != "" {
				usedProviders[m.ProviderID()] = true
			}
		}
		scopedProviders := make([]Provider, 0, len(providers))
		for _, p := range providers {
			if usedProviders[p.ID()] {
				scopedProviders = append(scopedProviders, p)
			}
		}
		providers = scopedProviders
		// AgentHarness is reached only through an in-scope actor's
		// instance_of (the actor set already carries the existing actor
		// scope: session actors, activity actors, direct owners).
		usedHarnesses := make(map[string]bool)
		for _, a := range actors {
			if a.InstanceOf() != "" {
				usedHarnesses[a.InstanceOf()] = true
			}
		}
		scopedHarnesses := make([]AgentHarness, 0, len(harnesses))
		for _, h := range harnesses {
			if usedHarnesses[h.ID()] {
				scopedHarnesses = append(scopedHarnesses, h)
			}
		}
		harnesses = scopedHarnesses
	}
	for _, p := range providers {
		g.Nodes = append(g.Nodes, Node{
			ID: p.ID(), Type: p.Type(), Label: p.Name(), Endpoint: p.Endpoint(), Kind: p.Kind(),
		})
	}
	for _, m := range models {
		g.Nodes = append(g.Nodes, Node{
			ID: m.ID(), Type: m.Type(), Label: m.Name(), Provider: m.ProviderID(),
		})
	}
	for _, u := range usages {
		label := modelNameByID[u.ModelID()]
		if label == "" {
			label = u.ModelID()
		}
		g.Nodes = append(g.Nodes, Node{
			ID: u.ID(), Type: u.Type(), Label: label,
			Model: u.ModelID(), Session: u.SessionID(), At: u.At(),
			Activity: u.ActivityID(), ReasoningLevel: u.ReasoningLevel(),
		})
	}
	for _, h := range harnesses {
		g.Nodes = append(g.Nodes, Node{ID: h.ID(), Type: h.Type(), Label: h.Name()})
	}

	link := func(subject, pred, object string) {
		if subject != "" && object != "" {
			g.Links = append(g.Links, Link{Source: subject, Target: object, Rel: pred})
		}
	}
	// 16th link predicate (migration 006): the Actor→Actor tenancy edge —
	// the agent and the human whose context it runs in.
	for _, a := range actors {
		link(a.ID(), "operated_by", a.OperatedBy())
		// 21st link predicate (migration 008): the AgentHarness this agent
		// actor runs. Structural, not curatable via /link.
		link(a.ID(), "instance_of", a.InstanceOf())
	}
	for _, s := range sessions {
		link(s.ID(), "actor", s.ActorID())
		link(s.ID(), "project", s.ProjectID())
		link(s.ID(), "repository", s.RepositoryID())
		// 13th link predicate (spec §3.2 amendment): the optional
		// single-valued Session→Session delegation edge.
		link(s.ID(), "parent", s.ParentID())
	}
	// Session primaries: the deviation filter needs each session's primary
	// actor (Task 18g).
	primary := map[string]string{}
	for _, s := range sessions {
		primary[s.ID()] = s.ActorID()
	}
	for _, a := range activities {
		link(a.ID(), "session", a.SessionID())
		link(a.ID(), "part_of", a.PartOf())
		for _, t := range a.Mentions() {
			link(a.ID(), "mentions", t)
		}
		for _, t := range a.Produced() {
			link(a.ID(), "produced", t)
		}
		for _, t := range a.RelatedTo() {
			link(a.ID(), "related_to", t)
		}
		// references (migration 007): the external-object artifacts this
		// activity is about — the 17th link predicate.
		for _, t := range a.References() {
			link(a.ID(), "references", t)
		}
		// 14th link predicate: activity-level attribution, rendered ONLY on
		// deviation from the session primary.
		for _, t := range a.Actors() {
			if t != primary[a.SessionID()] {
				link(a.ID(), "actors", t)
			}
		}
	}
	for _, k := range knowledge {
		link(k.ID(), "discovered_in", k.DiscoveredIn())
		for _, t := range k.About() {
			link(k.ID(), "about", t)
		}
		// references (migration 007): the external-object artifacts this
		// knowledge is about.
		for _, t := range k.References() {
			link(k.ID(), "references", t)
		}
		link(k.ID(), "supersedes", k.Supersedes())
	}
	// Concept.parent (migration 009): the concept hierarchy edge —
	// single-valued (replace semantics via `aglog link parent`), the
	// predicate shared with Session→Session delegation. Like every
	// BuildGraph link, both endpoints must be in the node set
	// (project scope suppresses out-of-set targets).
	for _, cpt := range concepts {
		link(cpt.ID(), "parent", cpt.ParentID())
	}
	// Exactly three Repository link predicates (Task 18e):
	// Project.repositories, Session.repository, Artifact.repository.
	for _, p := range projects {
		for _, t := range p.Repositories() {
			link(p.ID(), "repositories", t)
		}
		// 15th link predicate (spec §3.2 amendment): the Project↔Project
		// co_mention edge — derived at write time when one write mentions
		// 2+ projects (comention.go), curatable via the link whitelist.
		// Canonical direction: the smaller id is the source.
		for _, t := range p.CoMentions() {
			link(p.ID(), "co_mention", t)
		}
	}
	for _, a := range artifacts {
		link(a.ID(), "repository", a.RepositoryID())
		// Object-graph edges (migration 007): references is a Set;
		// part_of is the single containment edge.
		for _, t := range a.References() {
			link(a.ID(), "references", t)
		}
		link(a.ID(), "part_of", a.PartOf())
	}
	// Migration-008 structural edges. ModelUsage has NO provider edge: its
	// provider is reached only through the referenced Model. The optional
	// activity edge is emitted only when set; the endpoint invariant below
	// suppresses it if the activity is outside the payload.
	for _, m := range models {
		link(m.ID(), "provider", m.ProviderID())
	}
	for _, u := range usages {
		link(u.ID(), "model", u.ModelID())
		link(u.ID(), "session", u.SessionID())
		link(u.ID(), "activity", u.ActivityID())
	}
	// Link-set invariant (spec §3.2): an edge is emitted only when BOTH
	// endpoints are in the node set. The scoped Project is the only Project
	// node in a project graph, so this suppresses its co_mention edges to
	// other projects and cross-project supersedes/parent/part_of/related_to
	// links whose targets fell outside the scope — a dangling edge is never
	// serialized. All Projects passes every document, so every link whose
	// endpoints exist is unchanged.
	nodeIDs := make(map[string]bool, len(g.Nodes))
	for _, n := range g.Nodes {
		nodeIDs[n.ID] = true
	}
	links := make([]Link, 0, len(g.Links))
	for _, l := range g.Links {
		if nodeIDs[l.Source] && nodeIDs[l.Target] {
			links = append(links, l)
		}
	}
	g.Links = links
	return g
}

// GraphOptions filters FetchGraph.
type GraphOptions struct {
	Days      int    // 0 = all time
	ProjectID string // "" = all projects
	Ref       string // "" = head (resolved once for a consistent snapshot); else a commit id pinning the read (M2.12)
}

// FetchGraph collects the document graph as node-link JSON via a main WOQL
// pattern query with the project/days filters pushed down server-side: one
// Or-branch per document type (rdf:type + ReadDocument), the project scope
// expressed as join triples on the session→activity→discovered_in chain,
// and the days window as a Gte over a typed xsd:dateTime cutoff. The main
// read is one round trip replacing the seven Lists + client-side filtering.
// Single data path for `aglog graph` and the Desktop API; the GraphJSON
// contract is unchanged.
//
// Project-scoped artifact and concept reachability are the two pieces that
// cannot live in the main query: a WOQL Path enumerates simple paths, which
// explodes on dense/cyclic object graphs. FetchGraph first resolves both
// closures with constant-round-trip probes (one Artifact-typed seed query +
// one all-artifact-edges query; one Concept-typed seed query + one
// all-concept-parent-edges query, each then a local BFS), and the main
// query filters artifacts and concepts with a Member over those ids.
//
// Project scope is also link-scoped: Session.repository and Activity.actors
// targets (plus their identities) are part of the subgraph, and BuildGraph
// suppresses any link whose endpoint is not in the node set.
//
// Snapshot consistency: when opts.Ref is empty the head commit is resolved
// ONCE here and every query (seed, edges, main) is pinned to that commit, so
// concurrent writes cannot mix commits. A non-empty opts.Ref is used as-is.
func FetchGraph(c *Client, opts GraphOptions) (GraphJSON, error) {
	return fetchGraph(opts, c.HeadCommit, c.woqlBindingsAt)
}

// graphQueryFunc runs one WOQL pattern query at ref ("" = head) and returns
// raw solution bindings. It is the injection seam for snapshot and
// query-count tests.
type graphQueryFunc func(query map[string]any, ref string) ([]map[string]any, error)

// fetchGraph is the testable FetchGraph core: head resolves the snapshot
// commit and query executes every read (seed, edges, main).
func fetchGraph(opts GraphOptions, head func() (string, error), query graphQueryFunc) (GraphJSON, error) {
	cutoff := ""
	if opts.Days > 0 {
		cutoff = timeNowUTCAddDays(-opts.Days)
	}
	// Resolve the head commit once, before any read, and pin the whole
	// multi-query graph snapshot to it. An explicit Ref stays as-is.
	ref := opts.Ref
	if ref == "" {
		resolved, err := head()
		if err != nil {
			return GraphJSON{}, err
		}
		ref = resolved
	}
	var artifactClosure []string
	var conceptParentClosure []string
	if opts.ProjectID != "" {
		var err error
		artifactClosure, err = resolveArtifactClosureWith(query, opts.ProjectID, ref)
		if err != nil {
			return GraphJSON{}, err
		}
		conceptParentClosure, err = resolveConceptParentClosureWith(query, opts.ProjectID, ref)
		if err != nil {
			return GraphJSON{}, err
		}
	}
	bindings, err := query(graphWoqlQuery(opts, cutoff, artifactClosure, conceptParentClosure), ref)
	if err != nil {
		return GraphJSON{}, err
	}
	return buildGraphFromDocs(woqlDocsFromBindings(bindings), opts.ProjectID != ""), nil
}

// buildGraphFromDocs parses the document bindings into typed documents and
// flattens them into the node-link wire shape. Split out of FetchGraph so
// tests can run the same assembly over a legacy/reference query's bindings.
// projectScoped is variadic to keep existing callers compiling; it selects
// the link-scoped migration-008 projection (reached Provider/Model/harness
// nodes only) used by /graph?project=....
func buildGraphFromDocs(docs []map[string]any, projectScoped ...bool) GraphJSON {
	var actors []Actor
	var projects []Project
	var sessions []Session
	var activities []Activity
	var knowledge []Knowledge
	var concepts []Concept
	var artifacts []Artifact
	var repositories []Repository
	var identityEntries []IdentityEntry
	var providers []Provider
	var models []Model
	var modelUsages []ModelUsage
	var agentHarnesses []AgentHarness
	for _, d := range docs {
		switch typeOf(d) {
		case "Actor":
			actors = append(actors, parseActor(d))
		case "Project":
			projects = append(projects, parseProject(d))
		case "Session":
			sessions = append(sessions, parseSession(d))
		case "Activity":
			activities = append(activities, parseActivity(d))
		case "Knowledge":
			knowledge = append(knowledge, parseKnowledge(d))
		case "Concept":
			concepts = append(concepts, parseConcept(d))
		case "Artifact":
			artifacts = append(artifacts, parseArtifact(d))
		case "Repository":
			repositories = append(repositories, parseRepository(d))
		case "IdentityEntry":
			identityEntries = append(identityEntries, parseIdentityEntry(d))
		case "Provider":
			providers = append(providers, parseProvider(d))
		case "Model":
			models = append(models, parseModel(d))
		case "ModelUsage":
			modelUsages = append(modelUsages, parseModelUsage(d))
		case "AgentHarness":
			agentHarnesses = append(agentHarnesses, parseAgentHarness(d))
		}
	}
	scoped := len(projectScoped) > 0 && projectScoped[0]
	return BuildGraph(actors, projects, sessions, activities, knowledge, concepts, artifacts,
		repositories, identityEntries, GraphExtra{
			Providers: providers, Models: models, ModelUsages: modelUsages,
			AgentHarnesses: agentHarnesses, ProjectScoped: scoped,
		})
}

// graphWoqlQuery builds the FetchGraph pattern query. Filter semantics are
// pushed down exactly as the client-side filter chain had them:
//   - project: sessions with project=p; activities whose session has
//     project=p; knowledge discovered in such an activity (a knowledge with
//     no discovered_in is out of scope once a project is set)
//   - days (cutoff non-empty): activities+knowledge with at >= cutoff
//     (Gte, typed xsd:dateTime); sessions, and the untyped nodes, stay
//
// The untyped branches (Concept, Artifact, Repository, Actor,
// IdentityEntry) are NOT unconditional under a project scope — that was the
// leak: every project graph carried the whole database's untyped nodes.
// They are scoped to the project's own linked subgraph:
//   - Concept: the resolved in-scope + ancestor closure (migration 009:
//     seeds via in-scope mentions/about plus every Concept.parent
//     ancestor) as one Member filter; a nil closure (the legacy
//     comparison seam) falls back to the direct relation
//   - Artifact: the resolved object-closure id set (direct seeds plus the
//     unbounded references|part_of reachability), as a Member filter
//   - Repository: the scoped project's repositories rel, an in-scope
//     session's repository rel, and/or an in-scope artifact's repository rel
//   - Actor: in-scope sessions' actor rel plus their operated_by owners,
//     in-scope activities' actors rel plus those actors' operated_by owners
//     (so every Activity.actors / operated_by link resolves)
//   - IdentityEntry: identities of those in-scope actors (Actor.identities)
//   - Project: only the scoped project
//   - ModelUsage: usages of in-scope sessions; BuildGraph then keeps only
//     those whose optional activity is also in the payload (the days window
//     filters Activity nodes; ModelUsage.at itself is never windowed)
//   - Model/Provider: candidates reached from in-scope usages; BuildGraph
//     keeps the ModelUsage→Model→Provider closure of the usages that survive
//   - AgentHarness: instance_of of an in-scope Actor (same actor scope as
//     the Actor branch)
//
// Every link BuildGraph emits has both endpoints in the node set: the
// scoped Project's co_mention edges to other projects and cross-project
// typed links (supersedes/parent/part_of/related_to) whose targets are out
// of scope are suppressed by the BuildGraph link-set invariant.
//
// The scope subqueries reuse the project scope of the typed branches. The
// days window stays exactly where it was — on the Activity/Knowledge
// branches only (spec: days limits Activity/Knowledge nodes) — so untyped
// nodes are not windowed. All Projects (ProjectID == "") leaves every
// branch unconditional, unchanged.
//
// artifactClosure is the resolved id set from resolveArtifactClosure; it is
// ignored for All-Projects. graphWoqlQueryWithArtifactScope is the test seam
// for substituting the legacy path-based scope.
func graphWoqlQuery(opts GraphOptions, cutoff string, artifactClosure, conceptClosure []string) map[string]any {
	return graphWoqlQueryWithArtifactScope(opts, cutoff, func(v, _ string) map[string]any {
		return graphArtifactScope(v, artifactClosure)
	}, conceptClosure)
}

// graphWoqlQueryWithArtifactScope builds the query with an injected artifact
// scope function. Production uses the resolved-closure Member condition;
// tests use it to run the legacy PathPlus scope against the same fixtures and
// prove node-set equivalence.
func graphWoqlQueryWithArtifactScope(opts GraphOptions, cutoff string, artifactScope func(v, projectID string) map[string]any, conceptClosure []string) map[string]any {
	var sessConds, actConds, knConds []map[string]any
	var actorConds, projectConds, conceptConds, artifactConds, repoConds, identityConds []map[string]any
	var providerConds, modelConds, modelUsageConds, harnessConds []map[string]any
	if opts.ProjectID != "" {
		p := opts.ProjectID
		sessConds = append(sessConds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("project"), woqlValueNode(p)))
		actConds = append(actConds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("session"), woqlValueVar("S")),
			woqlTriple(woqlNodeVar("S"), woqlNodeConst("project"), woqlValueNode(p)))
		knConds = append(knConds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("discovered_in"), woqlValueVar("A")),
			woqlTriple(woqlNodeVar("A"), woqlNodeConst("session"), woqlValueVar("S")),
			woqlTriple(woqlNodeVar("S"), woqlNodeConst("project"), woqlValueNode(p)))

		// Project: only the scoped project node.
		projectConds = append(projectConds,
			woqlEquals(woqlNodeVar("D"), woqlNodeConst(p)))

		// Concept (migration 009): the resolved in-scope + ancestor
		// closure as one Member filter (graphConceptScope). A nil
		// closure (the legacy-comparison seam) falls back to the direct
		// mentions/about relation — the pre-009 scope.
		conceptConds = append(conceptConds, graphConceptScope("D", p, conceptClosure))

		// Artifact: the resolved object-closure id set (migration 007).
		// Direct seeds are produced/mentions/about (the pre-007 rule),
		// Activity.references, and Knowledge.references from in-scope
		// activities/knowledge; the closure adds everything reachable from
		// those seeds over references|part_of. The closure is resolved before
		// this query is built (resolveArtifactClosure), so the branch is one
		// Member filter — no PathPlus simple-path enumeration.
		artifactConds = append(artifactConds, artifactScope("D", p))

		// Repository: the scoped project's repositories rel, an in-scope
		// session's repository (Session.repository — the session branch
		// renders that edge, so its target must be in scope), plus the
		// repository of any in-scope artifact (direct references and the
		// migration-007 object closure — so no artifact→repository link
		// dangles).
		repoConds = append(repoConds, woqlOr(
			woqlTriple(woqlNodeConst(p), woqlNodeConst("repositories"), woqlValueVar("D")),
			woqlAnd(
				woqlTriple(woqlNodeVar("SR"), woqlNodeConst("repository"), woqlValueVar("D")),
				woqlTriple(woqlNodeVar("SR"), woqlNodeConst("project"), woqlValueNode(p)),
			),
			woqlAnd(
				woqlTriple(woqlNodeVar("RA"), woqlNodeConst("repository"), woqlValueVar("D")),
				artifactScope("RA", p),
			),
		))

		// Actor: in-scope sessions' actor rel, their operated_by owners, the
		// actors of in-scope activities (the Activity.actors deviation edges
		// BuildGraph renders), and those activity actors' operated_by owners
		// (so every tenancy edge resolves inside the node set too).
		actorConds = append(actorConds, graphActorScope("D", p))

		// IdentityEntry: identities of every in-scope actor (session actors
		// and their owners, activity actors and their owners) via the
		// Actor.identities relation.
		identityConds = append(identityConds, woqlOr(
			woqlAnd(
				woqlTriple(woqlNodeVar("IS"), woqlNodeConst("actor"), woqlValueVar("IA")),
				woqlTriple(woqlNodeVar("IS"), woqlNodeConst("project"), woqlValueNode(p)),
				woqlTriple(woqlNodeVar("IA"), woqlNodeConst("identities"), woqlValueVar("D")),
			),
			woqlAnd(
				woqlTriple(woqlNodeVar("IO"), woqlNodeConst("actor"), woqlValueVar("IOA")),
				woqlTriple(woqlNodeVar("IO"), woqlNodeConst("project"), woqlValueNode(p)),
				woqlTriple(woqlNodeVar("IOA"), woqlNodeConst("operated_by"), woqlValueVar("IOW")),
				woqlTriple(woqlNodeVar("IOW"), woqlNodeConst("identities"), woqlValueVar("D")),
			),
			graphScopeAnd(
				woqlTriple(woqlNodeVar("IAA"), woqlNodeConst("actors"), woqlValueVar("IAE")),
				append(graphScopeActivity("IAA", "IAAS", p),
					woqlTriple(woqlNodeVar("IAE"), woqlNodeConst("identities"), woqlValueVar("D")))),
			graphScopeAnd(
				woqlTriple(woqlNodeVar("IOAA"), woqlNodeConst("actors"), woqlValueVar("IOAE")),
				append(graphScopeActivity("IOAA", "IOAAS", p),
					woqlTriple(woqlNodeVar("IOAE"), woqlNodeConst("operated_by"), woqlValueVar("IOAW")),
					woqlTriple(woqlNodeVar("IOAW"), woqlNodeConst("identities"), woqlValueVar("D")))),
		))

		// ModelUsage: every usage of an in-scope session is a candidate.
		// Activity-linked usages whose activity is outside the payload are
		// removed by BuildGraph's node-set rule, so a windowed graph never
		// renders a usage without its activity; days never applies to
		// ModelUsage.at.
		modelUsageConds = append(modelUsageConds,
			woqlTriple(woqlNodeVar("D"), woqlNodeConst("session"), woqlValueVar("MUS")),
			woqlTriple(woqlNodeVar("MUS"), woqlNodeConst("project"), woqlValueNode(p)))

		// Model: referenced by a usage of an in-scope session. BuildGraph
		// then keeps only models reached by an actually-included usage, so
		// an out-of-window activity's model does not linger.
		modelConds = append(modelConds,
			woqlTriple(woqlNodeVar("MMU"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:ModelUsage")),
			woqlTriple(woqlNodeVar("MMU"), woqlNodeConst("model"), woqlValueVar("D")),
			woqlTriple(woqlNodeVar("MMU"), woqlNodeConst("session"), woqlValueVar("MMS")),
			woqlTriple(woqlNodeVar("MMS"), woqlNodeConst("project"), woqlValueNode(p)))

		// Provider: the provider of a model referenced by an in-scope usage.
		providerConds = append(providerConds,
			woqlTriple(woqlNodeVar("PM"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Model")),
			woqlTriple(woqlNodeVar("PM"), woqlNodeConst("provider"), woqlValueVar("D")),
			woqlTriple(woqlNodeVar("PMU"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:ModelUsage")),
			woqlTriple(woqlNodeVar("PMU"), woqlNodeConst("model"), woqlValueVar("PM")),
			woqlTriple(woqlNodeVar("PMU"), woqlNodeConst("session"), woqlValueVar("PMS")),
			woqlTriple(woqlNodeVar("PMS"), woqlNodeConst("project"), woqlValueNode(p)))

		// AgentHarness: reached only through an in-scope actor's
		// instance_of. The actor scope is the same one the Actor branch uses.
		harnessConds = append(harnessConds, woqlAnd(
			graphActorScope("HA", p),
			woqlTriple(woqlNodeVar("HA"), woqlNodeConst("instance_of"), woqlValueVar("D")),
		))
	}
	if cutoff != "" {
		actConds = append(actConds, woqlAtAfter(cutoff))
		knConds = append(knConds, woqlAtAfter(cutoff))
	}
	return woqlOr(
		woqlDocBranch("Actor", actorConds...),
		woqlDocBranch("Project", projectConds...),
		woqlDocBranch("Session", sessConds...),
		woqlDocBranch("Activity", actConds...),
		woqlDocBranch("Knowledge", knConds...),
		woqlDocBranch("Concept", conceptConds...),
		woqlDocBranch("Artifact", artifactConds...),
		woqlDocBranch("Repository", repoConds...),
		// IdentityEntry (migration 006): the actor identity handles — NOT a
		// node type, they materialize into Actor nodes. A database without
		// the class answers an empty branch (probed: the pattern simply
		// has no solutions, no error).
		woqlDocBranch("IdentityEntry", identityConds...),
		// Migration-008 shared model-telemetry classes. All-Projects leaves
		// them unconditional (unlinked globals included); project scope
		// narrows them to nodes reached by in-scope usages/actors.
		woqlDocBranch("Provider", providerConds...),
		woqlDocBranch("Model", modelConds...),
		woqlDocBranch("ModelUsage", modelUsageConds...),
		woqlDocBranch("AgentHarness", harnessConds...),
	)
}

// graphScopeActivity binds actVar to an activity in the project's scope —
// its session has project=p. sessVar is the session join variable; every
// variable name must be unique within the enclosing conjunction (WOQL
// variables join). The days window is deliberately NOT applied here: it
// limits Activity/Knowledge nodes only (spec), never the untyped nodes
// scoped through them.
func graphScopeActivity(actVar, sessVar, projectID string) []map[string]any {
	return []map[string]any{
		woqlTriple(woqlNodeVar(actVar), woqlNodeConst("session"), woqlValueVar(sessVar)),
		woqlTriple(woqlNodeVar(sessVar), woqlNodeConst("project"), woqlValueNode(projectID)),
	}
}

// graphActorScope binds actorVar to the project's actor scope: in-scope
// session actors, their direct operated_by owners, targets of in-scope
// Activity.actors sets, and those activity actors' direct operated_by
// owners. It is shared by the Actor branch and the AgentHarness branch (a
// harness is reachable only through an in-scope Actor.instance_of). The
// internal join variable names are fixed; actorVar must not collide with
// them (the callers use D and HA).
func graphActorScope(actorVar, projectID string) map[string]any {
	return woqlOr(
		woqlAnd(
			woqlTriple(woqlNodeVar("SA"), woqlNodeConst("actor"), woqlValueVar(actorVar)),
			woqlTriple(woqlNodeVar("SA"), woqlNodeConst("project"), woqlValueNode(projectID)),
		),
		woqlAnd(
			woqlTriple(woqlNodeVar("SO"), woqlNodeConst("actor"), woqlValueVar("SOA")),
			woqlTriple(woqlNodeVar("SO"), woqlNodeConst("project"), woqlValueNode(projectID)),
			woqlTriple(woqlNodeVar("SOA"), woqlNodeConst("operated_by"), woqlValueVar(actorVar)),
		),
		graphScopeAnd(
			woqlTriple(woqlNodeVar("AA"), woqlNodeConst("actors"), woqlValueVar(actorVar)),
			graphScopeActivity("AA", "AAS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar("AOO"), woqlNodeConst("actors"), woqlValueVar("AOA")),
			append(graphScopeActivity("AOO", "AOOS", projectID),
				woqlTriple(woqlNodeVar("AOA"), woqlNodeConst("operated_by"), woqlValueVar(actorVar)))),
	)
}

// graphScopeKnowledge binds knVar to knowledge in the project's scope —
// discovered_in an activity of the project (a knowledge with no
// discovered_in is out of scope). actVar/sessVar are the join variables.
// Like graphScopeActivity it carries no days condition (spec: days limits
// Activity/Knowledge nodes only).
func graphScopeKnowledge(knVar, actVar, sessVar, projectID string) []map[string]any {
	return []map[string]any{
		woqlTriple(woqlNodeVar(knVar), woqlNodeConst("discovered_in"), woqlValueVar(actVar)),
		woqlTriple(woqlNodeVar(actVar), woqlNodeConst("session"), woqlValueVar(sessVar)),
		woqlTriple(woqlNodeVar(sessVar), woqlNodeConst("project"), woqlValueNode(projectID)),
	}
}

// graphScopeAnd prepends the link triple (the untyped node D/RA is its
// object) to an in-scope activity/knowledge condition list and returns the
// conjunction — the "linked from an in-scope node" shape.
func graphScopeAnd(link map[string]any, scope []map[string]any) map[string]any {
	return woqlAnd(append([]map[string]any{link}, scope...)...)
}

// graphArtifactDirect binds the artifact variable v to an artifact directly
// linked into the project's scope: produced/mentions/about (the pre-007
// linked-to-in-scope rule) plus Activity.references and
// Knowledge.references from in-scope activities/knowledge. The variable
// prefix v keeps every join variable distinct per invocation (WOQL
// variables join globally within a conjunction).
//
// NOTE: mentions/about are Concept-valued in the schema, so this raw
// linked-to-in-scope relation is NOT by itself an artifact seed. Callers
// resolving artifact reachability must use graphArtifactSeed, which adds
// the Artifact type constraint.
func graphArtifactDirect(v, projectID string) map[string]any {
	return woqlOr(
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"PA"), woqlNodeConst("produced"), woqlValueVar(v)),
			graphScopeActivity(v+"PA", v+"PS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"MA"), woqlNodeConst("mentions"), woqlValueVar(v)),
			graphScopeActivity(v+"MA", v+"MS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"KA"), woqlNodeConst("about"), woqlValueVar(v)),
			graphScopeKnowledge(v+"KA", v+"KAA", v+"KAS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"XA"), woqlNodeConst("references"), woqlValueVar(v)),
			graphScopeActivity(v+"XA", v+"XS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"KRA"), woqlNodeConst("references"), woqlValueVar(v)),
			graphScopeKnowledge(v+"KRA", v+"KRAA", v+"KRAS", projectID)),
	)
}

// graphArtifactSeed is the direct artifact seed relation constrained to
// Artifact-typed objects. graphArtifactDirect includes mentions/about,
// which are Concept-valued, so without this isa constraint Concept ids
// would enter the closure. The constraint is the same rdf:type mechanism
// woqlDocBranch uses.
func graphArtifactSeed(v, projectID string) map[string]any {
	return woqlAnd(
		graphArtifactDirect(v, projectID),
		woqlTriple(woqlNodeVar(v), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Artifact")),
	)
}

// graphArtifactScope is the complete project-scoped artifact condition: the
// resolved object-closure id set (direct in-scope seeds plus everything
// reachable from them over references|part_of, migration 007) as one Member
// filter. The closure is computed by resolveArtifactClosure before the query
// is built, so this is a set-membership test — no PathPlus simple-path
// enumeration. It is a REACHABILITY rule, not an ownership rule: an object
// linked into two projects appears in both, while an unlinked object in
// another project stays excluded.
func graphArtifactScope(v string, closure []string) map[string]any {
	return woqlMember(woqlNodeVar(v), woqlNodeValueList(closure))
}

// resolveArtifactClosure computes the project-scoped artifact reachability
// set with a constant-round-trip closure (3 WOQL queries total, independent
// of graph diameter):
//  1. one query for the directly-in-scope, Artifact-typed seed ids
//     (graphArtifactSeed);
//  2. one query for every Artifact→Artifact references|part_of edge in the
//     database (graphArtifactEdges);
//  3. a local BFS from the seeds over the resulting adjacency map, returned
//     as the sorted, deduped id set (seeds included) for the main graph
//     query's Member filter.
//
// This is the same unbounded, cycle-safe reachability the old
// PathPlus(PathOr(references, part_of)) scope expressed, without enumerating
// simple paths and without one probe per frontier. ref pins both probes to
// the same commit as the main read (FetchGraph resolves it once).
//
// TRADEOFF: the edge query transfers O(E) rows — every artifact edge in the
// database, not only the scoped project's — so payload grows with total
// artifact-edge count. In exchange the round-trip count is constant, which
// is the right shape for high-latency backends and dense/deep graphs. A
// project-scoped edge query would cut payload at the cost of a more complex
// scope join and is deliberately not done here.
func resolveArtifactClosure(c *Client, projectID, ref string) ([]string, error) {
	return resolveArtifactClosureWith(c.woqlBindingsAt, projectID, ref)
}

// resolveArtifactClosureWith is the injectable resolver used by the
// snapshot/query-count tests.
func resolveArtifactClosureWith(query graphQueryFunc, projectID, ref string) ([]string, error) {
	seedBindings, err := query(graphArtifactSeed("Seed", projectID), ref)
	if err != nil {
		return nil, err
	}
	seeds := make([]string, 0, len(seedBindings))
	for _, b := range seedBindings {
		if id := woqlNodeString(b["Seed"]); id != "" {
			seeds = append(seeds, id)
		}
	}
	edgeBindings, err := query(graphArtifactEdges(), ref)
	if err != nil {
		return nil, err
	}
	adj := make(map[string][]string, len(edgeBindings))
	for _, b := range edgeBindings {
		from, to := woqlNodeString(b["From"]), woqlNodeString(b["To"])
		if from != "" && to != "" {
			adj[from] = append(adj[from], to)
		}
	}
	return artifactClosureBFS(seeds, adj), nil
}

// artifactClosureBFS is the pure reachability core: the seeds plus every id
// reachable by following adjacency edges, sorted and deduped so the
// generated Member list is deterministic. The seen set makes it cycle-safe
// and unbounded (no hop limit); edges from ids outside the seed reach are
// never visited, which is the no-cross-project-leak rule.
func artifactClosureBFS(seeds []string, adj map[string][]string) []string {
	seen := make(map[string]bool, len(seeds))
	queue := make([]string, 0, len(seeds))
	for _, id := range seeds {
		if id != "" && !seen[id] {
			seen[id] = true
			queue = append(queue, id)
		}
	}
	for head := 0; head < len(queue); head++ {
		for _, next := range adj[queue[head]] {
			if next != "" && !seen[next] {
				seen[next] = true
				queue = append(queue, next)
			}
		}
	}
	closure := make([]string, 0, len(seen))
	for id := range seen {
		closure = append(closure, id)
	}
	sort.Strings(closure)
	return closure
}

// graphArtifactEdges binds From/To to every Artifact→Artifact
// references|part_of edge in ONE query, with both endpoints type-constrained
// to Artifact (the same rdf:type mechanism as woqlDocBranch). Activity and
// Knowledge references are deliberately excluded: only artifact-to-artifact
// edges extend the closure. The client turns these rows into an adjacency
// map for the BFS — one round trip regardless of edge count or diameter.
func graphArtifactEdges() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("From"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Artifact")),
		woqlTriple(woqlNodeVar("To"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Artifact")),
		woqlOr(
			woqlTriple(woqlNodeVar("From"), woqlNodeConst("references"), woqlValueVar("To")),
			woqlTriple(woqlNodeVar("From"), woqlNodeConst("part_of"), woqlValueVar("To")),
		),
	)
}

// graphConceptDirect binds the concept variable v to a concept directly
// linked into the project's scope: an in-scope Activity mentions it or
// in-scope Knowledge is about it — the pre-009 Concept branch relation.
// The variable prefix v keeps every join variable distinct per invocation
// (WOQL variables join).
func graphConceptDirect(v, projectID string) map[string]any {
	return woqlOr(
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"CMA"), woqlNodeConst("mentions"), woqlValueVar(v)),
			graphScopeActivity(v+"CMA", v+"CMS", projectID)),
		graphScopeAnd(
			woqlTriple(woqlNodeVar(v+"CK"), woqlNodeConst("about"), woqlValueVar(v)),
			graphScopeKnowledge(v+"CK", v+"CKA", v+"CKAS", projectID)),
	)
}

// graphConceptSeed is the in-scope concept relation constrained to
// Concept-typed objects (mentions/about are Concept-valued in the schema;
// the constraint is the same defensive rdf:type mechanism as
// graphArtifactSeed).
func graphConceptSeed(projectID string) map[string]any {
	return woqlAnd(
		graphConceptDirect("Seed", projectID),
		woqlTriple(woqlNodeVar("Seed"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Concept")),
	)
}

// graphConceptScope is the complete project-scoped concept condition
// (migration 009): the resolved ancestor-closure id set (in-scope seeds
// plus every Concept.parent ancestor) as one Member filter — the
// graphArtifactScope shape. A nil closure (the legacy-comparison seam)
// falls back to the direct relation.
func graphConceptScope(v, projectID string, closure []string) map[string]any {
	if closure == nil {
		return graphConceptDirect(v, projectID)
	}
	return woqlMember(woqlNodeVar(v), woqlNodeValueList(closure))
}

// graphConceptParentEdges binds Child/Parent to every Concept→Concept
// parent edge in ONE query, both endpoints type-constrained (the same
// rdf:type mechanism as graphArtifactEdges). parent is single-valued, so
// one row per child; the resolver's seen-set BFS tolerates cycles anyway.
func graphConceptParentEdges() map[string]any {
	return woqlAnd(
		woqlTriple(woqlNodeVar("Child"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Concept")),
		woqlTriple(woqlNodeVar("Parent"), woqlNodeConst("rdf:type"), woqlNodeConst("@schema:Concept")),
		woqlTriple(woqlNodeVar("Child"), woqlNodeConst("parent"), woqlValueVar("Parent")),
	)
}

// resolveConceptParentClosure computes the project-scoped concept set with
// the migration-009 ancestor closure: in-scope seeds (mentions/about,
// graphConceptSeed) plus every Concept.parent ancestor reachable from
// them. Constant round trips (2 WOQL queries: seed + all parent edges)
// and a local BFS — the resolveArtifactClosure shape. The parent chain is
// single-valued, but the seen-set BFS makes a bad-link cycle hang-proof;
// edges off the seed reach are never visited (the no-cross-project-leak
// rule). ref pins both probes to the same commit as the main read.
func resolveConceptParentClosureWith(query graphQueryFunc, projectID, ref string) ([]string, error) {
	seedBindings, err := query(graphConceptSeed(projectID), ref)
	if err != nil {
		return nil, err
	}
	seeds := make([]string, 0, len(seedBindings))
	for _, b := range seedBindings {
		if id := woqlNodeString(b["Seed"]); id != "" {
			seeds = append(seeds, id)
		}
	}
	edgeBindings, err := query(graphConceptParentEdges(), ref)
	if err != nil {
		return nil, err
	}
	adj := make(map[string][]string, len(edgeBindings))
	for _, b := range edgeBindings {
		from, to := woqlNodeString(b["Child"]), woqlNodeString(b["Parent"])
		if from != "" && to != "" {
			adj[from] = append(adj[from], to)
		}
	}
	return artifactClosureBFS(seeds, adj), nil
}

// CmdGraph prints node-link JSON, optionally limited to a recency window.
func CmdGraph(args []string) error {
	fs := flag.NewFlagSet("graph", flag.ExitOnError)
	days := fs.Int("days", 0, "only activities/knowledge newer than N days (0 = all)")
	project := fs.String("project", "", "restrict to one project id (Project/<slug>)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	g, err := FetchGraph(NewClient(LoadConfig()), GraphOptions{Days: *days, ProjectID: *project})
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(g)
}
