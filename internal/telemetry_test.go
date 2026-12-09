package internal

// Task 18f — research-telemetry schema gaps (Gaps 1–4). Red-first tests for
// the additive optional schema fields (Session model/provider/parent,
// Activity outcome, Artifact commit), the typed model round-trips, the
// session/log CLI flags, and the AglogQuery v2 upgrade live here and in
// review_test.go / repository_test.go / serve_test.go (fixture corpus).

import (
	"errors"
	"strings"
	"testing"
)

// --- Schema shape (pure) ---

// TestSchemaTelemetryFields pins the three telemetry field groups in the
// canonical schema, all OPTIONAL so every existing document stays valid.
func TestSchemaTelemetryFields(t *testing.T) {
	docs := SchemaDocs()
	classes := 0
	for _, d := range docs {
		if typeOf(d) == "Class" {
			classes++
		}
	}
	if classes != 16 {
		t.Fatalf("schema must carry 16 classes (12 + migration 008's Provider/Model/ModelUsage/AgentHarness), got %d", classes)
	}
	sess := findClass(t, docs, "Session")
	if got := sess["model"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Session.model must be Optional xsd:string, got %v", got)
	}
	if got := sess["provider"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Session.provider must be Optional xsd:string, got %v", got)
	}
	if got := sess["parent"]; !isOptional(got, "Session") {
		t.Fatalf("Session.parent must be Optional Session (delegation edge), got %v", got)
	}
	act := findClass(t, docs, "Activity")
	if got := act["outcome"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Activity.outcome must be Optional xsd:string, got %v", got)
	}
	art := findClass(t, docs, "Artifact")
	if got := art["commit"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Artifact.commit must be Optional xsd:string, got %v", got)
	}
}

// --- Typed model round-trips ---

func TestSessionTelemetryRoundTrip(t *testing.T) {
	s := parseSession(map[string]any{"@id": "Session/s1", "actor": "Actor/hermes",
		"model": "gpt-5.3", "provider": "litellm", "parent": "Session/s0"})
	if s.Model() != "gpt-5.3" || s.Provider() != "litellm" || s.ParentID() != "Session/s0" {
		t.Fatalf("parse lost telemetry fields: %+v", s)
	}
	raw := s.Raw()
	if str(raw, "model") != "gpt-5.3" || str(raw, "provider") != "litellm" || str(raw, "parent") != "Session/s0" {
		t.Fatalf("Raw round-trip lost telemetry fields: %v", raw)
	}
	// empty optionals stay absent from Raw (same contract as every other field)
	bare := parseSession(map[string]any{"@id": "Session/s2", "actor": "Actor/hermes"})
	for _, k := range []string{"model", "provider", "parent"} {
		if _, ok := bare.Raw()[k]; ok {
			t.Fatalf("empty optional %q leaked into Raw()", k)
		}
	}
}

func TestActivityOutcomeRoundTrip(t *testing.T) {
	a := parseActivity(map[string]any{"@id": "Activity/a1", "kind": "verify", "summary": "s",
		"at": "2026-12-01T10:00:00Z", "session": "Session/s1", "outcome": "failed",
		"mentions": []any{}, "produced": []any{}})
	if a.Outcome() != "failed" {
		t.Fatalf("parse lost outcome: %+v", a)
	}
	if str(a.Raw(), "outcome") != "failed" {
		t.Fatalf("Raw round-trip lost outcome: %v", a.Raw())
	}
	bare := parseActivity(map[string]any{"@id": "Activity/a2", "kind": "fix", "summary": "s",
		"at": "2026-12-01T10:00:00Z", "session": "Session/s1"})
	if _, ok := bare.Raw()["outcome"]; ok {
		t.Fatal("empty optional outcome leaked into Raw()")
	}
}

func TestArtifactCommitRoundTrip(t *testing.T) {
	art := parseArtifact(map[string]any{"@id": "Artifact/x", "locator": "64a61b1", "commit": "64a61b1"})
	if art.Commit() != "64a61b1" {
		t.Fatalf("parse lost commit: %+v", art)
	}
	if str(art.Raw(), "commit") != "64a61b1" {
		t.Fatalf("Raw round-trip lost commit: %v", art.Raw())
	}
	bare := parseArtifact(map[string]any{"@id": "Artifact/y", "locator": "y"})
	if _, ok := bare.Raw()["commit"]; ok {
		t.Fatal("empty optional commit leaked into Raw()")
	}
}

// --- Schema apply live: idempotence + optionality ---

// TestSchemaTelemetryApplyLive re-verifies schema idempotence with the
// telemetry fields on a live throwaway DB (double-init), pins the
// optionality contract in BOTH directions: pre-18f-shaped documents (no new
// fields) stay valid inserts, and the new fields accept values — including
// the Session→Session parent edge.
func TestSchemaTelemetryApplyLive(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog test", "throwaway"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatalf("schema re-apply (PUT path) failed: %v", err)
	}
	// legacy-shaped documents (no model/provider/parent/outcome/commit)
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/legacy", "name": "legacy"},
		{"@type": "Session", "@id": "Session/legacy", "actor": "Actor/hermes",
			"project": "Project/legacy", "started_at": "2026-12-01T10:00:00Z"},
		{"@type": "Activity", "@id": "Activity/legacy", "kind": "fix", "summary": "s",
			"at": "2026-12-01T10:00:00Z", "session": "Session/legacy",
			"mentions": []any{}, "produced": []any{}},
		{"@type": "Artifact", "@id": "Artifact/legacy", "locator": "old.csv", "at": "2026-12-01T10:00:00Z"},
	}, "tester", "legacy shapes", false); err != nil {
		t.Fatalf("legacy-shaped documents rejected under the telemetry schema: %v", err)
	}
	// the new optional fields accept values, parent edge included
	if _, err := c.Post([]map[string]any{
		{"@type": "Session", "@id": "Session/child", "actor": "Actor/hermes",
			"project": "Project/legacy", "model": "gpt-5.3", "provider": "litellm",
			"parent": "Session/legacy", "started_at": "2026-12-01T11:00:00Z"},
		{"@type": "Activity", "@id": "Activity/outcomed", "kind": "verify", "summary": "s",
			"at": "2026-12-01T11:00:00Z", "session": "Session/child", "outcome": "ok",
			"mentions": []any{}, "produced": []any{}},
		{"@type": "Artifact", "@id": "Artifact/pinned", "locator": "bce1e45", "commit": "bce1e45",
			"at": "2026-12-01T11:00:00Z"},
	}, "tester", "telemetry fields", false); err != nil {
		t.Fatalf("telemetry-shaped documents rejected: %v", err)
	}
}

// --- CLI: session start --model/--provider/--parent-session ---

// TestSessionStartTelemetry pins the session telemetry flags: model/provider
// land on the session; --parent-session accepts a BARE or Session/-prefixed
// id of an EXISTING session and mints the parent edge; a missing parent is
// the standard not-found error shape AND mints no session; absent flags
// leave the document shape unchanged.
func TestSessionStartTelemetry(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Telemetry One",
		"--model", "gpt-5.3", "--provider", "litellm"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	doc, found, err := c.GetOne(st.SessionID)
	if err != nil || !found {
		t.Fatalf("session missing: %v %v", found, err)
	}
	if str(doc, "model") != "gpt-5.3" || str(doc, "provider") != "litellm" {
		t.Fatalf("model/provider not recorded on the session: %v", doc)
	}

	// BARE parent id (no Session/ prefix) resolves to the Session/ edge
	bare := strings.TrimPrefix(st.SessionID, "Session/")
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Telemetry Two",
		"--parent-session", bare}); err != nil {
		t.Fatal(err)
	}
	st2, _, _ := ReadState()
	doc2, _, _ := c.GetOne(st2.SessionID)
	if str(doc2, "parent") != st.SessionID {
		t.Fatalf("bare parent id must resolve to %s, got: %v", st.SessionID, doc2)
	}

	// prefixed id is accepted too
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Telemetry Three",
		"--parent-session", st.SessionID}); err != nil {
		t.Fatal(err)
	}
	st3, _, _ := ReadState()
	doc3, _, _ := c.GetOne(st3.SessionID)
	if str(doc3, "parent") != st.SessionID {
		t.Fatalf("prefixed parent id must be accepted: %v", doc3)
	}

	// parent NOT found: the standard not-found shape, and NO session minted
	before, err := c.Sessions()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdSession([]string{"start", "--actor", "hermes", "--project", "Telemetry Four",
		"--parent-session", "Session/does-not-exist"})
	if !errors.Is(err, ErrNotFound) || err.Error() != "session Session/does-not-exist not found" {
		t.Fatalf("parent-not-found must be the standard not-found shape, got: %v", err)
	}
	after, err := c.Sessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("a failed --parent-session must mint no session: %d -> %d", len(before), len(after))
	}

	// absent flags = unchanged behavior: no model/provider/parent keys
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Telemetry Five"}); err != nil {
		t.Fatal(err)
	}
	st5, _, _ := ReadState()
	doc5, _, _ := c.GetOne(st5.SessionID)
	for _, k := range []string{"model", "provider", "parent"} {
		if _, ok := doc5[k]; ok {
			t.Fatalf("session without telemetry flags must carry no %q key: %v", k, doc5)
		}
	}
}

// --- CLI: log --outcome (whitelist, fail-before-DB) ---

func TestLogOutcome(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Outcome Test"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	if err := CmdLog([]string{"--kind", "verify", "--summary", "suite green", "--outcome", "ok"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	doc, _, _ := c.GetOne(st.LastActivityID)
	if str(doc, "outcome") != "ok" {
		t.Fatalf("outcome not recorded on the activity: %v", doc)
	}
	// every documented outcome stays accepted
	for _, o := range []string{"ok", "failed", "blocked"} {
		if err := CmdLog([]string{"--kind", "verify", "--summary", "o " + o, "--outcome", o}); err != nil {
			t.Fatalf("valid outcome %q rejected: %v", o, err)
		}
	}
	// invalid outcome fails BEFORE the DB: nothing recorded
	before, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdLog([]string{"--kind", "verify", "--summary", "bogus", "--outcome", "sideways"})
	if err == nil || !strings.Contains(err.Error(), "allowed") || !strings.Contains(err.Error(), "blocked") {
		t.Fatalf("invalid outcome must fail listing the whitelist, got: %v", err)
	}
	after, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("invalid outcome must not record an activity: %d -> %d", len(before), len(after))
	}
	// absent flag = unset
	if err := CmdLog([]string{"--kind", "document", "--summary", "no outcome"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ = ReadState()
	doc, _, _ = c.GetOne(st.LastActivityID)
	if _, ok := doc["outcome"]; ok {
		t.Fatalf("log without --outcome must carry no outcome key: %v", doc)
	}
}

// --- CLI: log --commit (auto-artifact; mix error; repository edge) ---

func TestLogCommit(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Commit Pin"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	// --commit --repo: ONE commit artifact (path=hash, commit=hash) with the
	// repository edge, produced by the activity.
	if err := CmdLog([]string{"--kind", "implement", "--summary", "atomic links (aglog@64a61b1)",
		"--commit", "64a61b1", "--repo", "aglog"}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	act, _, _ := c.GetOne(st.LastActivityID)
	produced := idList(act, "produced")
	if len(produced) != 1 || produced[0] != ArtifactID("64a61b1") {
		t.Fatalf("--commit must produce exactly one commit artifact %s, got: %v", ArtifactID("64a61b1"), produced)
	}
	art, found, err := c.GetOne(ArtifactID("64a61b1"))
	if err != nil || !found {
		t.Fatalf("commit artifact missing: %v %v", found, err)
	}
	if str(art, "locator") != "64a61b1" || str(art, "commit") != "64a61b1" {
		t.Fatalf("commit artifact must pin locator=hash commit=hash: %v", art)
	}
	if str(art, "repository") != "Repository/aglog" {
		t.Fatalf("--commit --repo must attach the repository edge: %v", art)
	}
	// --commit alone: artifact pinned, no repository key
	if err := CmdLog([]string{"--kind", "document", "--summary", "pin only",
		"--commit", "bce1e45"}); err != nil {
		t.Fatal(err)
	}
	art2, _, _ := c.GetOne(ArtifactID("bce1e45"))
	if str(art2, "commit") != "bce1e45" {
		t.Fatalf("commit not pinned: %v", art2)
	}
	if _, ok := art2["repository"]; ok {
		t.Fatalf("--commit without --repo must carry no repository key: %v", art2)
	}
	// --commit together with --artifacts: usage error, nothing recorded
	before, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdLog([]string{"--kind", "implement", "--summary", "mix", "--commit", "abc1234",
		"--artifacts", "file.txt"})
	if err == nil || !strings.Contains(err.Error(), "--commit") {
		t.Fatalf("--commit with --artifacts must be a usage error, got: %v", err)
	}
	after, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("usage error must not record an activity: %d -> %d", len(before), len(after))
	}
	if _, found, _ := c.GetOne(ArtifactID("file.txt")); found {
		t.Fatal("usage error must not ensure file artifacts")
	}
}
