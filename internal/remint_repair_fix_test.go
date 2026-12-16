package internal

import (
	"reflect"
	"testing"
)

// Regression tests for the rebirth-repair edge cases found in review:
// delete-only/duplicate-only repairs must not be mistaken for a
// concurrent no-op, and a state handle shared by exactly the source and
// target must not block the repair.

func TestRemintActorRepairModeDeleteOnly(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	owner, source, target := "Actor/jamie", "Actor/hermes", "Actor/jamie/hermes"
	docs := []map[string]any{
		{"@type": "Actor", "@id": owner, "name": "Jamie", "actor_type": "human"},
		{"@type": "Actor", "@id": source, "name": "Hermes", "actor_type": "agent", "operated_by": owner},
		{"@type": "Actor", "@id": target, "name": "hermes", "actor_type": "agent", "operated_by": owner},
	}
	if _, err := c.Post(docs, "tester", "delete-only repair seed", false); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(State{Actor: source, SessionID: "Session/x", Project: "P", ProjectID: "Project/p", Ended: true}); err != nil {
		t.Fatal(err)
	}
	res, err := RemintActor(c, RemintInput{From: source, To: target})
	if err != nil {
		t.Fatalf("delete-only repair must succeed, got %v", err)
	}
	if !res.Repair || !res.StateFile {
		t.Fatalf("delete-only repair must report repair + state rewrite: %+v", res)
	}
	if _, found, _ := c.GetOne(source); found {
		t.Fatal("repair must delete the reborn source")
	}
	if st := remintState(t); st.Actor != target {
		t.Fatalf("state actor = %q, want %q", st.Actor, target)
	}
}

func TestRemintActorRepairModeTargetAlreadyHasIdentities(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	owner, source, target := "Actor/jamie", "Actor/hermes", "Actor/jamie/hermes"
	srcEntry := IdentityEntryID(source, "glm", "model")
	tgtEntry := IdentityEntryID(target, "glm", "model")
	docs := []map[string]any{
		{"@type": "Actor", "@id": owner, "name": "Jamie", "actor_type": "human"},
		{"@type": "IdentityEntry", "@id": srcEntry, "handle": "glm", "context": "model"},
		{"@type": "IdentityEntry", "@id": tgtEntry, "handle": "glm", "context": "model"},
		{"@type": "Actor", "@id": source, "name": "Hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{srcEntry}},
		{"@type": "Actor", "@id": target, "name": "hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{tgtEntry}},
	}
	if _, err := c.Post(docs, "tester", "duplicate-identity repair seed", false); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(State{Actor: source, SessionID: "Session/x", Project: "P", ProjectID: "Project/p", Ended: true}); err != nil {
		t.Fatal(err)
	}
	res, err := RemintActor(c, RemintInput{From: source, To: target})
	if err != nil {
		t.Fatalf("duplicate-identity repair must succeed, got %v", err)
	}
	if !res.Repair || !res.StateFile {
		t.Fatalf("duplicate-identity repair must report repair + state rewrite: %+v", res)
	}
	if _, found, _ := c.GetOne(source); found {
		t.Fatal("repair must delete the reborn source")
	}
	targetDoc, found, _ := c.GetOne(target)
	if !found {
		t.Fatal("target must survive")
	}
	if got := remintIDs(idList(targetDoc, "identities")); !reflect.DeepEqual(got, remintIDs([]string{tgtEntry})) {
		t.Fatalf("target identities = %v, want [%s]", got, tgtEntry)
	}
	if st := remintState(t); st.Actor != target {
		t.Fatalf("state actor = %q, want %q", st.Actor, target)
	}
}

func TestRemintActorRepairModeSharedHandleState(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	owner, source, target := "Actor/jamie", "Actor/hermes", "Actor/jamie/hermes"
	srcEntry := IdentityEntryID(source, "glm", "model")
	tgtEntry := IdentityEntryID(target, "glm", "model")
	docs := []map[string]any{
		{"@type": "Actor", "@id": owner, "name": "Jamie", "actor_type": "human"},
		{"@type": "IdentityEntry", "@id": srcEntry, "handle": "glm", "context": "model"},
		{"@type": "IdentityEntry", "@id": tgtEntry, "handle": "glm", "context": "model"},
		{"@type": "Actor", "@id": source, "name": "Hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{srcEntry}},
		{"@type": "Actor", "@id": target, "name": "hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{tgtEntry}},
	}
	if _, err := c.Post(docs, "tester", "shared-handle repair seed", false); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(State{Actor: "glm", SessionID: "Session/x", Project: "P", ProjectID: "Project/p", Ended: true}); err != nil {
		t.Fatal(err)
	}
	res, err := RemintActor(c, RemintInput{From: source, To: target})
	if err != nil {
		t.Fatalf("shared-handle repair must succeed, got %v", err)
	}
	if !res.Repair {
		t.Fatalf("shared-handle repair must report repair: %+v", res)
	}
	if res.StateFile {
		t.Fatalf("shared handle stays valid after source deletion; no rewrite expected: %+v", res)
	}
	if _, found, _ := c.GetOne(source); found {
		t.Fatal("repair must delete the reborn source")
	}
	if st := remintState(t); st.Actor != "glm" {
		t.Fatalf("state actor = %q, want the still-valid shared handle", st.Actor)
	}
	resolved, err := findActor(c, "glm")
	if err != nil || resolved != target {
		t.Fatalf("shared handle must resolve to the surviving target: resolved=%q err=%v", resolved, err)
	}
}

func TestRemintActorRepairModeSharedHandleThirdActorRefused(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	owner, source, target, third := "Actor/jamie", "Actor/hermes", "Actor/jamie/hermes", "Actor/other"
	entries := []string{
		IdentityEntryID(source, "glm", "model"),
		IdentityEntryID(target, "glm", "model"),
		IdentityEntryID(third, "glm", "model"),
	}
	docs := []map[string]any{
		{"@type": "Actor", "@id": owner, "name": "Jamie", "actor_type": "human"},
		{"@type": "IdentityEntry", "@id": entries[0], "handle": "glm", "context": "model"},
		{"@type": "IdentityEntry", "@id": entries[1], "handle": "glm", "context": "model"},
		{"@type": "IdentityEntry", "@id": entries[2], "handle": "glm", "context": "model"},
		{"@type": "Actor", "@id": source, "name": "Hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{entries[0]}},
		{"@type": "Actor", "@id": target, "name": "hermes", "actor_type": "agent", "operated_by": owner, "identities": []string{entries[1]}},
		{"@type": "Actor", "@id": third, "name": "other", "actor_type": "agent", "operated_by": owner, "identities": []string{entries[2]}},
	}
	if _, err := c.Post(docs, "tester", "third-actor ambiguity seed", false); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(State{Actor: "glm", SessionID: "Session/x", Project: "P", ProjectID: "Project/p", Ended: true}); err != nil {
		t.Fatal(err)
	}
	before := len(commitLog(t, c))
	_, err := RemintActor(c, RemintInput{From: source, To: target})
	want := `actor handle "glm" is ambiguous — it belongs to Actor/hermes, Actor/jamie/hermes, Actor/other (declare the Actor/<id> or owner/agent form)`
	if err == nil || err.Error() != want {
		t.Fatalf("third-actor ambiguity must refuse with the established message\nwant: %s\n got: %v", want, err)
	}
	if _, found, _ := c.GetOne(source); !found {
		t.Fatal("refusal must happen before any write")
	}
	if got := len(commitLog(t, c)); got != before {
		t.Fatalf("refusal must not commit: %d -> %d", before, got)
	}
}
