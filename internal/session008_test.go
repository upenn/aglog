package internal

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// Task 3 — session-start migration-008 dual write. These tests use
// --actor-type human or owner-qualified agents so they do not depend on
// the later bare-agent guard.

func task3SessionStart(t *testing.T, args ...string) State {
	t.Helper()
	if err := CmdSession(append([]string{"start"}, args...)); err != nil {
		t.Fatalf("session start %v: %v", args, err)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state after session start: found=%v err=%v", found, err)
	}
	return st
}

func task3SessionDoc(t *testing.T, c *Client, id string) map[string]any {
	t.Helper()
	doc, found, err := c.GetOne(id)
	if err != nil || !found {
		t.Fatalf("GetOne(%s): found=%v err=%v", id, found, err)
	}
	return doc
}

func task3SessionCount(t *testing.T, c *Client, typ string) int {
	t.Helper()
	docs, err := c.List(typ)
	if err != nil {
		t.Fatalf("List(%s): %v", typ, err)
	}
	return len(docs)
}

func TestTask3Session008DualWriteAndLegacy(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Dual Write Owner")
	before := len(commitLog(t, c))
	st := task3SessionStart(t, "--actor", "alice/hermes", "--project", "Dual Write",
		"--model", "GPT-4", "--provider", "OpenAI",
		"--provider-endpoint", "  https://api.openai.com/v1  ",
		"--provider-kind", "cloud", "--reasoning-level", " high ")
	if got := len(commitLog(t, c)) - before; got != 1 {
		t.Fatalf("session start must be one transaction, got %d commits", got)
	}

	sdoc := task3SessionDoc(t, c, st.SessionID)
	if str(sdoc, "model") != "GPT-4" || str(sdoc, "provider") != "OpenAI" {
		t.Fatalf("legacy session telemetry lost: %v", sdoc)
	}
	pdoc := task3SessionDoc(t, c, "Provider/openai")
	if str(pdoc, "name") != "OpenAI" || str(pdoc, "endpoint") != "https://api.openai.com/v1" || str(pdoc, "kind") != "cloud" {
		t.Fatalf("provider upsert wrong: %v", pdoc)
	}
	mdoc := task3SessionDoc(t, c, "Model/openai/gpt-4")
	if str(mdoc, "name") != "GPT-4" || str(mdoc, "provider") != "Provider/openai" {
		t.Fatalf("model upsert wrong: %v", mdoc)
	}
	hdoc := task3SessionDoc(t, c, "AgentHarness/hermes")
	if str(hdoc, "name") != "hermes" {
		t.Fatalf("derived harness wrong: %v", hdoc)
	}
	adoc := task3SessionDoc(t, c, "Actor/alice/hermes")
	if str(adoc, "instance_of") != "AgentHarness/hermes" {
		t.Fatalf("actor instance_of wrong: %v", adoc)
	}

	usages, err := c.ModelUsages()
	if err != nil {
		t.Fatal(err)
	}
	if len(usages) != 1 {
		t.Fatalf("want exactly one session-level usage, got %d", len(usages))
	}
	u := usages[0]
	if !strings.HasPrefix(u.ID(), "ModelUsage/") || u.ModelID() != "Model/openai/gpt-4" ||
		u.SessionID() != st.SessionID || u.At() != str(sdoc, "started_at") {
		t.Fatalf("session-level usage identity wrong: %+v", u)
	}
	if u.ReasoningLevel() != "high" {
		t.Fatalf("reasoning_level must be trimmed and stored, got %q", u.ReasoningLevel())
	}
	if u.ActivityID() != "" {
		t.Fatalf("session-level usage must have no activity, got %q", u.ActivityID())
	}
	if _, ok := u.Raw()["activity"]; ok {
		t.Fatalf("session-level usage must omit activity: %v", u.Raw())
	}
}

func TestTask3Session008ProviderOnlyAndModelOnlyLegacy(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())

	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Provider Only", "--provider", "Solo")
	sdoc := task3SessionDoc(t, c, st.SessionID)
	if str(sdoc, "provider") != "Solo" {
		t.Fatalf("provider-only must still populate legacy Session.provider: %v", sdoc)
	}
	if _, ok := sdoc["model"]; ok {
		t.Fatalf("provider-only must not invent Session.model: %v", sdoc)
	}
	if task3SessionCount(t, c, "Provider") != 1 || task3SessionCount(t, c, "Model") != 0 || task3SessionCount(t, c, "ModelUsage") != 0 {
		t.Fatalf("provider-only must upsert Provider only (providers=%d models=%d usages=%d)",
			task3SessionCount(t, c, "Provider"), task3SessionCount(t, c, "Model"), task3SessionCount(t, c, "ModelUsage"))
	}

	st2 := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Model Only", "--model", "Legacy Model")
	sdoc2 := task3SessionDoc(t, c, st2.SessionID)
	if str(sdoc2, "model") != "Legacy Model" {
		t.Fatalf("model-only must stay in legacy Session.model: %v", sdoc2)
	}
	if _, ok := sdoc2["provider"]; ok {
		t.Fatalf("model-only must not invent Session.provider: %v", sdoc2)
	}
	if task3SessionCount(t, c, "Model") != 0 || task3SessionCount(t, c, "ModelUsage") != 0 {
		t.Fatalf("model without provider must not create Model/ModelUsage (models=%d usages=%d)",
			task3SessionCount(t, c, "Model"), task3SessionCount(t, c, "ModelUsage"))
	}
}

func TestTask3Session008ValidationLeavesZeroWrites(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	baselineCommits := len(commitLog(t, c))
	baselineSessions := task3SessionCount(t, c, "Session")
	baselineProviders := task3SessionCount(t, c, "Provider")
	baselineModels := task3SessionCount(t, c, "Model")
	baselineUsages := task3SessionCount(t, c, "ModelUsage")

	assertNoWrites := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected validation error", label)
		}
		if got := len(commitLog(t, c)); got != baselineCommits {
			t.Fatalf("%s: validation error wrote a commit: %d -> %d", label, baselineCommits, got)
		}
		if task3SessionCount(t, c, "Session") != baselineSessions ||
			task3SessionCount(t, c, "Provider") != baselineProviders ||
			task3SessionCount(t, c, "Model") != baselineModels ||
			task3SessionCount(t, c, "ModelUsage") != baselineUsages {
			t.Fatalf("%s: validation error left partial documents", label)
		}
	}

	cases := []struct {
		label string
		args  []string
	}{
		{"reasoning without model/provider", []string{"--actor", "v1", "--project", "V1", "--reasoning-level", "high"}},
		{"reasoning with provider only", []string{"--actor", "v2", "--project", "V2", "--provider", "P", "--reasoning-level", "high"}},
		{"reasoning with model only", []string{"--actor", "v3", "--project", "V3", "--model", "M", "--reasoning-level", "high"}},
		{"endpoint without provider", []string{"--actor", "v4", "--project", "V4", "--provider-endpoint", "https://example.com"}},
		{"kind without provider", []string{"--actor", "v5", "--project", "V5", "--provider-kind", "cloud"}},
	}
	for _, tc := range cases {
		args := append([]string{}, tc.args...)
		args = append(args, "--actor-type", "human")
		assertNoWrites(tc.label, CmdSession(append([]string{"start"}, args...)))
	}

	invalidEndpoints := []string{
		"ftp://example.com", "//example.com/path", "/relative", "http://", "http:///path",
		"http://user:pass@example.com", "http://example.com?x=1", "http://example.com/path?x=1",
		"http://example.com/path#frag", "http://example.com/path?", "http://:8080",
		"not a url", "http://exa mple.com", "https://",
	}
	for _, ep := range invalidEndpoints {
		assertNoWrites("endpoint "+ep, CmdSession([]string{"start", "--actor", "v6", "--actor-type", "human", "--project", "V6",
			"--provider", "P", "--provider-endpoint", ep}))
	}

	// Human harness is rejected before any write.
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Human Harness")
	baselineCommits = len(commitLog(t, c))
	baselineSessions = task3SessionCount(t, c, "Session")
	err := CmdSession([]string{"start", "--actor", "alice", "--actor-type", "human",
		"--project", "Human Harness", "--harness", "nope"})
	if err == nil || !strings.Contains(err.Error(), "non-human") {
		t.Fatalf("human --harness must be rejected as non-human, got %v", err)
	}
	if got := len(commitLog(t, c)); got != baselineCommits {
		t.Fatalf("human harness wrote a commit: %d -> %d", baselineCommits, got)
	}
	if task3SessionCount(t, c, "Session") != baselineSessions {
		t.Fatal("human harness left a session behind")
	}
}

func TestTask3Session008EndpointValidationMatrix(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	valid := []struct{ raw, stored string }{
		{"https://example.com", "https://example.com"},
		{"  http://localhost:8080/v1  ", "http://localhost:8080/v1"},
		{"https://example.com/a/b", "https://example.com/a/b"},
		{"http://127.0.0.1:6364/x", "http://127.0.0.1:6364/x"},
	}
	for i, tc := range valid {
		provider := "P" + string(rune('a'+i))
		st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Endpoint "+provider,
			"--provider", provider, "--provider-endpoint", tc.raw)
		_ = st
		id, _ := ProviderID(provider)
		doc := task3SessionDoc(t, c, id)
		if str(doc, "endpoint") != tc.stored {
			t.Fatalf("endpoint %q stored as %q, want %q", tc.raw, str(doc, "endpoint"), tc.stored)
		}
	}
}

func TestTask3Session008HarnessBehavior(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())

	// Human owner; owner-qualified agent derives the last actor-id segment.
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Harness")
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Harness")
	adoc := task3SessionDoc(t, c, "Actor/alice/hermes")
	if str(adoc, "instance_of") != "AgentHarness/hermes" {
		t.Fatalf("derived instance_of wrong: %v", adoc)
	}
	if got := str(task3SessionDoc(t, c, "AgentHarness/hermes"), "name"); got != "hermes" {
		t.Fatalf("derived harness name = %q", got)
	}

	// Explicit harness updates instance_of; omitted harness preserves it.
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Harness", "--harness", "Claude Code")
	adoc = task3SessionDoc(t, c, "Actor/alice/hermes")
	if str(adoc, "instance_of") != "AgentHarness/claude-code" {
		t.Fatalf("explicit instance_of wrong: %v", adoc)
	}
	if got := str(task3SessionDoc(t, c, "AgentHarness/claude-code"), "name"); got != "Claude Code" {
		t.Fatalf("explicit harness name = %q", got)
	}
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Harness")
	adoc = task3SessionDoc(t, c, "Actor/alice/hermes")
	if str(adoc, "instance_of") != "AgentHarness/claude-code" {
		t.Fatalf("omitted harness must preserve instance_of: %v", adoc)
	}
	if got := str(task3SessionDoc(t, c, "AgentHarness/claude-code"), "name"); got != "Claude Code" {
		t.Fatalf("omitted harness must not rewrite the harness name: %q", got)
	}
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Harness", "--harness", "CLAUDE CODE")
	if got := str(task3SessionDoc(t, c, "AgentHarness/claude-code"), "name"); got != "CLAUDE CODE" {
		t.Fatalf("non-empty harness name must update display name, got %q", got)
	}

	// An existing actor whose final id segment cannot slug is an error
	// before any write; an explicit harness repairs it.
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/!!!", "name": "!!!", "actor_type": "agent"},
	}, "tester", "unsluggable actor", false); err != nil {
		t.Fatal(err)
	}
	beforeSessions := task3SessionCount(t, c, "Session")
	beforeCommits := len(commitLog(t, c))
	err := CmdSession([]string{"start", "--actor", "Actor/!!!", "--actor-type", "agent", "--project", "Bad Derive"})
	if err == nil || !strings.Contains(err.Error(), "empty slug") {
		t.Fatalf("unsluggable derived harness must fail, got %v", err)
	}
	if task3SessionCount(t, c, "Session") != beforeSessions || len(commitLog(t, c)) != beforeCommits {
		t.Fatal("unsluggable derivation must leave zero writes")
	}
	task3SessionStart(t, "--actor", "Actor/!!!", "--actor-type", "agent", "--project", "Rescued", "--harness", "Rescue")
	adoc = task3SessionDoc(t, c, "Actor/!!!")
	if str(adoc, "instance_of") != "AgentHarness/rescue" {
		t.Fatalf("explicit harness must repair the unsluggable actor: %v", adoc)
	}
}

func TestTask3Session008UpsertSemantics(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())

	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Upsert Owner")
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Upsert",
		"--provider", "Acme", "--model", "M One",
		"--provider-endpoint", "https://one.example.com", "--provider-kind", "cloud",
		"--harness", "H One")
	if got := str(task3SessionDoc(t, c, "Provider/acme"), "name"); got != "Acme" {
		t.Fatalf("provider name = %q", got)
	}

	// Same slug, new raw spelling: display name updates; omitted
	// endpoint/kind preserve their stored values.
	beforeCommits := len(commitLog(t, c))
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Upsert",
		"--provider", "ACME", "--model", "M ONE")
	if got := len(commitLog(t, c)) - beforeCommits; got != 1 {
		t.Fatalf("upsert session start must be one transaction, got %d commits", got)
	}
	pdoc := task3SessionDoc(t, c, "Provider/acme")
	if str(pdoc, "name") != "ACME" || str(pdoc, "endpoint") != "https://one.example.com" || str(pdoc, "kind") != "cloud" {
		t.Fatalf("provider merge semantics wrong: %v", pdoc)
	}
	mdoc := task3SessionDoc(t, c, "Model/acme/m-one")
	if str(mdoc, "name") != "M ONE" {
		t.Fatalf("model display name must update: %v", mdoc)
	}
	if got := str(task3SessionDoc(t, c, "AgentHarness/h-one"), "name"); got != "H One" {
		t.Fatalf("omitted harness must preserve stored name, got %q", got)
	}

	// Non-empty endpoint overwrites; kind stays preserved.
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Upsert",
		"--provider", "Acme", "--model", "M One", "--provider-endpoint", "https://two.example.com")
	pdoc = task3SessionDoc(t, c, "Provider/acme")
	if str(pdoc, "endpoint") != "https://two.example.com" || str(pdoc, "kind") != "cloud" {
		t.Fatalf("provider overwrite/preserve semantics wrong: %v", pdoc)
	}

	// Same model name under a different provider is a distinct Model.
	task3SessionStart(t, "--actor", "alice/hermes", "--project", "Upsert",
		"--provider", "Other", "--model", "M One")
	if task3SessionCount(t, c, "Model") != 2 {
		t.Fatalf("same model name under two providers must be two Models, got %d", task3SessionCount(t, c, "Model"))
	}
	if str(task3SessionDoc(t, c, "Model/other/m-one"), "provider") != "Provider/other" {
		t.Fatal("second provider's Model must reference its own provider")
	}
}

func TestTask3Session008UsageDistinctFromLegacy(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Legacy Distinction",
		"--provider", "P", "--model", "M")
	before := task3SessionDoc(t, c, st.SessionID)
	usagesBefore := task3SessionCount(t, c, "ModelUsage")

	out, err := captureStdoutErr(t, func() error {
		return CmdUsage([]string{"add", "--provider", "P", "--model", "M"})
	})
	if err != nil {
		t.Fatal(err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("usage output must be JSON: %v (%q)", err, out)
	}
	if payload["session"] != st.SessionID || payload["provider"] != "Provider/p" || payload["model"] != "Model/p/m" {
		t.Fatalf("usage resolution output wrong: %v", payload)
	}
	after := task3SessionDoc(t, c, st.SessionID)
	if str(after, "model") != str(before, "model") || str(after, "provider") != str(before, "provider") {
		t.Fatalf("usage add modified legacy Session telemetry: before=%v after=%v", before, after)
	}
	if task3SessionCount(t, c, "ModelUsage") != usagesBefore+1 {
		t.Fatalf("usage add must append exactly one ModelUsage")
	}
	if _, ok := after["model"]; !ok {
		t.Fatal("legacy model key disappeared")
	}
}

func TestTask3Session008RepositoryDriftSameTransaction(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Repo Drift",
		"--repo", "demo", "--repo-remote", "https://old.example.com/repo.git", "--repo-path", "/old")
	beforeCommits := len(commitLog(t, c))
	task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Repo Drift",
		"--repo", "demo", "--repo-remote", "https://new.example.com/repo.git", "--repo-path", "/new",
		"--provider", "P", "--model", "M")
	if got := len(commitLog(t, c)) - beforeCommits; got != 1 {
		t.Fatalf("repository drift + session-start upserts must share one transaction, got %d commits", got)
	}
	rdoc := task3SessionDoc(t, c, "Repository/demo")
	if str(rdoc, "remote") != "https://new.example.com/repo.git" || str(rdoc, "path") != "/new" {
		t.Fatalf("repository drift must ride the session-start upsert: %v", rdoc)
	}
}

// Ensure the sentinel shape stays reachable from the session-not-found
// path used by the shared runtime (guards against accidental error
// rewording in later refactors).
func TestTask3Session008SessionNotFoundSentinel(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	if err := requireSession(c, "Session/nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("requireSession must wrap ErrNotFound, got %v", err)
	}
}
