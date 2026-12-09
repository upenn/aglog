package internal

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"sort"
	"strings"
	"testing"
)

// remintSeed is a compact legacy-actor graph used by the re-mint tests.
type remintSeed struct {
	Owner       string
	Source      string
	Target      string
	Harness     string
	IdentityIDs []string
	Child       string
	Session     string
	Activity    string
}

// seedRemintGraph creates a legacy Actor/<slug> with two handles, an
// owner-qualified target slot, one owned child agent, one session, one
// activity, and a current state file whose actor resolves through the
// source's identity handle.
func seedRemintGraph(t *testing.T, c *Client) remintSeed {
	t.Helper()
	seed := remintSeed{
		Owner:    "Actor/jamie",
		Source:   "Actor/hermes",
		Target:   "Actor/jamie/hermes",
		Harness:  "AgentHarness/hermes",
		Child:    "Actor/child",
		Session:  "Session/remint-s1",
		Activity: "Activity/remint-a1",
	}
	seed.IdentityIDs = []string{
		IdentityEntryID(seed.Source, "glm", "model"),
		IdentityEntryID(seed.Source, "hermes-bot", "github"),
	}
	docs := []map[string]any{
		{"@type": "AgentHarness", "@id": seed.Harness, "name": "hermes"},
		{"@type": "Actor", "@id": seed.Owner, "name": "Jamie", "actor_type": "human"},
		{"@type": "IdentityEntry", "@id": seed.IdentityIDs[0], "handle": "glm", "context": "model"},
		{"@type": "IdentityEntry", "@id": seed.IdentityIDs[1], "handle": "hermes-bot", "context": "github"},
		{"@type": "Actor", "@id": seed.Source, "name": "Hermes", "description": "legacy agent",
			"actor_type": "agent", "operated_by": seed.Owner, "instance_of": seed.Harness,
			"identities": []string{seed.IdentityIDs[0], seed.IdentityIDs[1]}},
		{"@type": "Actor", "@id": seed.Child, "name": "child", "actor_type": "agent",
			"operated_by": seed.Source},
		{"@type": "Session", "@id": seed.Session, "actor": seed.Source, "started_at": nowUTC()},
		{"@type": "Activity", "@id": seed.Activity, "kind": "implement", "summary": "remint me",
			"at": nowUTC(), "session": seed.Session, "mentions": []string{}, "produced": []string{},
			"related_to": []string{}, "actors": []string{seed.Source, seed.Child}},
	}
	if _, err := c.Post(docs, "tester", "seed re-mint graph", false); err != nil {
		t.Fatal(err)
	}
	st := State{
		SessionID:      seed.Session,
		Actor:          "glm",
		Project:        "Remint Project",
		ProjectID:      "Project/remint-project",
		LastActivityID: seed.Activity,
		Ended:          true,
	}
	if err := WriteState(st); err != nil {
		t.Fatal(err)
	}
	return seed
}

func remintState(t *testing.T) State {
	t.Helper()
	st, _, err := ReadState()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func remintIDs(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func TestRemintActorGoldenPath(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)

	res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err != nil {
		t.Fatalf("RemintActor: %v", err)
	}
	if res.From != seed.Source || res.To != seed.Target || res.DryRun {
		t.Fatalf("result identity: %+v", res)
	}
	if res.Sessions != 1 || res.Activities != 1 || res.Actors != 1 || res.IdentityEntries != 2 {
		t.Fatalf("rewrite counts: %+v", res)
	}
	if !res.StateFile {
		t.Fatalf("state file should have been repaired: %+v", res)
	}

	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("old source actor must be deleted")
	}
	target, found, err := c.GetOne(seed.Target)
	if err != nil || !found {
		t.Fatalf("target missing: found=%v err=%v", found, err)
	}
	if typeOf(target) != "Actor" || str(target, "actor_type") != "agent" ||
		str(target, "name") != "Hermes" || str(target, "description") != "legacy agent" ||
		str(target, "instance_of") != seed.Harness || str(target, "operated_by") != seed.Owner {
		t.Fatalf("target did not preserve source fields: %v", target)
	}
	wantEntries := []string{
		IdentityEntryID(seed.Target, "glm", "model"),
		IdentityEntryID(seed.Target, "hermes-bot", "github"),
	}
	if got := remintIDs(idList(target, "identities")); !reflect.DeepEqual(got, remintIDs(wantEntries)) {
		t.Fatalf("target identities = %v, want %v", got, wantEntries)
	}
	for _, oldID := range seed.IdentityIDs {
		if _, found, _ := c.GetOne(oldID); found {
			t.Fatalf("old identity entry %s must be deleted", oldID)
		}
	}
	entries, err := c.IdentityEntries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("no orphan identity entries may remain, got %d: %+v", len(entries), entries)
	}
	for _, e := range entries {
		if e.ID() != IdentityEntryID(seed.Target, e.Handle(), e.Context()) {
			t.Fatalf("entry was not re-keyed to target: %+v", e)
		}
	}

	session, _, _ := c.GetOne(seed.Session)
	if str(session, "actor") != seed.Target {
		t.Fatalf("session actor = %q, want %q", str(session, "actor"), seed.Target)
	}
	activity, _, _ := c.GetOne(seed.Activity)
	gotActors := remintIDs(idList(activity, "actors"))
	wantActors := remintIDs([]string{seed.Target, seed.Child})
	if !reflect.DeepEqual(gotActors, wantActors) {
		t.Fatalf("activity actors = %v, want %v", gotActors, wantActors)
	}
	child, _, _ := c.GetOne(seed.Child)
	if str(child, "operated_by") != seed.Owner {
		t.Fatalf("child operated_by = %q, want human owner %q (never target %q)",
			str(child, "operated_by"), seed.Owner, seed.Target)
	}

	st := remintState(t)
	if st.Actor != seed.Target || st.SessionID != seed.Session || st.Project != "Remint Project" ||
		st.ProjectID != "Project/remint-project" || st.LastActivityID != seed.Activity || !st.Ended {
		t.Fatalf("state rewrite must preserve every other field: %+v", st)
	}

	// Idempotent re-run: source absent, target exists, nothing to write.
	before := len(commitLog(t, c))
	again, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err != nil {
		t.Fatalf("idempotent re-run: %v", err)
	}
	if again.Sessions != 0 || again.Activities != 0 || again.Actors != 0 ||
		again.IdentityEntries != 0 || again.StateFile {
		t.Fatalf("idempotent re-run must report no changes: %+v", again)
	}
	if got := len(commitLog(t, c)); got != before {
		t.Fatalf("idempotent re-run wrote a commit: %d -> %d", before, got)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("idempotent re-run must not recreate the legacy actor")
	}
}

func TestRemintActorDryRunWritesNothing(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	beforeCommits := len(commitLog(t, c))
	beforeState, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}

	res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run: %v", err)
	}
	if !res.DryRun || !res.StateFile || res.Sessions != 1 || res.Activities != 1 ||
		res.Actors != 1 || res.IdentityEntries != 2 {
		t.Fatalf("dry-run must report the plan and state change: %+v", res)
	}
	if _, found, _ := c.GetOne(seed.Source); !found {
		t.Fatal("dry-run deleted the source")
	}
	if _, found, _ := c.GetOne(seed.Target); found {
		t.Fatal("dry-run created the target")
	}
	if got := len(commitLog(t, c)); got != beforeCommits {
		t.Fatalf("dry-run wrote a commit: %d -> %d", beforeCommits, got)
	}
	afterState, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterState) != string(beforeState) {
		t.Fatalf("dry-run rewrote state:\nbefore %s\nafter %s", beforeState, afterState)
	}
}

func TestRemintActorTargetCollisionWritesNothing(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	targetDoc := map[string]any{
		"@type": "Actor", "@id": seed.Target, "name": "already here", "actor_type": "agent",
		"operated_by": seed.Owner,
	}
	if _, err := c.Post([]map[string]any{targetDoc}, "tester", "target collision", false); err != nil {
		t.Fatal(err)
	}
	beforeCommits := len(commitLog(t, c))
	beforeState, _ := os.ReadFile(StateFile)

	_, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "collision") {
		t.Fatalf("target collision must be refused as a collision, got %v", err)
	}
	if got := len(commitLog(t, c)); got != beforeCommits {
		t.Fatalf("collision wrote a commit: %d -> %d", beforeCommits, got)
	}
	if _, found, _ := c.GetOne(seed.Source); !found {
		t.Fatal("collision deleted the source")
	}
	afterTarget, _, _ := c.GetOne(seed.Target)
	if str(afterTarget, "name") != "already here" {
		t.Fatalf("collision overwrote target: %v", afterTarget)
	}
	afterState, _ := os.ReadFile(StateFile)
	if string(afterState) != string(beforeState) {
		t.Fatal("collision rewrote state")
	}
}

func TestRemintActorSourceAbsentStateRepair(t *testing.T) {
	cases := []struct {
		name      string
		actor     string
		want      string
		wantState bool
	}{
		{name: "exact source id", actor: "Actor/hermes", want: "Actor/jamie/hermes", wantState: true},
		{name: "bare final slug", actor: "hermes", want: "Actor/jamie/hermes", wantState: true},
		{name: "handle resolves to target", actor: "glm", want: "Actor/jamie/hermes", wantState: true},
		{name: "already target", actor: "Actor/jamie/hermes", want: "Actor/jamie/hermes", wantState: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupCmdDB(t)
			c := NewClient(LoadConfig())
			entryID := IdentityEntryID("Actor/jamie/hermes", "glm", "model")
			docs := []map[string]any{
				{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
				{"@type": "IdentityEntry", "@id": entryID, "handle": "glm", "context": "model"},
				{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "Hermes", "actor_type": "agent",
					"operated_by": "Actor/jamie", "identities": []string{entryID}},
			}
			if _, err := c.Post(docs, "tester", "seed already-reminted target", false); err != nil {
				t.Fatal(err)
			}
			original := State{
				SessionID:      "Session/keep",
				Actor:          tc.actor,
				Project:        "Keep Project",
				ProjectID:      "Project/keep",
				LastActivityID: "Activity/keep",
				Ended:          true,
			}
			if err := WriteState(original); err != nil {
				t.Fatal(err)
			}

			res, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"})
			if err != nil {
				t.Fatalf("source-absent re-run: %v", err)
			}
			if res.StateFile != tc.wantState {
				t.Fatalf("state_file = %v, want %v (%+v)", res.StateFile, tc.wantState, res)
			}
			st := remintState(t)
			if st.Actor != tc.want || st.SessionID != original.SessionID || st.Project != original.Project ||
				st.ProjectID != original.ProjectID || st.LastActivityID != original.LastActivityID ||
				st.Ended != original.Ended {
				t.Fatalf("state repair must preserve all fields: %+v", st)
			}
			// Target and its identities must be untouched by the idempotent path.
			target, _, _ := c.GetOne("Actor/jamie/hermes")
			ids := idList(target, "identities")
			if len(ids) != 1 || ids[0] != entryID || str(target, "operated_by") != "Actor/jamie" {
				t.Fatalf("target mutated on idempotent path: %v", target)
			}
			if _, found, _ := c.GetOne("Actor/hermes"); found {
				t.Fatal("source-absent re-run must not recreate the source")
			}
		})
	}
}

func TestRemintActorSourceAndTargetAbsentIsNotFound(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
	}, "tester", "owner only", false); err != nil {
		t.Fatal(err)
	}
	_, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"})
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("both absent must be a not-found error, got %v", err)
	}
}

func TestRemintActorValidation(t *testing.T) {
	t.Run("source must be non-human", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/humanowner", "name": "Human Owner", "actor_type": "human"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		_, err := RemintActor(c, RemintInput{From: "Actor/humanowner", To: "Actor/jamie/humanowner"})
		if err == nil || !strings.Contains(err.Error(), "non-human") {
			t.Fatalf("human source must be refused, got %v", err)
		}
	})

	t.Run("owner must exist", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		if _, err := c.Post([]map[string]any{
			{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent"},
		}, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		before := len(commitLog(t, c))
		_, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/ghost/hermes"})
		if err == nil || !strings.Contains(err.Error(), "ghost") {
			t.Fatalf("missing owner must be refused, got %v", err)
		}
		if len(commitLog(t, c)) != before {
			t.Fatal("missing owner wrote a commit")
		}
	})

	t.Run("owner must be human", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/robot", "name": "Robot", "actor_type": "agent"},
			{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		_, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/robot/hermes"})
		if err == nil || !strings.Contains(err.Error(), "human") {
			t.Fatalf("non-human owner must be refused, got %v", err)
		}
	})

	t.Run("source operated_by must equal owner", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/sam", "name": "Sam", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent",
				"operated_by": "Actor/sam"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		before := len(commitLog(t, c))
		_, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"})
		if err == nil || !strings.Contains(err.Error(), "operated_by") {
			t.Fatalf("mismatched source operated_by must be refused, got %v", err)
		}
		if len(commitLog(t, c)) != before {
			t.Fatal("mismatched source operated_by wrote a commit")
		}
	})

	bad := []RemintInput{
		{From: "hermes", To: "Actor/jamie/hermes"},
		{From: "Actor/jamie/hermes", To: "Actor/jamie/hermes"},
		{From: "Actor/hermes", To: "jamie/hermes"},
		{From: "Actor/hermes", To: "Actor/jamie"},
		{From: "Actor/hermes", To: "Actor/jamie/other"},
		{From: "Actor/hermes", To: "Actor/jamie/hermes/extra"},
	}
	for _, in := range bad {
		t.Run("shape "+in.From+" -> "+in.To, func(t *testing.T) {
			setupCmdDB(t)
			c := NewClient(LoadConfig())
			if _, err := RemintActor(c, in); err == nil {
				t.Fatalf("malformed re-mint must be refused: %+v", in)
			}
		})
	}
}

func TestRemintActorTargetOperatedByRules(t *testing.T) {
	t.Run("source-present defaults absent operated_by to owner", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		if _, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"}); err != nil {
			t.Fatal(err)
		}
		target, _, _ := c.GetOne("Actor/jamie/hermes")
		if str(target, "operated_by") != "Actor/jamie" {
			t.Fatalf("absent source operated_by must default to owner: %v", target)
		}
	})

	t.Run("source-absent defaults absent operated_by to owner", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "Hermes", "actor_type": "agent"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		if _, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"}); err != nil {
			t.Fatal(err)
		}
		target, _, _ := c.GetOne("Actor/jamie/hermes")
		if str(target, "operated_by") != "Actor/jamie" {
			t.Fatalf("absent target operated_by must default to owner: %v", target)
		}
	})

	t.Run("source-absent preserves other human operated_by", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/carol", "name": "Carol", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "Hermes", "actor_type": "agent",
				"operated_by": "Actor/carol"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		if _, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"}); err != nil {
			t.Fatal(err)
		}
		target, _, _ := c.GetOne("Actor/jamie/hermes")
		if str(target, "operated_by") != "Actor/carol" {
			t.Fatalf("existing human operated_by must be preserved: %v", target)
		}
	})

	t.Run("source-absent refuses non-human operated_by", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/robot", "name": "Robot", "actor_type": "agent"},
			{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "Hermes", "actor_type": "agent",
				"operated_by": "Actor/robot"},
		}
		if _, err := c.Post(docs, "tester", "seed", false); err != nil {
			t.Fatal(err)
		}
		if err := WriteState(State{SessionID: "Session/keep", Actor: "Actor/hermes"}); err != nil {
			t.Fatal(err)
		}
		before := len(commitLog(t, c))
		beforeTarget, _, _ := c.GetOne("Actor/jamie/hermes")
		_, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"})
		if err == nil || !strings.Contains(err.Error(), "non-human") {
			t.Fatalf("non-human target operated_by must be refused, got %v", err)
		}
		if len(commitLog(t, c)) != before {
			t.Fatal("refused target operated_by wrote a commit")
		}
		afterTarget, _, _ := c.GetOne("Actor/jamie/hermes")
		if !reflect.DeepEqual(beforeTarget, afterTarget) {
			t.Fatalf("refused target operated_by mutated target: %v", afterTarget)
		}
		if st := remintState(t); st.Actor != "Actor/hermes" {
			t.Fatalf("refused target operated_by rewrote state: %+v", st)
		}
	})
}

func TestRemintActorSharedOldIdentityIsNotOrphaned(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	shared := IdentityEntryID("Actor/hermes", "shared", "github")
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
		{"@type": "IdentityEntry", "@id": shared, "handle": "shared", "context": "github"},
		{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent",
			"identities": []string{shared}},
		{"@type": "Actor", "@id": "Actor/other", "name": "Other", "actor_type": "agent",
			"identities": []string{shared}},
	}
	if _, err := c.Post(docs, "tester", "seed shared identity", false); err != nil {
		t.Fatal(err)
	}
	res, err := RemintActor(c, RemintInput{From: "Actor/hermes", To: "Actor/jamie/hermes"})
	if err != nil {
		t.Fatalf("shared identity must not break re-mint: %v", err)
	}
	if res.IdentityEntries != 1 {
		t.Fatalf("one source identity should be re-keyed, got %+v", res)
	}
	// The shared old entry is still referenced by Actor/other, so it must
	// survive; the source's own edge disappeared with the source.
	if _, found, _ := c.GetOne(shared); !found {
		t.Fatal("shared old identity entry must survive for its remaining referrer")
	}
	other, _, _ := c.GetOne("Actor/other")
	if ids := idList(other, "identities"); len(ids) != 1 || ids[0] != shared {
		t.Fatalf("other actor's identity reference was disturbed: %v", other)
	}
	target, _, _ := c.GetOne("Actor/jamie/hermes")
	want := IdentityEntryID("Actor/jamie/hermes", "shared", "github")
	if ids := idList(target, "identities"); len(ids) != 1 || ids[0] != want {
		t.Fatalf("target must get its own re-keyed identity: %v", target)
	}
}

func TestBareAgentGuard(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "Alice", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/bob", "name": "Bob", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/alice/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/alice"},
		{"@type": "Actor", "@id": "Actor/bob/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/bob"},
	}
	if _, err := c.Post(docs, "tester", "seed qualified agents", false); err != nil {
		t.Fatal(err)
	}
	before := len(commitLog(t, c))

	for _, name := range []string{"hermes", "Actor/hermes"} {
		_, err := EnsureActor(c, name, "agent")
		if err == nil {
			t.Fatalf("EnsureActor(%q) must be refused", name)
		}
		if !strings.Contains(err.Error(), "Actor/alice/hermes") ||
			!strings.Contains(err.Error(), "Actor/bob/hermes") ||
			!strings.Contains(err.Error(), "owner/agent") {
			t.Fatalf("guard error must list qualified ids and qualified form, got %v", err)
		}
		if _, found, _ := c.GetOne("Actor/hermes"); found {
			t.Fatalf("guard for %q created the legacy actor", name)
		}
	}
	if got := len(commitLog(t, c)); got != before {
		t.Fatalf("guard wrote a commit: %d -> %d", before, got)
	}

	// The batch path shares the same guard and must not even queue a doc.
	b := newWriteBatch(c)
	if _, err := b.addActor("hermes", "agent"); err == nil {
		t.Fatal("writeBatch.addActor must be refused")
	}
	if len(b.docs) != 0 {
		t.Fatalf("guard must run before queuing a write, got %d docs", len(b.docs))
	}

	// Existing qualified declarations still resolve; owner/agent creation
	// is unaffected.
	id, err := EnsureActor(c, "alice/hermes", "agent")
	if err != nil || id != "Actor/alice/hermes" {
		t.Fatalf("existing owner/agent must resolve: id=%q err=%v", id, err)
	}

	// A handle/name that resolves to a different existing actor is not a
	// bare-agent creation and must not be blocked.
	handleEntry := IdentityEntryID("Actor/alice", "hermie", "local")
	if _, err := c.Post([]map[string]any{
		{"@type": "IdentityEntry", "@id": handleEntry, "handle": "hermie", "context": "local"},
	}, "tester", "seed handle", false); err != nil {
		t.Fatal(err)
	}
	alice, _, _ := c.GetOne("Actor/alice")
	alice["identities"] = []string{handleEntry}
	if err := c.Replace(alice, "tester", "attach handle"); err != nil {
		t.Fatal(err)
	}
	id, err = EnsureActor(c, "hermie", "agent")
	if err != nil || id != "Actor/alice" {
		t.Fatalf("existing handle must resolve without guard: id=%q err=%v", id, err)
	}

	// Humans may still be bare; the guard is not a blanket legacy ban.
	id, err = EnsureActor(c, "hermes", "human")
	if err != nil || id != "Actor/hermes" {
		t.Fatalf("bare human creation must remain legal: id=%q err=%v", id, err)
	}
}

func TestBareAgentGuardOnlyQualifiedAgentsTrigger(t *testing.T) {
	t.Run("no qualified agents keeps legacy creation", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		id, err := EnsureActor(c, "hermes", "agent")
		if err != nil || id != "Actor/hermes" {
			t.Fatalf("ordinary legacy creation must still work: id=%q err=%v", id, err)
		}
	})

	t.Run("non-agent qualified actor does not trigger", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		docs := []map[string]any{
			{"@type": "Actor", "@id": "Actor/alice", "name": "Alice", "actor_type": "human"},
			{"@type": "Actor", "@id": "Actor/alice/auto", "name": "auto", "actor_type": "automation",
				"operated_by": "Actor/alice"},
		}
		if _, err := c.Post(docs, "tester", "seed automation", false); err != nil {
			t.Fatal(err)
		}
		id, err := EnsureActor(c, "auto", "agent")
		if err != nil || id != "Actor/auto" {
			t.Fatalf("only actor_type=agent qualified nodes trigger the guard: id=%q err=%v", id, err)
		}
	})
}

func TestBareAgentGuardSessionAndLogPaths(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "Alice", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/alice/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/alice"},
	}
	if _, err := c.Post(docs, "tester", "seed qualified agent", false); err != nil {
		t.Fatal(err)
	}
	beforeSessions := len(mustSessions(t, c))
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Guard Session"}); err == nil ||
		!strings.Contains(err.Error(), "Actor/alice/hermes") {
		t.Fatalf("session start bare guard: %v", err)
	}
	if len(mustSessions(t, c)) != beforeSessions {
		t.Fatal("guarded session start wrote a session")
	}
	if err := CmdSession([]string{"start", "--actor", "Actor/hermes", "--project", "Guard Exact"}); err == nil ||
		!strings.Contains(err.Error(), "Actor/alice/hermes") {
		t.Fatalf("session start exact guard: %v", err)
	}

	// Establish a real session through the qualified agent, then ensure
	// log --actor hermes:agent is guarded before any activity is written.
	if err := CmdSession([]string{"start", "--actor", "alice/hermes", "--project", "Guard Log"}); err != nil {
		t.Fatal(err)
	}
	beforeActivities := len(mustActivities(t, c))
	err := CmdLog([]string{"--kind", "verify", "--summary", "must not land", "--actor", "hermes:agent"})
	if err == nil || !strings.Contains(err.Error(), "Actor/alice/hermes") {
		t.Fatalf("log bare guard: %v", err)
	}
	if len(mustActivities(t, c)) != beforeActivities {
		t.Fatal("guarded log wrote an activity")
	}
}

func mustSessions(t *testing.T, c *Client) []Session {
	t.Helper()
	ss, err := c.Sessions()
	if err != nil {
		t.Fatal(err)
	}
	return ss
}

func mustActivities(t *testing.T, c *Client) []Activity {
	t.Helper()
	acts, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	return acts
}

func TestLinkRejectsModelUsageSubject(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog test", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
		{"@type": "Session", "@id": "Session/one", "actor": "Actor/jamie", "started_at": nowUTC()},
		{"@type": "Session", "@id": "Session/two", "actor": "Actor/jamie", "started_at": nowUTC()},
		{"@type": "Provider", "@id": "Provider/openai", "name": "OpenAI"},
		{"@type": "Model", "@id": "Model/openai/gpt-4", "name": "GPT-4", "provider": "Provider/openai"},
		{"@type": "ModelUsage", "@id": "ModelUsage/u1", "model": "Model/openai/gpt-4",
			"session": "Session/one", "at": nowUTC()},
	}
	if _, err := c.Post(docs, "tester", "seed usage", false); err != nil {
		t.Fatal(err)
	}
	before, _, _ := c.GetOne("ModelUsage/u1")
	_, err := ApplyLink(c, "ModelUsage/u1", "session", "Session/two", "tester")
	if err == nil || err.Error() != "ModelUsage is not a valid link subject" {
		t.Fatalf("ModelUsage subject must be rejected clearly, got %v", err)
	}
	if !errors.Is(err, ErrInvalidSubject) {
		t.Fatalf("ModelUsage subject error must match ErrInvalidSubject, got %v", err)
	}
	after, _, _ := c.GetOne("ModelUsage/u1")
	if !reflect.DeepEqual(before, after) {
		t.Fatalf("rejected link mutated ModelUsage: before=%v after=%v", before, after)
	}
}

// Keep encoding/json linked in this test file's imports: the CLI result is
// a JSON contract and the checks below pin its required fields.
func TestRemintResultJSONShape(t *testing.T) {
	res := RemintResult{From: "Actor/hermes", To: "Actor/jamie/hermes", Sessions: 1,
		Activities: 2, Actors: 3, IdentityEntries: 4, StateFile: true, DryRun: true}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"from", "to", "sessions", "activities", "actors", "identity_entries", "state_file", "dry_run"} {
		if _, ok := m[key]; !ok {
			t.Fatalf("RemintResult JSON missing %q: %s", key, b)
		}
	}
}

// TestRemintCmdEndToEnd pins the CLI surface on top of the domain
// function: flag parsing, the JSON result shape (including the dry-run-only
// additive state_file_would_change field), a real apply through CmdActor,
// and the refusal of extra positional arguments.
func TestRemintCmdEndToEnd(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)

	// Dry run through the CLI: JSON result, would-change field, zero writes.
	var dry map[string]any
	out, err := captureStdoutErr(t, func() error {
		return CmdActor([]string{"remint", "--from", seed.Source, "--to", seed.Target, "--dry-run"})
	})
	if err != nil {
		t.Fatalf("remint --dry-run: %v (%q)", err, out)
	}
	if err := json.Unmarshal([]byte(out), &dry); err != nil {
		t.Fatalf("remint --dry-run output must be JSON: %v (%q)", err, out)
	}
	if dry["from"] != seed.Source || dry["to"] != seed.Target || dry["dry_run"] != true {
		t.Fatalf("dry-run identity: %v", dry)
	}
	if _, ok := dry["state_file_would_change"]; !ok {
		t.Fatalf("dry run must expose state_file_would_change: %v", dry)
	}
	if _, found, _ := c.GetOne(seed.Source); !found {
		t.Fatal("dry run must not delete the source actor")
	}

	// Apply through the CLI: same stable fields, no dry-run-only field.
	var applied map[string]any
	out, err = captureStdoutErr(t, func() error {
		return CmdActor([]string{"remint", "--from", seed.Source, "--to", seed.Target})
	})
	if err != nil {
		t.Fatalf("remint apply: %v (%q)", err, out)
	}
	if err := json.Unmarshal([]byte(out), &applied); err != nil {
		t.Fatalf("remint output must be JSON: %v (%q)", err, out)
	}
	if applied["from"] != seed.Source || applied["to"] != seed.Target || applied["dry_run"] != false {
		t.Fatalf("apply identity: %v", applied)
	}
	if _, ok := applied["state_file_would_change"]; ok {
		t.Fatalf("apply must not expose the dry-run-only field: %v", applied)
	}
	if applied["state_file"] != true {
		t.Fatalf("apply must report the repaired state file: %v", applied)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("apply must delete the source actor")
	}
	if _, found, _ := c.GetOne(seed.Target); !found {
		t.Fatal("apply must create the target actor")
	}

	// Extra positional arguments are refused with a usage error.
	if err := CmdActor([]string{"remint", "--from", seed.Source, "--to", seed.Target, "extra"}); err == nil {
		t.Fatal("extra positional arguments must be refused")
	}
}

// --- review hardening (test-only): the five re-mint track gaps ------------------

// The independent review passed the re-mint track with zero findings and
// named five test gaps; the tests below close exactly those. They touch
// only the frozen production surface — the handle-resolved first-apply
// state match and the handle-resolved idempotent repair are already
// pinned by TestRemintActorGoldenPath and TestRemintActorSourceAbsentStateRepair
// and are not duplicated here.

// TestRemintActorFirstApplyStateRecognition pins the first-apply state
// recognition spellings (spec §3.2, re-mint step 4): the state `actor`
// matches when it resolves to the source against the PRE-remint graph —
// the bare slug and the exact source id, not only a handle. A match is
// rewritten to the --to id while every other state field is preserved.
func TestRemintActorFirstApplyStateRecognition(t *testing.T) {
	cases := []struct {
		name  string
		actor string
	}{
		{name: "bare slug", actor: "hermes"},
		{name: "exact source id", actor: "Actor/hermes"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupCmdDB(t)
			c := NewClient(LoadConfig())
			seed := seedRemintGraph(t, c)
			st := remintState(t)
			st.Actor = tc.actor
			if err := WriteState(st); err != nil {
				t.Fatal(err)
			}

			res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
			if err != nil {
				t.Fatalf("first apply must recognize state actor %q: %v", tc.actor, err)
			}
			if !res.StateFile {
				t.Fatalf("state actor %q must be recognized and repaired: %+v", tc.actor, res)
			}
			if _, found, _ := c.GetOne(seed.Source); found {
				t.Fatal("first apply must delete the source actor")
			}
			if _, found, _ := c.GetOne(seed.Target); !found {
				t.Fatal("first apply must create the target actor")
			}
			after := remintState(t)
			if after.Actor != seed.Target {
				t.Fatalf("state actor = %q, want target %q", after.Actor, seed.Target)
			}
			if after.SessionID != st.SessionID || after.Project != st.Project ||
				after.ProjectID != st.ProjectID || after.LastActivityID != st.LastActivityID ||
				after.Ended != st.Ended {
				t.Fatalf("state rewrite must preserve every other field: %+v", after)
			}
		})
	}
}

// TestRemintActorBareStateMatchPrecedesBareAgentGuard pins the spec's
// ordering parenthetical: the first apply recognizes a BARE slug state
// entry even though that same bare spelling, declared as an agent, is
// the exact shape the bare-agent guard targets. The match is computed
// against the pre-remint graph before the guard can reject that
// declaration; the closing contrast proves the guard really is armed for
// this spelling the moment the re-mint has removed the legacy actor.
func TestRemintActorBareStateMatchPrecedesBareAgentGuard(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	// Arm the guard: a second owner's qualified agent with the same final
	// slug exists alongside the still-present legacy source (mixed
	// pre-remint state).
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/kid", "name": "Kid", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/kid/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/kid"},
	}, "tester", "arm bare-agent guard", false); err != nil {
		t.Fatal(err)
	}
	st := remintState(t)
	st.Actor = "hermes" // the bare spelling the guard would refuse
	if err := WriteState(st); err != nil {
		t.Fatal(err)
	}

	res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err != nil {
		t.Fatalf("bare state spelling must be recognized on the first apply: %v", err)
	}
	if !res.StateFile {
		t.Fatalf("bare state spelling must be repaired: %+v", res)
	}
	if after := remintState(t); after.Actor != seed.Target {
		t.Fatalf("state actor = %q, want target %q", after.Actor, seed.Target)
	}

	// Contrast: after the apply the legacy actor no longer resolves, so
	// the SAME bare spelling as an agent-typed declaration is refused by
	// the bare-agent guard — the state match above ran before the guard
	// could reject that declaration.
	_, err = EnsureActor(c, "hermes", "agent")
	if err == nil || !strings.Contains(err.Error(), "Actor/jamie/hermes") ||
		!strings.Contains(err.Error(), "Actor/kid/hermes") {
		t.Fatalf("post-remint bare declaration must be guard-refused, got %v", err)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("guard contrast must not recreate the legacy actor")
	}
}

// TestRemintActorNonMatchingStateLeftUntouched pins the other half of the
// state recognition rule: a state entry that does not resolve to the
// source neither blocks the apply nor is rewritten. The graph rewrite
// proceeds, no error is raised about the state, and the state file is
// left byte-identical.
func TestRemintActorNonMatchingStateLeftUntouched(t *testing.T) {
	attachKidHandle := func(t *testing.T, c *Client, seed remintSeed) {
		t.Helper()
		entryID := IdentityEntryID(seed.Child, "kid", "local")
		if _, err := c.Post([]map[string]any{
			{"@type": "IdentityEntry", "@id": entryID, "handle": "kid", "context": "local"},
		}, "tester", "seed other-actor handle", false); err != nil {
			t.Fatal(err)
		}
		child, _, _ := c.GetOne(seed.Child)
		child["identities"] = []string{entryID}
		if err := c.Replace(child, "tester", "attach handle"); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name       string
		stateActor string
		setup      func(*testing.T, *Client, remintSeed)
	}{
		{name: "handle resolving to a different actor", stateActor: "kid", setup: attachKidHandle},
		{name: "bare slug resolving to a different actor", stateActor: "child"},
		{name: "exact id of a different actor", stateActor: "Actor/child"},
		{name: "bare slug resolving to nothing", stateActor: "stranger"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupCmdDB(t)
			c := NewClient(LoadConfig())
			seed := seedRemintGraph(t, c)
			if tc.setup != nil {
				tc.setup(t, c, seed)
			}
			remintAssertStateLeftUntouched(t, c, seed, tc.stateActor)
		})
	}
}

// remintAssertStateLeftUntouched rewrites the state `actor` to a
// non-matching spelling, applies the re-mint, and asserts the apply
// succeeds and rewrites the graph while the state file stays untouched.
func remintAssertStateLeftUntouched(t *testing.T, c *Client, seed remintSeed, stateActor string) {
	t.Helper()
	st := remintState(t)
	st.Actor = stateActor
	if err := WriteState(st); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}

	res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err != nil {
		t.Fatalf("non-matching state entry %q must not fail the apply: %v", stateActor, err)
	}
	if res.StateFile {
		t.Fatalf("non-matching state entry must not be reported as a state change: %+v", res)
	}
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("apply must still delete the source actor")
	}
	if _, found, _ := c.GetOne(seed.Target); !found {
		t.Fatal("apply must still create the target actor")
	}
	after, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatalf("non-matching state entry must be left untouched:\nbefore %s\nafter %s", before, after)
	}
	if got := remintState(t); got.Actor != stateActor {
		t.Fatalf("state actor = %q, want unchanged %q", got.Actor, stateActor)
	}
}

// TestRemintActorStateWriteFailureAfterGraphCommit pins the post-commit
// state failure contract: a state write that fails after the atomic
// graph commit is reported as a state failure with the graph rewrite
// explicitly named as succeeded, and re-running the same --from/--to is
// the idempotent repair. The write failure is simulated by making the
// working directory read-only: ReadState still sees the state file and
// the graph transaction is unaffected, while WriteState's atomic
// temp-file rename write (os.CreateTemp in ".") fails after the commit.
// (A directory at the StateFile path would fail the state READ inside
// RemintActor before any write — a different, pre-commit failure.)
func TestRemintActorStateWriteFailureAfterGraphCommit(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seed := seedRemintGraph(t, c)
	beforeState, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.Chmod(".", 0o555); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chmod(".", 0o700) }()

	_, err = RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err == nil {
		t.Fatal("a state-file write failure must be reported")
	}
	for _, frag := range []string{"graph commit succeeded", StateFile,
		"re-run the same command to repair the state file"} {
		if !strings.Contains(err.Error(), frag) {
			t.Fatalf("state failure must be reported distinctly (want %q), got: %v", frag, err)
		}
	}
	// The graph commit really did land — the source is gone and the
	// target exists; the failure did not roll the rewrite back.
	if _, found, _ := c.GetOne(seed.Source); found {
		t.Fatal("the graph rewrite must have committed (source deleted)")
	}
	if _, found, _ := c.GetOne(seed.Target); !found {
		t.Fatal("the graph rewrite must have committed (target created)")
	}
	afterState, err := os.ReadFile(StateFile)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterState) != string(beforeState) {
		t.Fatalf("the failed state write changed the file:\nbefore %s\nafter %s", beforeState, afterState)
	}

	// Remove the failure and re-run the SAME --from/--to: the source is
	// now absent, so this is the idempotent repair path, and the state
	// file is repaired to the target id.
	if err := os.Chmod(".", 0o700); err != nil {
		t.Fatal(err)
	}
	beforeCommits := len(commitLog(t, c))
	res, err := RemintActor(c, RemintInput{From: seed.Source, To: seed.Target})
	if err != nil {
		t.Fatalf("re-run must repair the state file: %v", err)
	}
	if res.Sessions != 0 || res.Activities != 0 || res.Actors != 0 || res.IdentityEntries != 0 {
		t.Fatalf("repair re-run must report no graph changes: %+v", res)
	}
	if !res.StateFile {
		t.Fatalf("repair re-run must report the state repair: %+v", res)
	}
	if got := len(commitLog(t, c)); got != beforeCommits {
		t.Fatalf("repair re-run wrote a graph commit: %d -> %d", beforeCommits, got)
	}
	st := remintState(t)
	if st.Actor != seed.Target {
		t.Fatalf("repaired state actor = %q, want %q", st.Actor, seed.Target)
	}
	if st.SessionID != seed.Session || st.Project != "Remint Project" ||
		st.ProjectID != "Project/remint-project" || st.LastActivityID != seed.Activity || !st.Ended {
		t.Fatalf("repair must preserve every other state field: %+v", st)
	}
}

// TestRemintActorDryRunRefusals pins the refusal half of "a dry-run
// performs all reads/validation": the target-collision refusal and the
// malformed-target parse error both surface on a dry run, and NOTHING is
// written — no graph commit, no state-file change.
func TestRemintActorDryRunRefusals(t *testing.T) {
	t.Run("target collision refuses with zero writes", func(t *testing.T) {
		setupCmdDB(t)
		c := NewClient(LoadConfig())
		seed := seedRemintGraph(t, c)
		if _, err := c.Post([]map[string]any{
			{"@type": "Actor", "@id": seed.Target, "name": "already here", "actor_type": "agent",
				"operated_by": seed.Owner},
		}, "tester", "target collision", false); err != nil {
			t.Fatal(err)
		}
		beforeCommits := len(commitLog(t, c))
		beforeState, err := os.ReadFile(StateFile)
		if err != nil {
			t.Fatal(err)
		}

		_, err = RemintActor(c, RemintInput{From: seed.Source, To: seed.Target, DryRun: true})
		if err == nil || !strings.Contains(strings.ToLower(err.Error()), "collision") {
			t.Fatalf("dry-run target collision must be refused, got %v", err)
		}
		if got := len(commitLog(t, c)); got != beforeCommits {
			t.Fatalf("dry-run collision wrote a commit: %d -> %d", beforeCommits, got)
		}
		if _, found, _ := c.GetOne(seed.Source); !found {
			t.Fatal("dry-run collision deleted the source")
		}
		afterTarget, _, _ := c.GetOne(seed.Target)
		if str(afterTarget, "name") != "already here" {
			t.Fatalf("dry-run collision overwrote the target: %v", afterTarget)
		}
		afterState, err := os.ReadFile(StateFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(afterState) != string(beforeState) {
			t.Fatal("dry-run collision rewrote the state file")
		}
	})

	t.Run("malformed target shape refuses with zero writes", func(t *testing.T) {
		for _, to := range []string{"Actor/jamie", "Actor/jamie/hermes/extra"} {
			t.Run("to "+to, func(t *testing.T) {
				setupCmdDB(t)
				c := NewClient(LoadConfig())
				seed := seedRemintGraph(t, c)
				beforeCommits := len(commitLog(t, c))
				beforeState, err := os.ReadFile(StateFile)
				if err != nil {
					t.Fatal(err)
				}

				_, err = RemintActor(c, RemintInput{From: seed.Source, To: to, DryRun: true})
				if err == nil || !strings.Contains(err.Error(), "owner-qualified") {
					t.Fatalf("malformed dry-run target must be refused, got %v", err)
				}
				if got := len(commitLog(t, c)); got != beforeCommits {
					t.Fatalf("malformed dry-run wrote a commit: %d -> %d", beforeCommits, got)
				}
				if _, found, _ := c.GetOne(seed.Source); !found {
					t.Fatal("malformed dry-run deleted the source")
				}
				afterState, err := os.ReadFile(StateFile)
				if err != nil {
					t.Fatal(err)
				}
				if string(afterState) != string(beforeState) {
					t.Fatal("malformed dry-run rewrote the state file")
				}
			})
		}
	})
}

// TestBareAgentGuardLegacyStillExistingResolves pins the guard's scope:
// the refusal fires only when NO legacy unqualified Actor/<slug> exists.
// In the mixed pre-remint state — a legacy agent still present alongside
// owner-qualified agents with the same final slug — bare and exact
// agent-typed declarations RESOLVE to the existing legacy actor
// (ensureActor/create path) instead of being refused; the guard is not a
// blanket ban on the legacy spelling.
func TestBareAgentGuardLegacyStillExistingResolves(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	docs := []map[string]any{
		{"@type": "Actor", "@id": "Actor/alice", "name": "Alice", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/alice/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/alice"},
		{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "hermes", "actor_type": "agent",
			"operated_by": "Actor/jamie"},
		{"@type": "Actor", "@id": "Actor/hermes", "name": "Hermes", "actor_type": "agent"},
	}
	if _, err := c.Post(docs, "tester", "seed mixed pre-remint graph", false); err != nil {
		t.Fatal(err)
	}
	before := len(commitLog(t, c))

	// Both guarded spellings resolve onto the existing legacy actor — no
	// refusal, no write.
	for _, name := range []string{"hermes", "Actor/hermes"} {
		id, err := EnsureActor(c, name, "agent")
		if err != nil || id != "Actor/hermes" {
			t.Fatalf("EnsureActor(%q, agent) must resolve to the existing legacy actor, got id=%q err=%v",
				name, id, err)
		}
	}

	// The write-batch path shares ensureActor and resolves the same way:
	// nothing queued, nothing written.
	b := newWriteBatch(c)
	id, err := b.addActor("hermes", "agent")
	if err != nil || id != "Actor/hermes" {
		t.Fatalf("writeBatch.addActor must resolve the existing legacy actor, got id=%q err=%v", id, err)
	}
	if len(b.docs) != 0 {
		t.Fatalf("resolution must not queue a write, got %d docs", len(b.docs))
	}
	if got := len(commitLog(t, c)); got != before {
		t.Fatalf("resolution must not write a commit: %d -> %d", before, got)
	}
}
