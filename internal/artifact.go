package internal

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
)

// CmdArtifact dispatches the artifact subcommands. `aglog artifact add` is
// the external-object write path (migration 007): it upserts one Artifact
// by locator and nothing else. It deliberately has NO --project/--session
// flags — project visibility is link-derived (the graph scoping rule), so
// an artifact joins a project only when an in-scope Activity/Knowledge
// references or produces it (via `aglog log --references` / --locator, or
// `aglog link`). No synthetic activity is invented.
func CmdArtifact(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: aglog artifact add --kind K --locator L [--path alias] [--label L] [--properties <file|->] [--at RFC3339]")
	}
	switch args[0] {
	case "add":
		return CmdArtifactAdd(args[1:])
	default:
		return fmt.Errorf("unknown artifact subcommand %q (allowed: add)", args[0])
	}
}

// CmdArtifactAdd upserts one external-object Artifact by locator and prints
// its id. `--path` is a compatibility alias for `--locator` (the
// migration-007 rename). `--properties` parses a JSON file or stdin (`-`)
// and stores it as sys:JSON; invalid JSON fails before any write.
func CmdArtifactAdd(args []string) error {
	fs := flag.NewFlagSet("artifact add", flag.ExitOnError)
	kind := fs.String("kind", "", "namespaced kind, e.g. aws:ec2:instance (required)")
	locator := fs.String("locator", "", "stable external-object locator, e.g. an ARN (required)")
	pathAlias := fs.String("path", "", "alias for --locator")
	label := fs.String("label", "", "human display label")
	properties := fs.String("properties", "", "JSON properties file, or - for stdin")
	at := fs.String("at", "", "explicit RFC3339 timestamp: sets Artifact.at on create and on upsert (default: now on create, preserved on upsert)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *kind == "" {
		return errors.New("artifact add requires --kind")
	}
	loc, err := resolveLocatorAlias(*locator, *pathAlias)
	if err != nil {
		return err
	}
	if loc == "" {
		return errors.New("artifact add requires --locator (or --path)")
	}
	id, err := artifactAddAt(NewClient(LoadConfig()), loc, *kind, *label, *properties, "aglog", *at)
	if err != nil {
		return err
	}
	fmt.Println(id)
	return nil
}

// artifactAdd is CmdArtifactAdd's testable core: parse/validate the
// properties payload, then upsert. It writes exactly one Artifact document
// (no Activity, no project/session edge). at is optional raw RFC3339; an
// explicit timestamp is normalized and asserted on both create and upsert.
func artifactAdd(c *Client, locator, kind, label, propertiesSpec, author string) (string, error) {
	return artifactAddAt(c, locator, kind, label, propertiesSpec, author, "")
}

// artifactAddAt is artifactAdd with an explicit --at value. Validation runs
// before the properties payload and before any write, so an invalid
// timestamp cannot leave a partial Artifact behind.
func artifactAddAt(c *Client, locator, kind, label, propertiesSpec, author, at string) (string, error) {
	explicitAt, err := parseAt(at)
	if err != nil {
		return "", err
	}
	var props any
	hasProps := propertiesSpec != ""
	if hasProps {
		v, err := readPropertiesJSON(propertiesSpec)
		if err != nil {
			return "", err
		}
		props = v
	}
	return artifactUpsert(c, artifactUpsertInput{
		Locator: locator, Kind: kind, Label: label,
		Properties: props, HasProperties: hasProps, At: explicitAt,
	}, author)
}

// artifactUpsertInput is the transport-neutral artifact envelope: the CLI
// fills it from flags (properties parsed from a JSON file/stdin) and the
// MCP tool fills it from its JSON input. Locator identity and the
// kind/label/properties payload are the whole write — there is no
// project/session field by design (visibility is link-derived).
type artifactUpsertInput struct {
	Locator       string
	Kind          string
	Label         string
	Properties    any
	HasProperties bool
	// At is an optional explicit RFC3339 timestamp. Callers validate and
	// normalize it before any read or write; artifactUpsert revalidates it
	// defensively. Empty preserves the stored at on update and uses
	// nowUTC() on create.
	At string
}

// artifactUpsert is the shared upsert core used by both `aglog artifact
// add` and the aglog_artifact MCP tool: one Artifact document by locator,
// no synthetic Activity and no project/session edge. At is parsed here as
// a defensive check even though callers normalize first. parseAt rejects
// values whose UTC-normalized form would leave RFC3339's 0000-9999 year
// range, so a second parse of a valid normalized value is idempotent.
func artifactUpsert(c *Client, in artifactUpsertInput, author string) (string, error) {
	explicitAt, err := parseAt(in.At)
	if err != nil {
		return "", err
	}
	return upsertArtifactAt(c, in.Locator, in.Kind, in.Label, in.Properties, in.HasProperties, author, explicitAt)
}

// readPropertiesJSON reads a properties payload from a file or stdin (`-`)
// and decodes exactly one JSON value. UseNumber preserves numeric lexemes
// (sys:JSON supports arbitrary-precision numbers; float64 would silently
// round them).
func readPropertiesJSON(spec string) (any, error) {
	raw, err := readDetail(spec)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("invalid --properties JSON: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("invalid --properties JSON: expected exactly one JSON value")
	}
	return v, nil
}

// upsertArtifact creates or updates the Artifact at ArtifactID(locator)
// using nowUTC() for a newly created document and preserving a stored at on
// update. It is the no-explicit-timestamp form of upsertArtifactAt.
func upsertArtifact(c *Client, locator, kind, label string, props any, hasProps bool, author string) (string, error) {
	return upsertArtifactAt(c, locator, kind, label, props, hasProps, author, "")
}

// upsertArtifactAt creates or updates the Artifact at ArtifactID(locator).
// A non-empty at is an explicit assertion: it sets the created document's
// timestamp and REPLACES a stored timestamp on upsert. Empty at preserves
// the previous semantics: nowUTC() on create, stored at untouched on update.
// Other unspecified fields (repository, commit, references, part_of) are
// always preserved; the provided kind/label/properties are applied.
// The upsert is by locator — the id IS the locator hash — so an ARN is a
// stable id across runs.
func upsertArtifactAt(c *Client, locator, kind, label string, props any, hasProps bool, author, at string) (string, error) {
	id := ArtifactID(locator)
	existing, found, err := c.GetOne(id)
	if err != nil {
		return "", err
	}
	if !found {
		docAt := at
		if docAt == "" {
			docAt = nowUTC()
		}
		doc := map[string]any{"@type": "Artifact", "@id": id, "locator": locator, "at": docAt}
		if kind != "" {
			doc["kind"] = kind
		}
		if label != "" {
			doc["label"] = label
		}
		if hasProps {
			doc["properties"] = props
		}
		if _, err := c.Post([]map[string]any{doc}, author, "artifact add "+locator, false); err != nil {
			if !errors.Is(err, ErrDuplicateDocument) {
				return "", err
			}
			// Lost a create race: fall through to the merge path with the
			// winner's document (same idempotent-upsert outcome).
			existing, found, err = c.GetOne(id)
			if err != nil {
				return "", err
			}
			if !found {
				return "", fmt.Errorf("artifact %s vanished after create race", id)
			}
		} else {
			return id, nil
		}
	}
	if _, legacy := existing["path"]; legacy {
		return "", errors.New("database has a pre-007 Artifact (path) — run `aglog migrate 007` first")
	}
	original := make(map[string]any, len(existing))
	for k, v := range existing {
		original[k] = v
	}
	existing["@type"] = "Artifact"
	existing["@id"] = id
	existing["locator"] = locator
	if at != "" {
		// Explicit --at is an assertion, not a creation default: replace the
		// stored timestamp on upsert. Empty leaves the existing at untouched.
		existing["at"] = at
	}
	if kind != "" {
		existing["kind"] = kind
	}
	if label != "" {
		existing["label"] = label
	}
	if hasProps {
		existing["properties"] = props
	}
	if jsonEqual(original, existing) {
		return id, nil
	}
	if err := c.Replace(existing, author, "artifact add "+locator); err != nil {
		return "", err
	}
	return id, nil
}

// jsonEqual compares two document maps by their canonical JSON encoding.
func jsonEqual(a, b map[string]any) bool {
	ja, err := json.Marshal(a)
	if err != nil {
		return false
	}
	jb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ja, jb)
}

// resolveLocatorAlias resolves --locator/--path: they are the same value
// under two spellings; supplying both with different values is a usage
// error (no silent precedence).
func resolveLocatorAlias(locator, pathAlias string) (string, error) {
	if locator != "" && pathAlias != "" && locator != pathAlias {
		return "", errors.New("--path is an alias for --locator; provide only one (or the same value)")
	}
	if locator != "" {
		return locator, nil
	}
	return pathAlias, nil
}

// validateArtifactReferences validates the --references id list: every id
// must exist and be an Artifact. Duplicates collapse (Set semantics) while
// first-seen order is preserved for the stored document; SeedActivityID
// sorts them, so order is not identity.
func validateArtifactReferences(c *Client, ids []string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		doc, found, err := c.GetOne(id)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, fmt.Errorf("referenced artifact %s not found", id)
		}
		if typeOf(doc) != "Artifact" {
			return nil, fmt.Errorf("reference %s is %s, not an Artifact", id, typeOf(doc))
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}
