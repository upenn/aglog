package internal

import (
	"errors"
	"strings"
	"testing"
)

func seedHarness(t *testing.T, c *Client, id, name string) {
	t.Helper()
	if _, err := c.Post([]map[string]any{
		{"@type": "AgentHarness", "@id": id, "name": name},
	}, "tester", "seed harness", false); err != nil {
		t.Fatal(err)
	}
}

func TestRemoveAgentHarnessDryRunThenDelete(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedHarness(t, c, "AgentHarness/hermes-desktop", "hermes-desktop")

	res, err := RemoveAgentHarness(c, "AgentHarness/hermes-desktop", true)
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Deleted || res.Name != "hermes-desktop" {
		t.Fatalf("dry-run result = %+v", res)
	}
	if _, found, err := c.GetOne("AgentHarness/hermes-desktop"); err != nil || !found {
		t.Fatalf("dry run must not delete: found=%v err=%v", found, err)
	}

	res, err = RemoveAgentHarness(c, "AgentHarness/hermes-desktop", false)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Deleted || res.DryRun {
		t.Fatalf("delete result = %+v", res)
	}
	if _, found, err := c.GetOne("AgentHarness/hermes-desktop"); err != nil {
		t.Fatal(err)
	} else if found {
		t.Fatal("harness still present after delete")
	}
}

func TestRemoveAgentHarnessRefusesReferenced(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	seedHarness(t, c, "AgentHarness/hermes", "hermes")
	if _, err := c.Post([]map[string]any{
		{"@type": "Actor", "@id": "Actor/jamie", "name": "Jamie", "actor_type": "human"},
		{"@type": "Actor", "@id": "Actor/jamie/hermes", "name": "hermes",
			"actor_type": "agent", "operated_by": "Actor/jamie",
			"instance_of": "AgentHarness/hermes"},
	}, "tester", "seed actor", false); err != nil {
		t.Fatal(err)
	}
	res, err := RemoveAgentHarness(c, "AgentHarness/hermes", false)
	if err == nil || !strings.Contains(err.Error(), "referenced by Actor/jamie/hermes") {
		t.Fatalf("want reference refusal, got %v", err)
	}
	if len(res.ReferencedBy) != 1 || res.ReferencedBy[0] != "Actor/jamie/hermes" {
		t.Fatalf("referenced_by = %v", res.ReferencedBy)
	}
	if _, found, err := c.GetOne("AgentHarness/hermes"); err != nil || !found {
		t.Fatalf("referenced harness must survive: found=%v err=%v", found, err)
	}
}

func TestRemoveAgentHarnessValidation(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	for _, id := range []string{
		"Actor/foo",
		"AgentHarness/",
		"AgentHarness/Not A Slug",
		"AgentHarness/a/b",
	} {
		if _, err := RemoveAgentHarness(c, id, false); err == nil ||
			!strings.Contains(err.Error(), "must be AgentHarness/<slug>") {
			t.Errorf("id %q: want shape error, got %v", id, err)
		}
	}
	_, err := RemoveAgentHarness(c, "AgentHarness/missing", false)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing harness: want ErrNotFound, got %v", err)
	}
}
