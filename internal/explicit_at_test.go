package internal

import (
	"strings"
	"testing"
)

// --- explicit --at parsing -------------------------------------------------

func TestParseAtRFC3339(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		want    string
		wantErr bool
	}{
		{name: "empty is absent", in: "", want: ""},
		{name: "Z", in: "2026-12-08T14:03:00Z", want: "2026-12-08T14:03:00Z"},
		{name: "negative offset normalizes to UTC", in: "2026-12-08T09:03:00-05:00", want: "2026-12-08T14:03:00Z"},
		{name: "positive offset normalizes to UTC", in: "2026-12-08T19:33:00+05:30", want: "2026-12-08T14:03:00Z"},
		{name: "largest valid positive offset", in: "2026-12-08T14:03:00+23:59", want: "2026-12-07T14:04:00Z"},
		{name: "largest valid negative offset", in: "2026-12-08T14:03:00-23:59", want: "2026-12-09T14:02:00Z"},
		{name: "fractional seconds truncate to wire precision", in: "2026-12-08T14:03:00.987654321Z", want: "2026-12-08T14:03:00Z"},
		{name: "future timestamps allowed", in: "2099-01-02T03:04:05Z", want: "2099-01-02T03:04:05Z"},
		{name: "space instead of T", in: "2026-12-08 14:03:00Z", wantErr: true},
		{name: "date only", in: "2026-12-08", wantErr: true},
		{name: "missing zone", in: "2026-12-08T14:03:00", wantErr: true},
		{name: "offset without colon", in: "2026-12-08T14:03:00+0500", wantErr: true},
		{name: "garbage", in: "not-a-time", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAt(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseAt(%q) = %q, want error", tc.in, got)
				}
				if !strings.Contains(err.Error(), "--at") {
					t.Fatalf("error should name the flag: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseAt(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("parseAt(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseAtRejectsOutOfRangeOffsets(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{name: "positive hour 24", in: "2026-12-08T14:03:00+24:00"},
		{name: "positive hour 23 minute 60", in: "2026-12-08T14:03:00+23:60"},
		{name: "positive minute 60", in: "2026-12-08T14:03:00+05:60"},
		{name: "negative hour 24", in: "2026-12-08T14:03:00-24:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAt(tc.in)
			if err == nil {
				t.Fatalf("parseAt(%q) = %q, want out-of-range offset error", tc.in, got)
			}
			if !strings.Contains(err.Error(), "--at") {
				t.Fatalf("error should name the flag: %v", err)
			}
		})
	}
}

func TestParseAtRejectsNormalizedYearOutsideRFC3339(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{name: "positive offset carries year 9999 into 10000", in: "9999-12-31T23:59:59-01:00"},
		{name: "largest negative offset carries year 9999 into 10000", in: "9999-12-31T23:59:59-23:59"},
		{name: "positive offset carries year 0000 into -1", in: "0000-01-01T00:00:00+01:00"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAt(tc.in)
			if err == nil {
				t.Fatalf("parseAt(%q) = %q, want year-range error", tc.in, got)
			}
			if !strings.Contains(err.Error(), "--at") {
				t.Fatalf("error should name the flag: %v", err)
			}
		})
	}
}

func TestParseAtIsIdempotentForValidTimestamps(t *testing.T) {
	for _, in := range []string{
		"2026-12-08T09:03:00-05:00",
		"2026-12-08T14:03:00.987654321Z",
		"2026-12-08t14:03:00z",
		"9999-12-31T23:59:59Z",
	} {
		once, err := parseAt(in)
		if err != nil {
			t.Fatalf("parseAt(%q): %v", in, err)
		}
		twice, err := parseAt(once)
		if err != nil {
			t.Fatalf("parseAt(parseAt(%q)) rejected normalized value %q: %v", in, once, err)
		}
		if twice != once {
			t.Fatalf("parseAt is not idempotent for %q: once=%q twice=%q", in, once, twice)
		}
	}
}

func TestParseAtLowercaseTZ(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "lowercase t", in: "2026-12-08t14:03:00Z", want: "2026-12-08T14:03:00Z"},
		{name: "lowercase z", in: "2026-12-08T14:03:00z", want: "2026-12-08T14:03:00Z"},
		{name: "lowercase t and z", in: "2026-12-08t14:03:00z", want: "2026-12-08T14:03:00Z"},
		{name: "lowercase t with offset", in: "2026-12-08t09:03:00-05:00", want: "2026-12-08T14:03:00Z"},
		{name: "lowercase z with fraction", in: "2026-12-08T14:03:00.987z", want: "2026-12-08T14:03:00Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAt(tc.in)
			if err != nil {
				t.Fatalf("parseAt(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("parseAt(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestParseAtRejectsMalformedOffsetsAndCommaFractions(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{name: "one digit offset hour", in: "2026-12-08T14:03:00+5:00"},
		{name: "one digit offset minute", in: "2026-12-08T14:03:00+05:0"},
		{name: "short offset", in: "2026-12-08T14:03:00+05"},
		{name: "offset without colon", in: "2026-12-08T14:03:00+0500"},
		{name: "offset with seconds", in: "2026-12-08T14:03:00+05:00:30"},
		{name: "double sign", in: "2026-12-08T14:03:00++05:00"},
		{name: "comma fractional separator", in: "2026-12-08T14:03:00,123Z"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseAt(tc.in)
			if err == nil {
				t.Fatalf("parseAt(%q) = %q, want syntax error", tc.in, got)
			}
			if !strings.Contains(err.Error(), "--at") {
				t.Fatalf("error should name the flag: %v", err)
			}
		})
	}
}

// --- aglog log --at --------------------------------------------------------

func TestLogExplicitAtStampsActivityAndArtifacts(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Explicit At Log"}); err != nil {
		t.Fatal(err)
	}
	const rawAt = "2026-12-08T09:03:00-05:00"
	const wantAt = "2026-12-08T14:03:00Z"
	path := "/tmp/aglog-at/path.go"
	locator := "arn:aws:s3:::aglog-at-bucket"

	// One write creates a path artifact (--artifacts) and a locator
	// artifact (--locator): both must inherit the Activity's explicit at.
	if err := CmdLog([]string{"--kind", "implement", "--summary", "explicit at artifacts",
		"--artifacts", path, "--locator", locator, "--at", rawAt}); err != nil {
		t.Fatal(err)
	}
	st, _, _ := ReadState()
	c := NewClient(LoadConfig())
	act, found, err := c.GetOne(st.LastActivityID)
	if err != nil || !found {
		t.Fatalf("activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != wantAt {
		t.Fatalf("Activity.at = %q, want %q", got, wantAt)
	}
	produced := idList(act, "produced")
	wantArtifacts := map[string]bool{ArtifactID(path): true, ArtifactID(locator): true}
	if len(produced) != len(wantArtifacts) {
		t.Fatalf("produced = %v, want %v", produced, wantArtifacts)
	}
	for _, id := range produced {
		if !wantArtifacts[id] {
			t.Fatalf("unexpected produced artifact %s (all: %v)", id, produced)
		}
		doc, found, err := c.GetOne(id)
		if err != nil || !found {
			t.Fatalf("artifact %s missing: found=%v err=%v", id, found, err)
		}
		if got := str(doc, "at"); got != wantAt {
			t.Fatalf("artifact %s at = %q, want inherited %q", id, got, wantAt)
		}
	}

	// --commit is the third artifact-creation path; it also inherits --at.
	const commit = "atc0ffee"
	if err := CmdLog([]string{"--kind", "implement", "--summary", "explicit at commit artifact",
		"--commit", commit, "--at", rawAt}); err != nil {
		t.Fatal(err)
	}
	st, _, _ = ReadState()
	act, found, err = c.GetOne(st.LastActivityID)
	if err != nil || !found {
		t.Fatalf("commit activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != wantAt {
		t.Fatalf("commit Activity.at = %q, want %q", got, wantAt)
	}
	commitDoc, found, err := c.GetOne(ArtifactID(commit))
	if err != nil || !found {
		t.Fatalf("commit artifact missing: found=%v err=%v", found, err)
	}
	if got := str(commitDoc, "at"); got != wantAt {
		t.Fatalf("commit Artifact.at = %q, want inherited %q", got, wantAt)
	}
}

func TestLogInvalidAtLeavesNoActivityOrArtifacts(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Invalid At Log"}); err != nil {
		t.Fatal(err)
	}
	c := NewClient(LoadConfig())
	path := "/tmp/aglog-at/invalid.go"
	locator := "arn:aws:s3:::aglog-at-invalid"
	err := CmdLog([]string{"--kind", "fix", "--summary", "must not land",
		"--mentions", "at-invalid-concept", "--artifacts", path, "--locator", locator,
		"--at", "2026-12-08 14:03:00Z"})
	if err == nil || !strings.Contains(err.Error(), "--at") {
		t.Fatalf("invalid --at error = %v", err)
	}
	acts, err := c.List("Activity")
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 0 {
		t.Fatalf("invalid --at left %d activities behind", len(acts))
	}
	for _, id := range []string{ArtifactID(path), ArtifactID(locator)} {
		if _, found, err := c.GetOne(id); err != nil || found {
			t.Fatalf("invalid --at left artifact %s behind: found=%v err=%v", id, found, err)
		}
	}
	if _, found, err := c.GetOne("Concept/at-invalid-concept"); err != nil || found {
		t.Fatalf("invalid --at left the mention concept behind: found=%v err=%v", found, err)
	}
}

func TestLogSeedReplayPreservesFirstAt(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Seed At Log"}); err != nil {
		t.Fatal(err)
	}
	const (
		firstAt  = "2026-12-08T14:03:00Z"
		replayAt = "2020-01-02T03:04:05+02:00"
	)
	artifactPath := "/tmp/aglog-at/seed-replay-artifact.go"
	logSeed := func(at string) string {
		t.Helper()
		if err := CmdLog([]string{"--kind", "verify", "--summary", "seed identity ignores at",
			"--artifacts", artifactPath, "--seed", "--at", at}); err != nil {
			t.Fatal(err)
		}
		st, _, _ := ReadState()
		return st.LastActivityID
	}
	first := logSeed(firstAt)
	second := logSeed(replayAt)
	if first != second {
		t.Fatalf("at must not be part of seed identity: %q vs %q", first, second)
	}
	want := SeedActivityID("verify", "seed identity ignores at", []string{ArtifactID(artifactPath)}, nil, nil)
	if first != want {
		t.Fatalf("seed id = %q, want %q (at is not identity)", first, want)
	}
	c := NewClient(LoadConfig())
	acts, err := c.Activities()
	if err != nil {
		t.Fatal(err)
	}
	if len(acts) != 1 {
		t.Fatalf("same seed with different at must stay one Activity, got %d", len(acts))
	}
	act, found, err := c.GetOne(first)
	if err != nil || !found {
		t.Fatalf("seeded activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != firstAt {
		t.Fatalf("seeded replay rewrote Activity.at = %q, want first write %q", got, firstAt)
	}
	artifact, found, err := c.GetOne(ArtifactID(artifactPath))
	if err != nil || !found {
		t.Fatalf("seeded artifact missing: found=%v err=%v", found, err)
	}
	if got := str(artifact, "at"); got != firstAt {
		t.Fatalf("seeded replay rewrote Artifact.at = %q, want first write %q", got, firstAt)
	}
}

func TestLogAtDoesNotRewritePreexistingArtifactAt(t *testing.T) {
	setupCmdDB(t)
	c := NewClient(LoadConfig())
	locator := "arn:aws:s3:::aglog-at-preexisting"
	const (
		storedAt = "2020-01-02T03:04:05Z"
		logAt    = "2026-12-08T09:03:00-05:00"
		wantLog  = "2026-12-08T14:03:00Z"
	)

	// The Artifact already exists with its own creation timestamp.
	if _, err := captureStdoutErr(t, func() error {
		return CmdArtifactAdd([]string{"--kind", "aws:s3:bucket", "--locator", locator,
			"--at", storedAt})
	}); err != nil {
		t.Fatal(err)
	}
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Preexisting Artifact At"}); err != nil {
		t.Fatal(err)
	}
	if _, err := captureStdoutErr(t, func() error {
		return CmdLog([]string{"--kind", "implement", "--summary", "use preexisting artifact",
			"--locator", locator, "--at", logAt})
	}); err != nil {
		t.Fatal(err)
	}

	// log --at stamps the Activity it creates, never the pre-existing Artifact.
	st, _, _ := ReadState()
	act, found, err := c.GetOne(st.LastActivityID)
	if err != nil || !found {
		t.Fatalf("activity missing: found=%v err=%v", found, err)
	}
	if got := str(act, "at"); got != wantLog {
		t.Fatalf("Activity.at = %q, want explicit %q", got, wantLog)
	}
	artifact, found, err := c.GetOne(ArtifactID(locator))
	if err != nil || !found {
		t.Fatalf("pre-existing artifact missing: found=%v err=%v", found, err)
	}
	if got := str(artifact, "at"); got != storedAt {
		t.Fatalf("log --at rewrote pre-existing Artifact.at = %q, want %q", got, storedAt)
	}
}

// --- aglog know --at -------------------------------------------------------

func TestKnowExplicitAt(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Explicit At Know"}); err != nil {
		t.Fatal(err)
	}
	if err := CmdKnow([]string{"backfilled knowledge", "--about", "at-know",
		"--at", "2026-12-08T14:03:00.123456789Z"}); err != nil {
		t.Fatal(err)
	}
	docs, err := NewClient(LoadConfig()).KnowledgeDocs()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 {
		t.Fatalf("knowledge docs = %d, want 1", len(docs))
	}
	if got, want := docs[0].At(), "2026-12-08T14:03:00Z"; got != want {
		t.Fatalf("Knowledge.at = %q, want %q", got, want)
	}
}

func TestKnowInvalidAtLeavesNoKnowledge(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Invalid At Know"}); err != nil {
		t.Fatal(err)
	}
	err := CmdKnow([]string{"must not land", "--about", "at-invalid-know", "--at", "not-a-time"})
	if err == nil || !strings.Contains(err.Error(), "--at") {
		t.Fatalf("invalid --at error = %v", err)
	}
	c := NewClient(LoadConfig())
	docs, err := c.KnowledgeDocs()
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 0 {
		t.Fatalf("invalid --at left %d Knowledge docs behind", len(docs))
	}
	if _, found, err := c.GetOne("Concept/at-invalid-know"); err != nil || found {
		t.Fatalf("invalid --at left the about concept behind: found=%v err=%v", found, err)
	}
}

func TestKnowSeedReplayPreservesFirstAt(t *testing.T) {
	setupCmdDB(t)
	if err := CmdSession([]string{"start", "--actor", "hermes", "--project", "Seed At Know"}); err != nil {
		t.Fatal(err)
	}
	const (
		firstAt  = "2026-12-08T14:03:00Z"
		replayAt = "2021-02-03T04:05:06Z"
	)
	knowSeed := func(at string) string {
		t.Helper()
		if err := CmdKnow([]string{"seed knowledge ignores at", "--seed", "--at", at}); err != nil {
			t.Fatal(err)
		}
		docs, err := NewClient(LoadConfig()).KnowledgeDocs()
		if err != nil {
			t.Fatal(err)
		}
		if len(docs) != 1 {
			t.Fatalf("knowledge docs = %d, want 1", len(docs))
		}
		return docs[0].ID()
	}
	first := knowSeed(firstAt)
	second := knowSeed(replayAt)
	if first != second {
		t.Fatalf("at must not be part of seed identity: %q vs %q", first, second)
	}
	if want := SeedKnowledgeID("seed knowledge ignores at", nil); first != want {
		t.Fatalf("seed id = %q, want %q (at is not identity)", first, want)
	}
	doc, found, err := NewClient(LoadConfig()).GetOne(first)
	if err != nil || !found {
		t.Fatalf("seeded Knowledge missing: found=%v err=%v", found, err)
	}
	if got := str(doc, "at"); got != firstAt {
		t.Fatalf("seeded replay rewrote Knowledge.at = %q, want first write %q", got, firstAt)
	}
}

// --- aglog artifact add --at ----------------------------------------------

func TestArtifactAddExplicitAtCreateAndUpsert(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog artifact at", "explicit at create + upsert"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)

	locator := "arn:aws:ec2:us-east-1:123456789012:instance/i-at"
	wantID := ArtifactID(locator)
	const createAt = "2026-12-08T09:03:00-05:00"
	const upsertAt = "2024-01-02T03:04:05Z"

	out, err := captureStdoutErr(t, func() error {
		return CmdArtifactAdd([]string{"--kind", "aws:ec2:instance", "--locator", locator,
			"--label", "created", "--at", createAt})
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(out) != wantID {
		t.Fatalf("artifact add id = %q, want %q", strings.TrimSpace(out), wantID)
	}
	doc, found, err := c.GetOne(wantID)
	if err != nil || !found {
		t.Fatalf("created artifact missing: found=%v err=%v", found, err)
	}
	if got, want := str(doc, "at"), "2026-12-08T14:03:00Z"; got != want {
		t.Fatalf("created Artifact.at = %q, want %q", got, want)
	}

	// Explicit --at on upsert REPLACES the stored timestamp (the explicit
	// assertion choice), while the label update rides the same write.
	if _, err := captureStdoutErr(t, func() error {
		return CmdArtifactAdd([]string{"--kind", "aws:ec2:instance", "--locator", locator,
			"--label", "upserted", "--at", upsertAt})
	}); err != nil {
		t.Fatal(err)
	}
	doc, _, _ = c.GetOne(wantID)
	if got := str(doc, "at"); got != upsertAt {
		t.Fatalf("upserted Artifact.at = %q, want explicit %q", got, upsertAt)
	}
	if got := str(doc, "label"); got != "upserted" {
		t.Fatalf("upsert did not apply label: %q", got)
	}

	// Omitting --at preserves the stored timestamp (unchanged pre-explicit-at
	// upsert behavior): --at is an explicit assertion, not a default.
	if _, err := captureStdoutErr(t, func() error {
		return CmdArtifactAdd([]string{"--kind", "aws:ec2:instance", "--locator", locator,
			"--label", "upserted-again"})
	}); err != nil {
		t.Fatal(err)
	}
	doc, _, _ = c.GetOne(wantID)
	if got := str(doc, "at"); got != upsertAt {
		t.Fatalf("upsert without --at must preserve at = %q, got %q", upsertAt, got)
	}
	if got := str(doc, "label"); got != "upserted-again" {
		t.Fatalf("second upsert did not apply label: %q", got)
	}
}

func TestArtifactAddInvalidAtLeavesNoArtifact(t *testing.T) {
	c := testClient(t)
	if err := c.CreateDB("aglog artifact at invalid", "invalid at leaves nothing"); err != nil {
		t.Fatal(err)
	}
	if err := c.ApplySchema(SchemaDocs()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGLOG_DB", c.cfg.DB)

	locator := "arn:aws:ec2:us-east-1:123456789012:instance/i-at-invalid"
	_, err := captureStdoutErr(t, func() error {
		return CmdArtifactAdd([]string{"--kind", "aws:ec2:instance", "--locator", locator,
			"--at", "2026-12-08"})
	})
	if err == nil || !strings.Contains(err.Error(), "--at") {
		t.Fatalf("invalid --at error = %v", err)
	}
	if _, found, err := c.GetOne(ArtifactID(locator)); err != nil || found {
		t.Fatalf("invalid --at left an artifact behind: found=%v err=%v", found, err)
	}
}
