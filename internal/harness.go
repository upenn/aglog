package internal

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"sort"
	"strings"
)

// HarnessRemoveResult reports one orphaned-AgentHarness removal. Deleted
// is false for a dry run; ReferencedBy is populated only when the removal
// is refused.
type HarnessRemoveResult struct {
	ID           string   `json:"id"`
	Name         string   `json:"name,omitempty"`
	Deleted      bool     `json:"deleted"`
	DryRun       bool     `json:"dry_run"`
	ReferencedBy []string `json:"referenced_by,omitempty"`
}

// RemoveAgentHarness deletes an AgentHarness node that no Actor references.
// It is the only sanctioned removal path for harness nodes: the graph is
// the user's data, and a harness still named by Actor.instance_of is a
// live identity, not garbage. The delete is one atomic WOQL mutation.
func RemoveAgentHarness(c *Client, id string, dryRun bool) (HarnessRemoveResult, error) {
	res := HarnessRemoveResult{ID: id, DryRun: dryRun}
	if !strings.HasPrefix(id, "AgentHarness/") || strings.Count(id, "/") != 1 {
		return res, fmt.Errorf("harness id must be AgentHarness/<slug>: %q", id)
	}
	slug := strings.TrimPrefix(id, "AgentHarness/")
	if slug == "" || Slugify(slug) != slug {
		return res, fmt.Errorf("harness id must be AgentHarness/<slug>: %q", id)
	}
	doc, found, err := c.GetOne(id)
	if err != nil {
		return res, err
	}
	if !found || typeOf(doc) != "AgentHarness" {
		return res, sentinelErrorf(ErrNotFound, "agent harness %s not found", id)
	}
	res.Name = str(doc, "name")
	actors, err := c.Actors()
	if err != nil {
		return res, err
	}
	for _, a := range actors {
		if a.InstanceOf() == id {
			res.ReferencedBy = append(res.ReferencedBy, a.ID())
		}
	}
	sort.Strings(res.ReferencedBy)
	if len(res.ReferencedBy) > 0 {
		return res, fmt.Errorf("agent harness %s is still referenced by %s",
			id, strings.Join(res.ReferencedBy, ", "))
	}
	if dryRun {
		return res, nil
	}
	if err := c.WoqlUpdate(deleteSubjectTriples(id, "HD"), "aglog",
		"harness rm: "+id); err != nil {
		return res, err
	}
	res.Deleted = true
	return res, nil
}

// deleteSubjectTriples builds the one-transaction delete of every triple
// of id. It is the same shape remint uses for source actors and unshared
// identity entries.
func deleteSubjectTriples(id, varPrefix string) map[string]any {
	p := woqlNodeVar(varPrefix + "P")
	v := woqlValueVar(varPrefix + "V")
	return woqlAnd(
		woqlTriple(woqlNodeConst(id), p, v),
		map[string]any{"@type": "DeleteTriple",
			"subject":   woqlNodeConst(id),
			"predicate": p,
			"object":    v})
}

// CmdHarness dispatches `aglog harness rm <AgentHarness/name> [--dry-run]`.
func CmdHarness(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog harness rm <AgentHarness/name> [--dry-run]")
	}
	switch args[0] {
	case "rm":
		fs := flag.NewFlagSet("harness rm", flag.ExitOnError)
		dryRun := fs.Bool("dry-run", false, "validate and report without deleting")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		rest := fs.Args()
		// Go's flag package stops at the first positional; accept the
		// documented --dry-run after the id as well.
		if len(rest) == 2 && (rest[1] == "--dry-run" || rest[1] == "-dry-run") {
			*dryRun = true
			rest = rest[:1]
		}
		if len(rest) != 1 {
			return errors.New("usage: aglog harness rm <AgentHarness/name> [--dry-run]")
		}
		res, err := RemoveAgentHarness(NewClient(LoadConfig()), rest[0], *dryRun)
		if err != nil {
			return err
		}
		return json.NewEncoder(os.Stdout).Encode(res)
	default:
		return fmt.Errorf("unknown harness subcommand %q (allowed: rm)", args[0])
	}
}
