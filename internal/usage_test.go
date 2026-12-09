package internal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Task 3 — `aglog usage add` runtime write surface. Session setup uses
// a human actor unless explicitly testing legacy Session telemetry, so
// session-level ModelUsage rows do not obscure usage assertions.

func task3UsageAdd(t *testing.T, args ...string) map[string]any {
	t.Helper()
	out, err := captureStdoutErr(t, func() error {
		return CmdUsage(append([]string{"add"}, args...))
	})
	if err != nil {
		t.Fatalf("usage add %v: %v", args, err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(out), &payload); err != nil {
		t.Fatalf("usage add output must be JSON: %v (%q)", err, out)
	}
	return payload
}

func task3UsageCount(t *testing.T, c *Client, typ string) int {
	t.Helper()
	docs, err := c.List(typ)
	if err != nil {
		t.Fatalf("List(%s): %v", typ, err)
	}
	return len(docs)
}

func task3UsageHumanSession(t *testing.T, project string) State {
	t.Helper()
	return task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", project)
}

func TestTask3UsageAddResolvesAndLeavesLegacy(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3SessionStart(t, "--actor", "alice", "--actor-type", "human", "--project", "Usage Legacy",
		"--provider", "LegacyP", "--model", "LegacyM")
	beforeSession := task3SessionDoc(t, c, st.SessionID)
	beforeCommits := len(commitLog(t, c))

	payload := task3UsageAdd(t, "--provider", "NewP", "--model", "NewM",
		"--reasoning-level", " x ", "--at", "2026-12-01T10:00:00+02:00")
	if got := len(commitLog(t, c)) - beforeCommits; got != 1 {
		t.Fatalf("usage add must be one transaction, got %d commits", got)
	}
	if payload["usage"] == "" || payload["usage_id"] == "" || payload["usage"] != payload["usage_id"] {
		t.Fatalf("usage output must contain the new usage id: %v", payload)
	}
	if payload["provider"] != "Provider/newp" || payload["model"] != "Model/newp/newm" ||
		payload["session"] != st.SessionID {
		t.Fatalf("usage resolution output wrong: %v", payload)
	}

	usageID := payload["usage"].(string)
	if !strings.HasPrefix(usageID, "ModelUsage/") {
		t.Fatalf("usage id must be server-minted under ModelUsage/, got %q", usageID)
	}
	doc := task3SessionDoc(t, c, usageID)
	if str(doc, "model") != "Model/newp/newm" || str(doc, "session") != st.SessionID {
		t.Fatalf("usage links wrong: %v", doc)
	}
	if str(doc, "reasoning_level") != "x" {
		t.Fatalf("reasoning_level must be trimmed, got %q", str(doc, "reasoning_level"))
	}
	if str(doc, "at") != "2026-12-01T08:00:00Z" {
		t.Fatalf("at must normalize to UTC, got %q", str(doc, "at"))
	}
	if _, ok := doc["activity"]; ok {
		t.Fatalf("usage without --activity must omit activity: %v", doc)
	}

	afterSession := task3SessionDoc(t, c, st.SessionID)
	if str(afterSession, "model") != str(beforeSession, "model") ||
		str(afterSession, "provider") != str(beforeSession, "provider") {
		t.Fatalf("usage add modified legacy Session telemetry: before=%v after=%v", beforeSession, afterSession)
	}
	if str(afterSession, "model") != "LegacyM" || str(afterSession, "provider") != "LegacyP" {
		t.Fatalf("legacy session strings must be untouched: %v", afterSession)
	}
}

func TestTask3UsageAddDistinctIdenticalUsages(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3UsageHumanSession(t, "Distinct Usages")

	args := []string{"--provider", "P", "--model", "M", "--session", st.SessionID,
		"--at", "2026-12-02T03:04:05Z", "--reasoning-level", "same"}
	first := task3UsageAdd(t, args...)
	second := task3UsageAdd(t, args...)
	if first["usage"] == second["usage"] {
		t.Fatalf("identical usage calls must have distinct server-minted ids: %v", first["usage"])
	}
	if usages, _ := c.ModelUsages(); len(usages) != 2 {
		t.Fatalf("identical calls must create two usages, got %d", len(usages))
	}
}

// TestTask3UsageAddWhitespaceReasoningStoredAbsent pins the trimming
// contract's edge: a whitespace-only --reasoning-level trims to empty and
// is stored as an ABSENT key, never as an empty value.
func TestTask3UsageAddWhitespaceReasoningStoredAbsent(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	st := task3UsageHumanSession(t, "Whitespace Reasoning")

	payload := task3UsageAdd(t, "--provider", "P", "--model", "M", "--session", st.SessionID,
		"--reasoning-level", "   ")
	doc := task3SessionDoc(t, c, payload["usage"].(string))
	if _, ok := doc["reasoning_level"]; ok {
		t.Fatalf("whitespace-only reasoning_level must be stored as absent, got %q", str(doc, "reasoning_level"))
	}
}

func TestTask3UsageAddSessionAndActivityResolution(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	s1 := task3UsageHumanSession(t, "Activity S1")

	if err := CmdLog([]string{"--kind", "implement", "--summary", "write code"}); err != nil {
		t.Fatal(err)
	}
	state, _, _ := ReadState()
	activityID := state.LastActivityID
	if activityID == "" {
		t.Fatal("log must record an activity")
	}

	// Activity alone resolves its own session.
	p := task3UsageAdd(t, "--provider", "P", "--model", "M", "--activity", activityID)
	if p["session"] != s1.SessionID || p["activity"] != activityID {
		t.Fatalf("activity must resolve its own session: %v", p)
	}
	// Explicit matching session + activity is accepted.
	p = task3UsageAdd(t, "--provider", "P", "--model", "M", "--session", s1.SessionID, "--activity", activityID)
	if p["session"] != s1.SessionID || p["activity"] != activityID {
		t.Fatalf("explicit matching session/activity must resolve: %v", p)
	}

	// A second active session does not override the activity's session.
	s2 := task3UsageHumanSession(t, "Activity S2")
	p = task3UsageAdd(t, "--provider", "P", "--model", "M", "--activity", activityID)
	if p["session"] != s1.SessionID {
		t.Fatalf("activity session must win over active state: %v", p)
	}

	// Explicit session + activity from another session is rejected with
	// no writes (neither Provider/Model upserts nor a usage).
	beforeUsages := task3UsageCount(t, c, "ModelUsage")
	beforeCommits := len(commitLog(t, c))
	beforeProviders := task3UsageCount(t, c, "Provider")
	err := CmdUsage([]string{"add", "--provider", "P", "--model", "M",
		"--session", s2.SessionID, "--activity", activityID})
	if err == nil || !strings.Contains(err.Error(), "belongs to session") {
		t.Fatalf("mismatched activity/session must fail, got %v", err)
	}
	if task3UsageCount(t, c, "ModelUsage") != beforeUsages ||
		task3UsageCount(t, c, "Provider") != beforeProviders ||
		len(commitLog(t, c)) != beforeCommits {
		t.Fatal("mismatched activity/session must leave zero writes")
	}

	// Explicit session alone is accepted; activity stays absent.
	p = task3UsageAdd(t, "--provider", "P", "--model", "M", "--session", s1.SessionID)
	if p["session"] != s1.SessionID || p["activity"] != "" {
		t.Fatalf("explicit session-only resolution wrong: %v", p)
	}
	doc := task3SessionDoc(t, c, p["usage"].(string))
	if _, ok := doc["activity"]; ok {
		t.Fatalf("session-only usage must omit activity: %v", doc)
	}
}

func TestTask3UsageAddValidationLeavesZeroWrites(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3UsageHumanSession(t, "Usage Validation")
	dir := t.TempDir()
	badJSON := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badJSON, []byte(`{"a":1} {"b":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	truncatedJSON := filepath.Join(dir, "truncated.json")
	if err := os.WriteFile(truncatedJSON, []byte(`{"a":`), 0o600); err != nil {
		t.Fatal(err)
	}
	emptyJSON := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(emptyJSON, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}

	baselineCommits := len(commitLog(t, c))
	baselineProviders := task3UsageCount(t, c, "Provider")
	baselineModels := task3UsageCount(t, c, "Model")
	baselineUsages := task3UsageCount(t, c, "ModelUsage")
	assertNoWrites := func(label string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: expected error", label)
		}
		if len(commitLog(t, c)) != baselineCommits ||
			task3UsageCount(t, c, "Provider") != baselineProviders ||
			task3UsageCount(t, c, "Model") != baselineModels ||
			task3UsageCount(t, c, "ModelUsage") != baselineUsages {
			t.Fatalf("%s: invalid input left partial writes", label)
		}
	}

	for _, at := range []string{
		"not-a-time", "2026-13-01T00:00:00Z", "2026-01-01T00:00:00+24:00",
		"2026-01-01 00:00:00Z", "2026-01-01T00:00:00", "2026-02-30T00:00:00Z",
	} {
		assertNoWrites("at "+at, CmdUsage([]string{"add", "--provider", "P", "--model", "M", "--at", at}))
	}
	for _, f := range []string{badJSON, truncatedJSON, emptyJSON} {
		assertNoWrites("telemetry "+filepath.Base(f), CmdUsage([]string{"add", "--provider", "P", "--model", "M", "--telemetry", f}))
	}
	assertNoWrites("provider required", CmdUsage([]string{"add", "--model", "M"}))
	assertNoWrites("model required", CmdUsage([]string{"add", "--provider", "P"}))
	assertNoWrites("bad endpoint", CmdUsage([]string{"add", "--provider", "P", "--model", "M",
		"--provider-endpoint", "http://user@example.com"}))
}

func TestTask3UsageAddTelemetryNumericFidelityAndNull(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3UsageHumanSession(t, "Usage Telemetry")
	dir := t.TempDir()

	numeric := filepath.Join(dir, "numeric.json")
	if err := os.WriteFile(numeric, []byte(`{"big":123456789012345678901234567890,"f":1.234567890123456789,"nested":[9007199254740993,null]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p := task3UsageAdd(t, "--provider", "P", "--model", "M", "--telemetry", numeric)
	doc := task3SessionDoc(t, c, p["usage"].(string))
	tel, ok := doc["telemetry"].(map[string]any)
	if !ok {
		t.Fatalf("telemetry must be stored as sys:JSON object, got %T (%v)", doc["telemetry"], doc["telemetry"])
	}
	if got := tel["big"].(json.Number).String(); got != "123456789012345678901234567890" {
		t.Fatalf("big integer lost fidelity: %q", got)
	}
	if got := tel["f"].(json.Number).String(); got != "1.234567890123456789" {
		t.Fatalf("decimal lost fidelity: %q", got)
	}
	nested := tel["nested"].([]any)
	if got := nested[0].(json.Number).String(); got != "9007199254740993" {
		t.Fatalf("nested integer lost fidelity: %q", got)
	}
	if nested[1] != nil {
		t.Fatalf("nested null must stay null, got %#v", nested[1])
	}

	nullFile := filepath.Join(dir, "null.json")
	if err := os.WriteFile(nullFile, []byte("null"), 0o600); err != nil {
		t.Fatal(err)
	}
	p = task3UsageAdd(t, "--provider", "P", "--model", "M", "--telemetry", nullFile)
	nullDoc := task3SessionDoc(t, c, p["usage"].(string))
	v, present := nullDoc["telemetry"]
	if !present || v != nil {
		t.Fatalf("present null telemetry must stay present as null, got present=%v value=%#v", present, v)
	}
	u := parseModelUsage(nullDoc)
	if !u.HasTelemetry() {
		t.Fatal("parsed ModelUsage must report telemetry present for explicit null")
	}
}

func TestTask3UsageAddProviderUpsertSemantics(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	task3UsageHumanSession(t, "Usage Upsert")

	task3UsageAdd(t, "--provider", "Acme", "--model", "M One",
		"--provider-endpoint", "https://one.example.com", "--provider-kind", "cloud")
	task3UsageAdd(t, "--provider", "ACME", "--model", "M ONE")
	pdoc := task3SessionDoc(t, c, "Provider/acme")
	if str(pdoc, "name") != "ACME" || str(pdoc, "endpoint") != "https://one.example.com" || str(pdoc, "kind") != "cloud" {
		t.Fatalf("usage provider merge semantics wrong: %v", pdoc)
	}
	mdoc := task3SessionDoc(t, c, "Model/acme/m-one")
	if str(mdoc, "name") != "M ONE" {
		t.Fatalf("usage model display name must update: %v", mdoc)
	}
	task3UsageAdd(t, "--provider", "Acme", "--model", "M One", "--provider-endpoint", "  https://two.example.com/x  ")
	pdoc = task3SessionDoc(t, c, "Provider/acme")
	if str(pdoc, "endpoint") != "https://two.example.com/x" || str(pdoc, "kind") != "cloud" {
		t.Fatalf("usage provider overwrite/preserve semantics wrong: %v", pdoc)
	}
	if task3UsageCount(t, c, "Model") != 1 {
		t.Fatalf("same provider+model slug must be one Model, got %d", task3UsageCount(t, c, "Model"))
	}
}

func TestTask3UsageAddRequiresActiveSession(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	baselineCommits := len(commitLog(t, c))
	err := CmdUsage([]string{"add", "--provider", "P", "--model", "M"})
	if err == nil || !strings.Contains(err.Error(), "no active session") {
		t.Fatalf("usage add without active session must fail, got %v", err)
	}
	if task3UsageCount(t, c, "Provider") != 0 || task3UsageCount(t, c, "Model") != 0 ||
		task3UsageCount(t, c, "ModelUsage") != 0 || len(commitLog(t, c)) != baselineCommits {
		t.Fatal("usage add without a session must leave zero writes")
	}
}
