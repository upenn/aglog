package internal

import (
	"crypto/rand"
	"errors"
	"flag"
	"fmt"
	"sort"
	"strings"
	"time"
)

// errSessionNotFound reports a missing (or non-Session) id; wraps ErrNotFound
// so callers map it to not-found via errors.Is, not message matching (the
// standard not-found error shape, mirroring errProjectNotFound).
func errSessionNotFound(id string) error {
	return sentinelErrorf(ErrNotFound, "session %s not found", id)
}

// CmdSession dispatches `aglog session start|end`.
func CmdSession(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog session start|end")
	}
	switch args[0] {
	case "start":
		return sessionStart(args[1:])
	case "end":
		return sessionEnd(args[1:])
	default:
		return fmt.Errorf("unknown session subcommand %q", args[0])
	}
}

// SessionStartInput is the transport-neutral session-start envelope. The
// CLI fills it from flags; the MCP aglog_session tool fills the same fields
// from its JSON input (Task 5). Model/Provider remain the legacy Session
// telemetry strings; ProviderEndpoint/ProviderKind/ReasoningLevel/Harness
// drive the migration-008 dual write.
type SessionStartInput struct {
	Actor            string
	ActorType        string
	Project          string
	ProjectDesc      string
	Summary          string
	Repo             string
	RepoRemote       string
	RepoPath         string
	Model            string
	Provider         string
	ProviderEndpoint string
	ProviderKind     string
	ReasoningLevel   string
	Harness          string
	ParentSession    string
}

// SessionStartResult carries the ids the CLI/MCP surfaces report. SessionID
// is the created Session; UsageID is the session-level ModelUsage when both
// provider and model were supplied.
type SessionStartResult struct {
	SessionID  string `json:"session"`
	ActorID    string `json:"actor"`
	ProjectID  string `json:"project"`
	ProviderID string `json:"provider,omitempty"`
	ModelID    string `json:"model,omitempty"`
	HarnessID  string `json:"harness,omitempty"`
	UsageID    string `json:"usage,omitempty"`
}

func sessionStart(args []string) error {
	fs := flag.NewFlagSet("session start", flag.ExitOnError)
	actor := fs.String("actor", "", "actor name (required)")
	actorType := fs.String("actor-type", "agent", "actor type: "+allowedActorTypes()+" (default agent)")
	project := fs.String("project", "", "project name (required)")
	projectDesc := fs.String("project-desc", "", "project description (applied only at creation)")
	summary := fs.String("summary", "", "what this session will do")
	repo := fs.String("repo", "", "repository slug — ensures a Repository node and links Session.repository")
	repoRemote := fs.String("repo-remote", "", "repository clone URL (sets/updates Repository.remote)")
	repoPath := fs.String("repo-path", "", "repository local path (sets/updates Repository.path)")
	model := fs.String("model", "", "model name running this session (legacy telemetry + Model when --provider is set)")
	provider := fs.String("provider", "", "provider serving the model (legacy telemetry + Provider upsert)")
	providerEndpoint := fs.String("provider-endpoint", "", "provider endpoint URL (absolute http/https; no userinfo/query/fragment)")
	providerKind := fs.String("provider-kind", "", "provider kind metadata")
	reasoningLevel := fs.String("reasoning-level", "", "provider-specific reasoning level for the session-level ModelUsage (requires --model and --provider)")
	harness := fs.String("harness", "", "AgentHarness name for a non-human actor (sets/updates Actor.instance_of)")
	parentSession := fs.String("parent-session", "", "id of the session that delegated this one (bare or Session/-prefixed)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := SessionStart(NewClient(LoadConfig()), SessionStartInput{
		Actor: *actor, ActorType: *actorType, Project: *project, ProjectDesc: *projectDesc,
		Summary: *summary, Repo: *repo, RepoRemote: *repoRemote, RepoPath: *repoPath,
		Model: *model, Provider: *provider, ProviderEndpoint: *providerEndpoint,
		ProviderKind: *providerKind, ReasoningLevel: *reasoningLevel, Harness: *harness,
		ParentSession: *parentSession,
	})
	if err != nil {
		return err
	}
	if err := WriteState(State{SessionID: res.SessionID, Actor: *actor, Project: *project, ProjectID: res.ProjectID}); err != nil {
		return err
	}
	fmt.Println(res.SessionID)
	return nil
}

// SessionStart is the shared session-start domain: Provider/Model/Harness
// upserts, Session create, Actor instance_of update and the session-level
// ModelUsage all commit in ONE transaction. Validation is complete before
// the flush, so a validation error leaves zero writes.
func SessionStart(c *Client, in SessionStartInput) (SessionStartResult, error) {
	var res SessionStartResult
	if in.Actor == "" || in.Project == "" {
		return res, errors.New("session start requires --actor and --project")
	}
	actorType := in.ActorType
	if actorType == "" {
		actorType = "agent"
	}
	if !actorTypeAllowed(actorType) {
		return res, fmt.Errorf("unknown actor_type %q (allowed: %s)", actorType, allowedActorTypes())
	}

	// Cross-field telemetry validation (before any write).
	plan, err := planProviderModel(in.Provider, in.Model, in.ProviderEndpoint, in.ProviderKind)
	if err != nil {
		return res, err
	}
	reasoning := strings.TrimSpace(in.ReasoningLevel)
	if reasoning != "" && !(plan.ProviderSet && plan.ModelSet) {
		return res, errors.New("reasoning_level requires both --model and --provider")
	}
	harnessName := in.Harness
	harnessSet := nonBlank(harnessName)
	if harnessSet {
		if _, err := AgentHarnessID(harnessName); err != nil {
			return res, err
		}
	}

	// --parent-session (Task 18f): delegation topology. Bare or
	// Session/-prefixed id of an EXISTING session — existence-checked so a
	// typo can never mint a dangling edge; no session is created.
	var parentID string
	if in.ParentSession != "" {
		pid := in.ParentSession
		if !strings.HasPrefix(pid, "Session/") {
			pid = "Session/" + pid
		}
		pdoc, found, err := c.GetOne(pid)
		if err != nil {
			return res, err
		}
		if !found || typeOf(pdoc) != "Session" {
			return res, errSessionNotFound(pid)
		}
		parentID = pid
	}

	// ONE commit per logical event: actor/project/repository, the
	// Provider/Model/Harness upserts, the Actor instance_of update and the
	// Session (+ optional session-level ModelUsage) are collected and
	// flushed as one full-document upsert request.
	b := newUpsertBatch(c)
	actorID, err := b.addActor(in.Actor, actorType)
	if err != nil {
		return res, err
	}
	projectID, err := b.addProject(in.Project, in.ProjectDesc)
	if err != nil {
		return res, err
	}
	var repoID string
	if in.Repo != "" {
		if repoID, err = b.addRepository(in.Repo, in.RepoRemote, in.RepoPath); err != nil {
			return res, err
		}
	}

	// Harness rules. An explicit harness is valid only for non-human
	// actors and sets/updates instance_of. When omitted, an existing
	// instance_of is preserved; an agent/automation without one gets a
	// harness derived from the last actor-id segment. The derivation must
	// be sluggable before any write.
	actorDoc, found, err := b.actorDoc(actorID)
	if err != nil {
		return res, err
	}
	if !found {
		return res, fmt.Errorf("actor %s not found after resolution", actorID)
	}
	storedType := str(actorDoc, "actor_type")
	if storedType == "" {
		storedType = actorType
	}
	harnessID := str(actorDoc, "instance_of")
	if harnessSet {
		if storedType == "human" {
			return res, fmt.Errorf("harness is valid only for non-human actors (%s is human)", actorID)
		}
	} else if harnessID == "" &&
		(storedType == "agent" || storedType == "automation") {
		derived := lastActorSegment(actorID)
		if Slugify(derived) == "" {
			return res, fmt.Errorf("cannot derive a harness from actor %s: last segment %q normalizes to an empty slug", actorID, derived)
		}
		harnessName = derived
		harnessSet = true
	}

	if harnessSet {
		harnessID, err = upsertHarness(c, b, harnessName)
		if err != nil {
			return res, err
		}
	}
	if plan.ProviderSet {
		if _, err := upsertProvider(c, b, plan); err != nil {
			return res, err
		}
	}
	if plan.ProviderSet && plan.ModelSet {
		if _, err := upsertModel(c, b, plan); err != nil {
			return res, err
		}
	}
	if harnessSet {
		if err := b.setActorInstanceOf(actorID, harnessID); err != nil {
			return res, err
		}
	}

	// Session ids are UuidV7 too. Mint it here so the session-level
	// ModelUsage can reference the Session inside the same transaction;
	// ModelUsage itself keeps the server-minted id path.
	sessionID, err := newSessionID()
	if err != nil {
		return res, err
	}
	startedAt := nowUTC()
	doc := map[string]any{
		"@type":      "Session",
		"@id":        sessionID,
		"actor":      actorID,
		"project":    projectID,
		"started_at": startedAt,
		"cwd":        mustGetwd(),
	}
	if in.Summary != "" {
		doc["summary"] = in.Summary
	}
	if repoID != "" {
		doc["repository"] = repoID
	}
	if in.Model != "" {
		doc["model"] = in.Model
	}
	if in.Provider != "" {
		doc["provider"] = in.Provider
	}
	if parentID != "" {
		doc["parent"] = parentID
	}
	b.add(doc)
	sortSessionWriteDocs(b)

	// The session-level usage is the primary (last) document so it is
	// inserted after the Session it references. Activity is absent; at
	// is exactly Session.started_at; reasoning_level is present only
	// when supplied.
	var primary map[string]any
	if plan.ProviderSet && plan.ModelSet {
		usage := map[string]any{
			"@type":   "ModelUsage",
			"model":   plan.ModelID,
			"session": sessionID,
			"at":      startedAt,
		}
		if reasoning != "" {
			usage["reasoning_level"] = reasoning
		}
		primary = usage
	}
	id, err := b.flush(primary, in.Actor, "session start: "+in.Project)
	if err != nil {
		return res, err
	}
	res = SessionStartResult{
		SessionID: sessionID, ActorID: actorID, ProjectID: projectID,
		ProviderID: plan.ProviderID, ModelID: plan.ModelID, HarnessID: harnessID,
	}
	if primary != nil {
		res.UsageID = id
	}
	return res, nil
}

// sortSessionWriteDocs orders the session-start batch so referenced
// documents precede their referencers (the document API resolves
// referential integrity in array order within one commit). Stable: docs of
// the same type keep their collection order.
func sortSessionWriteDocs(b *writeBatch) {
	rank := func(doc map[string]any) int {
		switch typeOf(doc) {
		case "Provider":
			return 10
		case "Model":
			return 20
		case "AgentHarness":
			return 30
		case "Actor":
			return 40
		case "Project":
			return 50
		case "Repository":
			return 60
		case "Session":
			return 70
		default:
			return 80
		}
	}
	sort.SliceStable(b.docs, func(i, j int) bool { return rank(b.docs[i]) < rank(b.docs[j]) })
}

// newSessionID mints an RFC 9562 UUIDv7 for Session/<uuid>. The session id
// is needed before the one-transaction write so the session-level usage can
// reference it; usage ids themselves remain server-minted.
func newSessionID() (string, error) {
	var b [16]byte
	ms := uint64(time.Now().UnixMilli())
	b[0] = byte(ms >> 40)
	b[1] = byte(ms >> 32)
	b[2] = byte(ms >> 24)
	b[3] = byte(ms >> 16)
	b[4] = byte(ms >> 8)
	b[5] = byte(ms)
	if _, err := rand.Read(b[6:]); err != nil {
		return "", fmt.Errorf("mint session id: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x70 // version 7
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122/9562 variant
	return fmt.Sprintf("Session/%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func sessionEnd(args []string) error {
	fs := flag.NewFlagSet("session end", flag.ExitOnError)
	if err := fs.Parse(args); err != nil {
		return err
	}
	st, found, err := ReadState()
	if err != nil {
		return err
	}
	if !found {
		return errors.New("no active session in this directory (aglog session start first)")
	}
	c := NewClient(LoadConfig())
	doc, ok, err := c.GetOne(st.SessionID)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("session %s not found in db", st.SessionID)
	}
	doc["ended_at"] = nowUTC()
	if err := c.Replace(doc, st.Actor, "session end"); err != nil {
		return err
	}
	// Keep the state file but mark the session ended so a later
	// log/know refuses with a pointed error instead of silently attaching.
	st.Ended = true
	if err := WriteState(st); err != nil {
		return err
	}
	fmt.Println("ended " + st.SessionID)
	return nil
}
