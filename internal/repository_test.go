package internal

// Task 18e — Repository as a first-class graph node. Red-first tests for the
// schema (new Repository class + three optional edges), EnsureRepository, the
// --repo CLI flags, and the FetchGraph 8th branch live here and in
// helpers_test.go / graph_test.go.

import (
	"strings"
	"testing"
)

// findClass returns the Class doc with the given @id from docs.
func findClass(t *testing.T, docs []map[string]any, id string) map[string]any {
	t.Helper()
	for _, d := range docs {
		if typeOf(d) == "Class" && idOf(d) == id {
			return d
		}
	}
	t.Fatalf("no Class %s in schema docs: %v", id, docs)
	return nil
}

// TestSchemaRepositoryClassDocs pins the Repository class and the three new
// OPTIONAL edges in the canonical schema. All new properties are optional so
// every existing document stays valid.
func TestSchemaRepositoryClassDocs(t *testing.T) {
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

	repo := findClass(t, docs, "Repository")
	key, ok := repo["@key"].(map[string]any)
	if !ok || key["@type"] != "Lexical" {
		t.Fatalf("Repository must be @key Lexical, got %v", repo["@key"])
	}
	if fields, ok := key["@fields"].([]string); !ok || len(fields) != 1 || fields[0] != "name" {
		t.Fatalf("Repository key must be Lexical over [name], got %v", key["@fields"])
	}
	if repo["name"] != "xsd:string" {
		t.Fatalf("Repository.name must be xsd:string, got %v", repo["name"])
	}
	if got := repo["remote"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Repository.remote must be Optional xsd:string, got %v", got)
	}
	if got := repo["path"]; !isOptional(got, "xsd:string") {
		t.Fatalf("Repository.path must be Optional xsd:string, got %v", got)
	}

	// Project.repositories: Set of Repository (many-to-many). LIVE-SETTLED
	// FORM (12.1.0-rc3): rc3 REJECTS Optional-wrapped Sets
	// ("optional_has_no_class" on schema apply) but accepts a plain Set and
	// allows inserts that OMIT the property (probe: a Project without
	// repositories and an Activity without mentions both insert clean), so a
	// plain Set is the optional-on-insert form here.
	proj := findClass(t, docs, "Project")
	got, ok := proj["repositories"].(map[string]any)
	if !ok {
		t.Fatalf("Project.repositories missing: %v", proj)
	}
	if got["@type"] != "Set" || got["@class"] != "Repository" {
		t.Fatalf("Project.repositories must be Set<Repository>, got %v", got)
	}

	// Session.repository / Artifact.repository: Optional Repository.
	sess := findClass(t, docs, "Session")
	if got := sess["repository"]; !isOptional(got, "Repository") {
		t.Fatalf("Session.repository must be Optional Repository, got %v", got)
	}
	art := findClass(t, docs, "Artifact")
	if got := art["repository"]; !isOptional(got, "Repository") {
		t.Fatalf("Artifact.repository must be Optional Repository, got %v", got)
	}
}

func isOptional(v any, class string) bool {
	m, ok := v.(map[string]any)
	return ok && m["@type"] == "Optional" && m["@class"] == class
}

// TestSchemaRepositoryApplyLive pins ApplySchema idempotence with the 9-class
// schema on a live throwaway DB: double apply (the POST-missing path, then
// the PUT-existing split including the @context PUT), and — the optionality
// contract — legacy-shaped documents (no new fields) still insert cleanly.
func TestSchemaRepositoryApplyLive(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog test", "throwaway"); err != nil {
		t.Fatal(err)
	}
	// first apply: everything takes the POST (create) path
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	// second apply: all classes + @context exist → the PUT (replace) path
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatalf("schema re-apply (PUT path) failed: %v", err)
	}
	classes, err := c.ListSchema()
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, d := range classes {
		if typeOf(d) == "Class" {
			n++
		}
	}
	if n != 16 {
		t.Fatalf("live schema must have 16 classes (12 + migration 008's Provider/Model/ModelUsage/AgentHarness), got %d", n)
	}
	var repo map[string]any
	for _, d := range classes {
		if typeOf(d) == "Class" && idOf(d) == "Repository" {
			repo = d
		}
	}
	if repo == nil {
		t.Fatal("Repository class missing from live schema")
	}
	key, _ := repo["@key"].(map[string]any)
	if key["@type"] != "Lexical" {
		t.Fatalf("live Repository key: %v", repo["@key"])
	}

	// optionality: pre-18e-shaped documents (no repositories/repository
	// fields) must still be valid inserts under the new schema.
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/hermes", "name": "hermes", "actor_type": "agent"},
		{"@type": "Project", "@id": "Project/legacy", "name": "legacy"},
		{"@type": "Session", "@id": "Session/legacy", "actor": "Actor/hermes",
			"project": "Project/legacy", "started_at": "2026-12-01T10:00:00Z"},
		{"@type": "Artifact", "@id": "Artifact/legacy", "locator": "old.csv", "at": "2026-12-01T10:00:00Z"},
	}, "tester", "legacy shapes", false); err != nil {
		t.Fatalf("legacy-shaped documents rejected under the 9-class schema: %v", err)
	}
	// a Repository insert with the Lexical id contract (Repository/<name>)
	if _, err := c.Post([]map[string]any{
		{"@type": "Repository", "@id": "Repository/aglog", "name": "aglog"},
	}, "tester", "repo insert", false); err != nil {
		t.Fatalf("Repository insert failed: %v", err)
	}
	// and the new edges accept values
	if _, err := c.Post([]map[string]any{
		{"@type": "Project", "@id": "Project/edged", "name": "edged",
			"repositories": []any{"Repository/aglog"}},
	}, "tester", "project repositories edge", true); err != nil {
		t.Fatalf("Project.repositories edge rejected: %v", err)
	}
}

// TestSessionStartRepo pins `aglog session start --repo <slug>`: the
// Repository node is ensured (with --repo-remote/--repo-path) and the
// Session.repository edge lands. Omitting the flags = unchanged behavior
// (no repository key on the session).
func TestSessionStartRepo(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Repo Session",
		"--repo", "aglog", "--repo-remote", "https://example.com/aglog.git",
		"--repo-path", "/Volumes/Development/hermes-rw/aglog"}); err != nil {
		t.Fatal(err)
	}
	st, found, err := ReadState()
	if err != nil || !found {
		t.Fatalf("state not written: %v %v", found, err)
	}
	c := NewClient(LoadConfig())
	sess, found, err := c.GetOne(st.SessionID)
	if err != nil || !found {
		t.Fatalf("session missing: %v %v", found, err)
	}
	if str(sess, "repository") != "Repository/aglog" {
		t.Fatalf("Session.repository edge missing: %v", sess)
	}
	repo, found, err := c.GetOne("Repository/aglog")
	if err != nil || !found {
		t.Fatalf("Repository/aglog not ensured: %v %v", found, err)
	}
	if str(repo, "name") != "aglog" || str(repo, "remote") != "https://example.com/aglog.git" ||
		str(repo, "path") != "/Volumes/Development/hermes-rw/aglog" {
		t.Fatalf("bad repository doc: %v", repo)
	}

	// a second session WITHOUT the flags: current behavior unchanged —
	// no repository key on the session, no error.
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Repo Session Two"}); err != nil {
		t.Fatal(err)
	}
	st2, _, _ := ReadState()
	sess2, _, _ := c.GetOne(st2.SessionID)
	if _, ok := sess2["repository"]; ok {
		t.Fatalf("session without --repo must carry no repository key: %v", sess2)
	}
}

// TestLogRepo pins `aglog log --repo <slug>`: Artifact.repository attaches to
// EVERY artifact of that entry; --repo WITHOUT --artifacts AND WITHOUT
// --commit is an ERROR (the repo edge attaches to the entry's artifacts —
// file paths via --artifacts or the commit artifact via --commit — so with
// neither there would be nothing to attach and user intent would be dropped);
// logging without --repo leaves artifact docs untouched.
func TestLogRepo(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Repo Log"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	if err := CmdLog([]string{"--kind", "implement", "--summary", "commit abc1234 (aglog)",
		"--artifacts", "abc1234,notes.md", "--repo", "aglog"}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"abc1234", "notes.md"} {
		doc, found, err := c.GetOne(ArtifactID(p))
		if err != nil || !found {
			t.Fatalf("artifact %s missing: %v %v", p, found, err)
		}
		if str(doc, "repository") != "Repository/aglog" {
			t.Fatalf("Artifact.repository missing on %s: %v", p, doc)
		}
	}
	repo, found, _ := c.GetOne("Repository/aglog")
	if !found {
		t.Fatal("log --repo must ensure Repository/aglog")
	}
	if _, ok := repo["remote"]; ok {
		t.Fatalf("log --repo must not invent remote/path (empty args leave them unset): %v", repo)
	}

	// --repo without --artifacts and without --commit: pinned decision =
	// ERROR (the repository edge attaches to the entry's artifacts, so
	// --repo now requires --artifacts OR --commit), and nothing recorded.
	before, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	err = CmdLog([]string{"--kind", "verify", "--summary", "no artifacts though", "--repo", "aglog"})
	if err == nil || !strings.Contains(err.Error(), "--artifacts") || !strings.Contains(err.Error(), "--commit") {
		t.Fatalf("--repo without --artifacts/--commit must error naming both, got: %v", err)
	}
	after, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("--repo-without-artifacts error must not record an activity: %d -> %d", len(before), len(after))
	}

	// log without --repo: artifact carries no repository key (unchanged)
	if err := CmdLog([]string{"--kind", "document", "--summary", "plain", "--artifacts", "plain.txt"}); err != nil {
		t.Fatal(err)
	}
	doc, found, _ := c.GetOne(ArtifactID("plain.txt"))
	if !found {
		t.Fatal("plain artifact missing")
	}
	if _, ok := doc["repository"]; ok {
		t.Fatalf("artifact logged without --repo must carry no repository key: %v", doc)
	}
}
