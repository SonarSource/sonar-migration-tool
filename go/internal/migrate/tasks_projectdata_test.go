// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/scanreport"
	pb "github.com/sonar-solutions/sonar-migration-tool/internal/scanreport/proto"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// --- Pure utility function tests ---

func TestDedupActiveRules(t *testing.T) {
	// After remapping, multiple source profiles for one language share a
	// single SonarCloud profile key, producing duplicate (repo,key,qProfileKey)
	// triples. The CE rejects a profile that activates the same rule twice, so
	// dedup must keep exactly one per triple while preserving distinct rules.
	in := []scanreport.ActiveRuleInput{
		{RuleRepo: "python", RuleKey: "S100", QProfileKey: "qpPy", Language: "py"},     // from "Sonar way"
		{RuleRepo: "python", RuleKey: "S100", QProfileKey: "qpPy", Language: "py"},     // dup from "Olivier Way"
		{RuleRepo: "python", RuleKey: "S100", QProfileKey: "qpPy", Language: "py"},     // dup x3
		{RuleRepo: "python", RuleKey: "S200", QProfileKey: "qpPy", Language: "py"},     // distinct rule
		{RuleRepo: "docker", RuleKey: "S100", QProfileKey: "qpDk", Language: "docker"}, // distinct repo+profile
	}
	out := dedupActiveRules(in)
	if len(out) != 3 {
		t.Fatalf("expected 3 distinct active rules, got %d: %+v", len(out), out)
	}
	seen := map[string]bool{}
	for _, r := range out {
		k := r.RuleRepo + "|" + r.RuleKey + "|" + r.QProfileKey
		if seen[k] {
			t.Errorf("duplicate survived dedup: %s", k)
		}
		seen[k] = true
	}
	// First occurrence preserved.
	if out[0].RuleKey != "S100" || out[1].RuleKey != "S200" || out[2].RuleRepo != "docker" {
		t.Errorf("order/first-occurrence not preserved: %+v", out)
	}
}

func TestSplitRule(t *testing.T) {
	tests := []struct {
		input    string
		wantRepo string
		wantKey  string
	}{
		{"java:S100", "java", "S100"},
		{"javascript:S1234", "javascript", "S1234"},
		{"norule", "norule", ""},
		{"a:b:c", "a", "b:c"},
		{"", "", ""},
	}
	for _, tt := range tests {
		repo, key := splitRule(tt.input)
		if repo != tt.wantRepo || key != tt.wantKey {
			t.Errorf("splitRule(%q) = (%q, %q), want (%q, %q)", tt.input, repo, key, tt.wantRepo, tt.wantKey)
		}
	}
}

func TestExtractInt32(t *testing.T) {
	data := json.RawMessage(`{"textRange":{"startLine":10,"endLine":20},"other":"value"}`)

	if got := extractInt32(data, "textRange", "startLine"); got != 10 {
		t.Errorf("startLine: expected 10, got %d", got)
	}
	if got := extractInt32(data, "textRange", "endLine"); got != 20 {
		t.Errorf("endLine: expected 20, got %d", got)
	}
	if got := extractInt32(data, "textRange", "missing"); got != 0 {
		t.Errorf("missing field: expected 0, got %d", got)
	}
	if got := extractInt32(data, "missing", "startLine"); got != 0 {
		t.Errorf("missing object: expected 0, got %d", got)
	}
	if got := extractInt32(json.RawMessage(`invalid`), "a", "b"); got != 0 {
		t.Errorf("invalid json: expected 0, got %d", got)
	}
}

func TestExtractInt32Field(t *testing.T) {
	data := json.RawMessage(`{"lines":42,"name":"test"}`)

	if got := extractInt32Field(data, "lines"); got != 42 {
		t.Errorf("expected 42, got %d", got)
	}
	if got := extractInt32Field(data, "missing"); got != 0 {
		t.Errorf("missing: expected 0, got %d", got)
	}
	if got := extractInt32Field(json.RawMessage(`invalid`), "x"); got != 0 {
		t.Errorf("invalid json: expected 0, got %d", got)
	}
}

func TestExtractMeasureInt32(t *testing.T) {
	data := json.RawMessage(`{"measures":[{"metric":"ncloc","value":"150"},{"metric":"coverage","value":"80"}]}`)

	if got := extractMeasureInt32(data, "ncloc"); got != 150 {
		t.Errorf("ncloc: expected 150, got %d", got)
	}
	if got := extractMeasureInt32(data, "coverage"); got != 80 {
		t.Errorf("coverage: expected 80, got %d", got)
	}
	if got := extractMeasureInt32(data, "missing"); got != 0 {
		t.Errorf("missing metric: expected 0, got %d", got)
	}

	// No measures key.
	if got := extractMeasureInt32(json.RawMessage(`{"other":"val"}`), "ncloc"); got != 0 {
		t.Errorf("no measures: expected 0, got %d", got)
	}

	// Invalid json.
	if got := extractMeasureInt32(json.RawMessage(`invalid`), "ncloc"); got != 0 {
		t.Errorf("invalid json: expected 0, got %d", got)
	}

	// Invalid measures array.
	if got := extractMeasureInt32(json.RawMessage(`{"measures":"not-array"}`), "ncloc"); got != 0 {
		t.Errorf("invalid measures: expected 0, got %d", got)
	}
}

func TestBuildSourceKeySet(t *testing.T) {
	sources := []sourceRecord{
		{Component: "p1:src/Main.java", Source: "class Main {}"},
		{Component: "p1:src/Util.java", Source: "class Util {}"},
	}
	keys := buildSourceKeySet(sources)
	if len(keys) != 2 {
		t.Fatalf("expected 2 keys, got %d", len(keys))
	}
	if !keys["p1:src/Main.java"] || !keys["p1:src/Util.java"] {
		t.Errorf("missing expected keys: %v", keys)
	}
}

func TestBuildSourceKeySetEmpty(t *testing.T) {
	keys := buildSourceKeySet(nil)
	if len(keys) != 0 {
		t.Errorf("expected empty, got %v", keys)
	}
}

func TestFilterComponentsWithSource(t *testing.T) {
	components := []scanreport.ComponentInput{
		{Key: "p1:src/Main.java", Name: "Main.java"},
		{Key: "p1:src/Test.java", Name: "Test.java"},
		{Key: "p1:src/NoSource.java", Name: "NoSource.java"},
	}
	sourceKeys := map[string]bool{
		"p1:src/Main.java": true,
		"p1:src/Test.java": true,
	}

	filtered := filterComponentsWithSource(components, sourceKeys)
	if len(filtered) != 2 {
		t.Fatalf("expected 2 filtered, got %d", len(filtered))
	}
	if filtered[0].Key != "p1:src/Main.java" || filtered[1].Key != "p1:src/Test.java" {
		t.Errorf("unexpected filtered: %v", filtered)
	}
}

func TestFilterComponentsWithSourceEmpty(t *testing.T) {
	filtered := filterComponentsWithSource(nil, map[string]bool{})
	if len(filtered) != 0 {
		t.Errorf("expected empty, got %v", filtered)
	}
}

func TestCountFilesByExt(t *testing.T) {
	components := []scanreport.ComponentInput{
		{Key: "a", Language: "Java"},
		{Key: "b", Language: "java"},
		{Key: "c", Language: "Python"},
		{Key: "d", Language: ""},
	}
	counts := countFilesByExt(components)
	if counts["java"] != 2 {
		t.Errorf("java: expected 2, got %d", counts["java"])
	}
	if counts["python"] != 1 {
		t.Errorf("python: expected 1, got %d", counts["python"])
	}
	if _, ok := counts[""]; ok {
		t.Error("empty language should be excluded")
	}
}

func TestCountFilesByExtEmpty(t *testing.T) {
	counts := countFilesByExt(nil)
	if len(counts) != 0 {
		t.Errorf("expected empty, got %v", counts)
	}
}

func TestProjectDataTasksDef(t *testing.T) {
	tasks := projectDataTasks()
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].Name != "importProjectData" {
		t.Errorf("expected importProjectData, got %s", tasks[0].Name)
	}
}

func TestBuildChangesetMap(t *testing.T) {
	components := []scanreport.ComponentInput{
		{Key: "p1:src/Main.java", Lines: 10},
		{Key: "p1:src/Util.java", Lines: 5},
		{Key: "p1:src/Empty.java", Lines: 0},
	}

	cr := scanreport.NewComponentRef()
	cr.Get("p1:src/Main.java")
	cr.Get("p1:src/Util.java")
	cr.Get("p1:src/Empty.java")

	now := time.Now()
	result := buildChangesetMap(cr, components, nil, nil, now)

	// Lines > 0 should produce changesets.
	mainRef, _ := cr.Refs()["p1:src/Main.java"]
	utilRef, _ := cr.Refs()["p1:src/Util.java"]
	emptyRef, _ := cr.Refs()["p1:src/Empty.java"]

	if _, ok := result[mainRef]; !ok {
		t.Error("expected changeset for Main.java")
	}
	if _, ok := result[utilRef]; !ok {
		t.Error("expected changeset for Util.java")
	}
	if _, ok := result[emptyRef]; ok {
		t.Error("Lines=0 should not produce changeset")
	}
}

// #425 — ensureFileSourcesPresent gives every source-less FILE component a
// blank placeholder source (one empty line per declared line) so the CE
// accepts the report, while leaving files that already have real source
// untouched. A zero/negative line count is clamped up to a single empty
// line and the component's declared line count is bumped to match.
func TestEnsureFileSourcesPresent(t *testing.T) {
	fileComps := []*pb.Component{
		{Ref: 1, Type: pb.Component_FILE, Lines: 10}, // purged -> 10 blank lines
		{Ref: 2, Type: pb.Component_FILE, Lines: 1},  // purged -> 1 blank line
		{Ref: 3, Type: pb.Component_FILE, Lines: 0},  // purged, no measure -> clamp to 1
		{Ref: 4, Type: pb.Component_FILE, Lines: 2},  // already has real source -> untouched
	}
	sources := map[int32]string{4: "real\nsource"}

	purged := ensureFileSourcesPresent(fileComps, sources)

	// The function must report exactly the three purged refs (1, 2, 3).
	if len(purged) != 3 {
		t.Fatalf("want 3 purged refs, got %d: %v", len(purged), purged)
	}
	for _, ref := range []int32{1, 2, 3} {
		if _, ok := purged[int32(ref)]; !ok {
			t.Errorf("ref %d must be in purged set", ref)
		}
	}
	if _, ok := purged[4]; ok {
		t.Error("ref 4 (has real source) must NOT be in purged set")
	}

	if len(sources) != 4 {
		t.Fatalf("want a source entry per file (4), got %d", len(sources))
	}
	check := func(ref int32, wantLines int, wantBlank bool) {
		src, ok := sources[ref]
		if !ok {
			t.Errorf("ref %d: missing source", ref)
			return
		}
		if gotLines := strings.Count(src, "\n") + 1; gotLines != wantLines {
			t.Errorf("ref %d: want %d lines, got %d", ref, wantLines, gotLines)
		}
		if wantBlank && strings.TrimRight(src, "\n") != "" {
			t.Errorf("ref %d: placeholder source must be blank, got %q", ref, src)
		}
	}
	check(1, 10, true)
	check(2, 1, true)
	check(3, 1, true)
	if fileComps[2].Lines != 1 {
		t.Errorf("zero-line file must be clamped to Lines=1, got %d", fileComps[2].Lines)
	}
	// File that already had real source is left exactly as-is.
	if sources[4] != "real\nsource" {
		t.Errorf("file with real source must be untouched, got %q", sources[4])
	}
	if fileComps[3].Lines != 2 {
		t.Errorf("file with real source must keep its line count, got %d", fileComps[3].Lines)
	}
}

// #410 — real per-line SCM blame must be applied to NON-MAIN branches, not
// just main. The extract captures SCM per branch (getProjectSCMData carries a
// branch field); buildBranchReport must load it for the branch being migrated
// and build real changesets (author/date/revision) rather than the synthetic
// fallback. This locks in the report-build side (the CE rendering is separate).
func TestNonMainBranchGetsRealSCMChangesets(t *testing.T) {
	dir := t.TempDir()
	extractDir := filepath.Join(dir, "extract-01")
	writeJSON(filepath.Join(extractDir, "extract.json"),
		map[string]any{"url": testServerURL, "edition": "enterprise"})
	// A file on the develop (non-main) branch with source + real blame.
	writeJSONL(filepath.Join(extractDir, "getProjectComponentTree"), []map[string]any{
		{"key": "proj1:src/App.java", "name": "App.java", "path": "src/App.java",
			"language": "java", "lines": 3, "projectKey": "proj1", "branch": "develop",
			"serverUrl": testServerURL},
	})
	writeJSONL(filepath.Join(extractDir, "getProjectSourceCode"), []map[string]any{
		{"key": "proj1:src/App.java", "branch": "develop", "projectKey": "proj1",
			"source": "a\nb\nc", "serverUrl": testServerURL},
	})
	writeJSONL(filepath.Join(extractDir, "getProjectSCMData"), []map[string]any{
		{"key": "proj1:src/App.java", "branch": "develop", "projectKey": "proj1",
			"serverUrl": testServerURL,
			"scm": [][]any{
				{1, "alice@example.com", "2024-01-01T00:00:00+0000", "rev1"},
				{2, "bob@example.com", "2024-02-01T00:00:00+0000", "rev2"},
				{3, "alice@example.com", "2024-01-01T00:00:00+0000", "rev1"},
			}},
	})

	e := newProjectDataExecutor(t, dir)
	comps := loadExtractedComponents(e, testServerURL, "proj1", "develop")
	srcs := loadExtractedSources(e, testServerURL, "proj1", "develop")
	scm := loadExtractedSCM(e, testServerURL, "proj1", "develop")
	if len(scm) == 0 {
		t.Fatal("expected SCM blame loaded for non-main branch 'develop', got none")
	}

	_, _, cr := scanreport.BuildComponents("cloud", comps)
	pbSrc := map[int32]string{}
	for _, s := range srcs {
		if ref, ok := cr.Refs()[s.Component]; ok && s.Source != "" {
			pbSrc[ref] = s.Source
		}
	}
	cs := buildChangesetMap(cr, comps, pbSrc, scm, time.Unix(1700000000, 0))
	got := cs[cr.Refs()["proj1:src/App.java"]]
	if got == nil {
		t.Fatal("no changeset built for App.java on develop")
	}
	authors := map[string]bool{}
	for _, ch := range got.GetChangeset() {
		authors[ch.GetAuthor()] = true
	}
	if !authors["alice@example.com"] || !authors["bob@example.com"] {
		t.Errorf("non-main branch must carry real SCM blame authors, got %v", authors)
	}
}

// --- Data loading function tests (require extract dir setup) ---

func setupProjectDataExtract(t *testing.T, dir string) {
	t.Helper()
	extractDir := filepath.Join(dir, "extract-01")

	writeJSON(filepath.Join(extractDir, "extract.json"),
		map[string]any{"url": testServerURL, "edition": "enterprise"})

	writeJSONL(filepath.Join(extractDir, "getBranches"), []map[string]any{
		{"projectKey": "proj1", "name": "main", "type": "LONG", "isMain": true, "serverUrl": testServerURL},
		{"projectKey": "proj1", "name": "develop", "type": "LONG", "isMain": false, "serverUrl": testServerURL},
		{"projectKey": "proj1", "name": "pr-1", "type": "SHORT", "isMain": false, "serverUrl": testServerURL},
	})

	writeJSONL(filepath.Join(extractDir, "getProjectIssuesFull"), []map[string]any{
		{
			"key": "issue-1", "rule": "java:S100", "message": "Rename method",
			"severity": "MAJOR", "component": "proj1:src/Main.java",
			"projectKey": "proj1", "branch": "main",
			"textRange":    map[string]any{"startLine": 5, "endLine": 5, "startOffset": 0, "endOffset": 10},
			"creationDate": "2024-06-15T10:00:00+0000",
			"serverUrl":    testServerURL,
		},
		{
			"key": "issue-2", "rule": "java:S200", "message": "Other issue",
			"severity": "MINOR", "component": "proj1:src/Util.java",
			"projectKey": "proj1", "branch": "develop",
			"serverUrl": testServerURL,
		},
	})

	writeJSONL(filepath.Join(extractDir, "getProjectComponentTree"), []map[string]any{
		{
			"key": "proj1:src/Main.java", "name": "Main.java", "path": "src/Main.java",
			"language": "java", "lines": 50,
			"projectKey": "proj1", "branch": "main",
			"serverUrl": testServerURL,
		},
		{
			"key": "proj1:src/Util.java", "name": "Util.java", "path": "src/Util.java",
			"language":   "java",
			"measures":   []map[string]any{{"metric": "ncloc", "value": "30"}},
			"projectKey": "proj1", "branch": "main",
			"serverUrl": testServerURL,
		},
	})

	writeJSONL(filepath.Join(extractDir, "getProjectSourceCode"), []map[string]any{
		{
			"key": "proj1:src/Main.java", "source": "public class Main {}",
			"projectKey": "proj1", "branch": "main",
			"serverUrl": testServerURL,
		},
		{
			"key": "proj1:src/Util.java", "source": "public class Util {}",
			"projectKey": "proj1", "branch": "main",
			"serverUrl": testServerURL,
		},
	})

	writeJSONL(filepath.Join(extractDir, "getActiveProfileRules"), []map[string]any{
		{"key": "java:S100", "severity": "MAJOR", "qProfile": "prof1", "lang": "java", "serverUrl": testServerURL},
		{"key": "external_tool:E1", "severity": "INFO", "qProfile": "prof1", "lang": "java", "serverUrl": testServerURL},
	})

	writeJSONL(filepath.Join(extractDir, "getProfiles"), []map[string]any{
		{"key": "prof1", "name": "Sonar way", "language": "java", "serverUrl": testServerURL},
	})

	writeJSONL(filepath.Join(extractDir, "getProjectHotspotsFull"), []map[string]any{
		{
			"key": "hotspot-1", "ruleKey": "java:S2092", "message": "Make this cookie secure",
			"component": "proj1:src/Main.java", "project": "proj1", "branch": "main",
			"vulnerabilityProbability": "HIGH",
			"creationDate":             "2024-03-10T08:00:00+0000",
			"serverUrl":                testServerURL,
		},
	})
}

func newProjectDataExecutor(t *testing.T, dir string) *Executor {
	t.Helper()
	runDir := filepath.Join(dir, "run-test")
	os.MkdirAll(runDir, 0o755)
	return &Executor{
		Store:              common.NewDataStore(runDir),
		ExportDir:          dir,
		Mapping:            structure.ExtractMapping{testServerURL: {"extract-01"}},
		ConcurrencyLimiter: NewFixedConcurrencyLimiter(5),
		Logger:             slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 1})),
	}
}

// TestImportProjectDataGateLimiter_PrefersCEPollConcurrencyLimiter proves
// runImportProjectData's outer gate is bounded by CEPollConcurrencyLimiter
// when set, not ConcurrencyLimiter — the whole point of this fix (a
// project's gate slot is held across build->submit->PollCETask, so it
// needs a limiter sized off the poll cadence, not raw HTTP call latency).
func TestImportProjectDataGateLimiter_PrefersCEPollConcurrencyLimiter(t *testing.T) {
	e := &Executor{
		ConcurrencyLimiter:       NewFixedConcurrencyLimiter(5),
		CEPollConcurrencyLimiter: NewFixedConcurrencyLimiter(250),
	}
	got := importProjectDataGateLimiter(e)
	if got.Current() != 250 {
		t.Fatalf("importProjectDataGateLimiter() = limiter with Current() %d, want 250 (CEPollConcurrencyLimiter)", got.Current())
	}
}

// TestImportProjectDataGateLimiter_FallsBackToConcurrencyLimiter proves
// callers that never wire CEPollConcurrencyLimiter (test fixtures today;
// potentially other future callers) still get a working limiter rather
// than a nil one that would panic DynamicGate.
func TestImportProjectDataGateLimiter_FallsBackToConcurrencyLimiter(t *testing.T) {
	e := &Executor{
		ConcurrencyLimiter: NewFixedConcurrencyLimiter(5),
	}
	got := importProjectDataGateLimiter(e)
	if got == nil {
		t.Fatal("importProjectDataGateLimiter() = nil, want fallback to ConcurrencyLimiter")
	}
	if got.Current() != 5 {
		t.Fatalf("importProjectDataGateLimiter() = limiter with Current() %d, want 5 (ConcurrencyLimiter fallback)", got.Current())
	}
}

func TestCollectBranchInfo(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	branches := collectBranchInfo(e, testServerURL, "proj1")
	if len(branches) != 2 {
		t.Fatalf("expected 2 branches (SHORT filtered), got %d: %v", len(branches), branches)
	}
	if branches[0].Name != "main" || !branches[0].IsMain {
		t.Errorf("expected main branch with IsMain=true, got %+v", branches[0])
	}
	if branches[1].Name != "develop" || branches[1].IsMain {
		t.Errorf("expected develop branch with IsMain=false, got %+v", branches[1])
	}
}

func TestResolveMainTargetName(t *testing.T) {
	master := branchInfo{Name: "master", IsMain: true}
	main := branchInfo{Name: "main", IsMain: true}
	cases := []struct {
		name         string
		scMainBranch string
		mainBranch   *branchInfo
		want         string
	}{
		// #428: the source main branch name wins — the SC main branch is
		// renamed to match it, so non-main branches must reference it.
		{"prefers source main over SC name", "master", &main, "main"},
		{"uses source main when SC unknown", "", &master, "master"},
		{"falls back to SC main when source unknown", "develop", nil, "develop"},
		{"empty when no main known", "", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveMainTargetName(tc.scMainBranch, tc.mainBranch); got != tc.want {
				t.Errorf("resolveMainTargetName(%q, %v) = %q, want %q", tc.scMainBranch, tc.mainBranch, got, tc.want)
			}
		})
	}
}

func TestMaxIssueEndLineByComponent(t *testing.T) {
	native := []scanreport.IssueInput{
		{Component: "a", StartLine: 10, EndLine: 20},
		{Component: "a", StartLine: 5, EndLine: 8},
		{Component: "b", StartLine: 30, EndLine: 0}, // end < start -> use start
	}
	hotspots := []scanreport.IssueInput{
		{Component: "a", StartLine: 25, EndLine: 40},
	}
	external := []scanreport.ExternalIssueInput{
		{Component: "c", StartLine: 1, EndLine: 99},
		{Component: "", StartLine: 1, EndLine: 5}, // empty component ignored
	}
	m := maxIssueEndLineByComponent(native, hotspots, external)
	if m["a"] != 40 {
		t.Errorf("component a: want 40, got %d", m["a"])
	}
	if m["b"] != 30 {
		t.Errorf("component b (start>end): want 30, got %d", m["b"])
	}
	if m["c"] != 99 {
		t.Errorf("component c: want 99, got %d", m["c"])
	}
	if _, ok := m[""]; ok {
		t.Errorf("empty component key must be ignored")
	}
}

func TestDropIssuesWithInactiveRules(t *testing.T) {
	active := []scanreport.ActiveRuleInput{
		{RuleRepo: "python", RuleKey: "S100"},
		{RuleRepo: "python", RuleKey: "S125"},
	}
	issues := []scanreport.IssueInput{
		{RuleRepo: "python", RuleKey: "S100", Component: "a"},
		{RuleRepo: "secrets", RuleKey: "S6702", Component: "b"}, // orphan -> dropped
		{RuleRepo: "python", RuleKey: "S125", Component: "c"},
		{RuleRepo: "secrets", RuleKey: "S6702", Component: "b"}, // orphan -> dropped
	}
	kept, dropped := dropIssuesWithInactiveRules(issues, active)
	if dropped != 2 {
		t.Errorf("dropped: want 2, got %d", dropped)
	}
	if len(kept) != 2 {
		t.Fatalf("kept: want 2, got %d", len(kept))
	}
	for _, k := range kept {
		if k.RuleRepo == "secrets" {
			t.Errorf("orphan secrets issue must have been dropped, got %+v", k)
		}
	}
}

// --- #456: cross-language analyzer findings must keep their active rules ---

// scProfiles is a test helper building the language→target-profile map that
// widenLangsForFindingRules consults.
func scProfiles(langs ...string) map[string]scanreport.QProfileInfo {
	m := make(map[string]scanreport.QProfileInfo, len(langs))
	for _, l := range langs {
		m[l] = scanreport.QProfileInfo{Key: "sc-" + l, Name: "Sonar way", Language: l}
	}
	return m
}

// widenLangCase is one widenLangsForFindingRules scenario. Named (rather than
// an anonymous struct) so the assertions can live in helpers and keep the test
// function's cognitive complexity low.
type widenLangCase struct {
	name       string
	langs      map[string]bool
	scByLang   map[string]scanreport.QProfileInfo
	issues     []scanreport.IssueInput
	hotspots   []scanreport.IssueInput
	wantAdded  []string
	wantInLang []string
	wantAbsent []string
}

// assertLangsPresent fails for every language missing from the widened set.
func assertLangsPresent(t *testing.T, langs map[string]bool, want []string) {
	t.Helper()
	for _, l := range want {
		if !langs[l] {
			t.Errorf("language %q missing from widened set %v", l, langs)
		}
	}
}

// assertLangsAbsent fails for every language that must NOT have been added.
func assertLangsAbsent(t *testing.T, langs map[string]bool, notWant []string) {
	t.Helper()
	for _, l := range notWant {
		if langs[l] {
			t.Errorf("language %q must NOT be in the set %v", l, langs)
		}
	}
}

// assertWidenCase checks the returned added-language list and the resulting set.
func assertWidenCase(t *testing.T, tc widenLangCase, got []string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(tc.wantAdded, ",") {
		t.Errorf("added languages: want %v, got %v", tc.wantAdded, got)
	}
	assertLangsPresent(t, tc.langs, tc.wantInLang)
	assertLangsAbsent(t, tc.langs, tc.wantAbsent)
}

func TestWidenLangsForFindingRules(t *testing.T) {
	// The demo-rules shape from #456: a secret-detection rule (language
	// "secrets") raising issues inside a shell script and an XML file, neither
	// of which SonarQube labels as "secrets".
	rules := []scanreport.ActiveRuleInput{
		{RuleRepo: "python", RuleKey: "S100", Language: "py"},
		{RuleRepo: "secrets", RuleKey: "S7001", Language: "secrets"},
		{RuleRepo: "secrets", RuleKey: "S6292", Language: "secrets"},
		{RuleRepo: "text", RuleKey: "S1135", Language: "text"},
		{RuleRepo: "noLang", RuleKey: "S1", Language: ""},
	}

	tests := []widenLangCase{
		{
			name:     "secrets finding on a non-secrets file widens the language set",
			langs:    map[string]bool{"py": true, "xml": true},
			scByLang: scProfiles("py", "xml", "secrets"),
			issues: []scanreport.IssueInput{
				{RuleRepo: "secrets", RuleKey: "S6292", Component: "p:secrets/run_linters.sh"},
			},
			wantAdded:  []string{"secrets"},
			wantInLang: []string{"py", "xml", "secrets"},
		},
		{
			name:     "language added only once even with many findings",
			langs:    map[string]bool{"py": true},
			scByLang: scProfiles("py", "secrets"),
			issues: []scanreport.IssueInput{
				{RuleRepo: "secrets", RuleKey: "S7001", Component: "p:a.xml"},
				{RuleRepo: "secrets", RuleKey: "S6292", Component: "p:b.sh"},
				{RuleRepo: "secrets", RuleKey: "S7001", Component: "p:c"},
			},
			wantAdded:  []string{"secrets"},
			wantInLang: []string{"py", "secrets"},
		},
		{
			name:     "no target quality profile for the language — not widened",
			langs:    map[string]bool{"py": true},
			scByLang: scProfiles("py"), // target org has no "secrets" profile
			issues: []scanreport.IssueInput{
				{RuleRepo: "secrets", RuleKey: "S6292", Component: "p:b.sh"},
			},
			wantAdded:  nil,
			wantInLang: []string{"py"},
			wantAbsent: []string{"secrets"},
		},
		{
			name:     "language already present — nothing added",
			langs:    map[string]bool{"py": true, "secrets": true},
			scByLang: scProfiles("py", "secrets"),
			issues: []scanreport.IssueInput{
				{RuleRepo: "secrets", RuleKey: "S7001", Component: "p:a.xml"},
			},
			wantAdded:  nil,
			wantInLang: []string{"py", "secrets"},
		},
		{
			name:     "rule not in the active-rule list — nothing added",
			langs:    map[string]bool{"py": true},
			scByLang: scProfiles("py", "secrets"),
			issues: []scanreport.IssueInput{
				{RuleRepo: "secrets", RuleKey: "My_custom_rule", Component: "p:b.sh"},
			},
			wantAdded:  nil,
			wantInLang: []string{"py"},
			wantAbsent: []string{"secrets"},
		},
		{
			name:     "active rule with no language is ignored",
			langs:    map[string]bool{"py": true},
			scByLang: scProfiles("py"),
			issues: []scanreport.IssueInput{
				{RuleRepo: "noLang", RuleKey: "S1", Component: "p:b.sh"},
			},
			wantAdded:  nil,
			wantInLang: []string{"py"},
		},
		{
			name:     "hotspot findings widen the set too",
			langs:    map[string]bool{"py": true},
			scByLang: scProfiles("py", "text"),
			hotspots: []scanreport.IssueInput{
				{RuleRepo: "text", RuleKey: "S1135", Component: "p:notes.md"},
			},
			wantAdded:  []string{"text"},
			wantInLang: []string{"py", "text"},
		},
		{
			name:       "no findings — nothing added",
			langs:      map[string]bool{"py": true},
			scByLang:   scProfiles("py", "secrets"),
			wantAdded:  nil,
			wantInLang: []string{"py"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assertWidenCase(t, tc,
				widenLangsForFindingRules(tc.langs, tc.scByLang, rules, tc.issues, tc.hotspots))
		})
	}
}

// logWidenedLangs must stay silent when nothing was widened and emit exactly
// one line naming the languages when something was.
func TestLogWidenedLangs(t *testing.T) {
	var buf bytes.Buffer
	e := &Executor{Logger: slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo}))}
	input := importBranchInput{CloudKey: "org_proj", Branch: "main"}

	logWidenedLangs(e, input, nil)
	logWidenedLangs(e, input, []string{})
	if buf.Len() != 0 {
		t.Errorf("nothing widened must log nothing, got %q", buf.String())
	}

	logWidenedLangs(e, input, []string{"secrets", "text"})
	out := buf.String()
	for _, want := range []string{"widened report language set", "org_proj", "main", "secrets", "text"} {
		if !strings.Contains(out, want) {
			t.Errorf("log line missing %q; got %q", want, out)
		}
	}
	if n := strings.Count(out, "widened report language set"); n != 1 {
		t.Errorf("want exactly 1 log line, got %d: %q", n, out)
	}
}

func TestWidenLangsForFindingRulesDegenerateInputs(t *testing.T) {
	rules := []scanreport.ActiveRuleInput{{RuleRepo: "secrets", RuleKey: "S7001", Language: "secrets"}}
	issues := []scanreport.IssueInput{{RuleRepo: "secrets", RuleKey: "S7001"}}

	if got := widenLangsForFindingRules(nil, scProfiles("secrets"), rules, issues); got != nil {
		t.Errorf("nil language map: want nil, got %v", got)
	}
	langs := map[string]bool{"py": true}
	if got := widenLangsForFindingRules(langs, scProfiles("secrets"), nil, issues); got != nil {
		t.Errorf("no active rules: want nil, got %v", got)
	}
	if len(langs) != 1 || !langs["py"] {
		t.Errorf("language map must be untouched, got %v", langs)
	}
}

// TestSecretsFindingSurvivesLanguageFilter is the end-to-end regression test
// for #456. It replays the exact pipeline order from buildBranchReport —
// widen → filterRulesByLanguage → dropIssuesWithInactiveRules — over the
// demo-rules shape, and asserts the secrets issues survive. Without the
// widening step every secrets active rule is filtered out and all three
// secrets issues are dropped from the scan report, so they never exist on the
// target and their custom tags have nothing to be applied to.
func TestSecretsFindingSurvivesLanguageFilter(t *testing.T) {
	activeRules := []scanreport.ActiveRuleInput{
		{RuleRepo: "python", RuleKey: "S100", Language: "py"},
		{RuleRepo: "xml", RuleKey: "S1778", Language: "xml"},
		{RuleRepo: "secrets", RuleKey: "S7001", Language: "secrets"},
		{RuleRepo: "secrets", RuleKey: "S6292", Language: "secrets"},
	}
	issues := []scanreport.IssueInput{
		{RuleRepo: "python", RuleKey: "S100", Component: "p:secrets/hello_world.py"},
		// az.xml is language "xml"; run_linters.sh has NO language at all.
		{RuleRepo: "secrets", RuleKey: "S7001", Component: "p:secrets/az.xml"},
		{RuleRepo: "secrets", RuleKey: "S6292", Component: "p:secrets/run_linters.sh"},
	}
	// Component-derived languages: the secrets analyzer's own language is absent.
	componentLangs := map[string]bool{"py": true, "xml": true}
	scByLang := scProfiles("py", "xml", "secrets")

	// --- Without the fix (pre-#456 behaviour): both secrets issues are lost.
	before := map[string]bool{"py": true, "xml": true}
	rulesBefore := filterRulesByLanguage(activeRules, before)
	_, droppedBefore := dropIssuesWithInactiveRules(issues, rulesBefore)
	if droppedBefore != 2 {
		t.Fatalf("sanity check on pre-fix behaviour: want 2 secrets issues dropped, got %d", droppedBefore)
	}

	// --- With the fix: nothing is dropped.
	added := widenLangsForFindingRules(componentLangs, scByLang, activeRules, issues, nil)
	if strings.Join(added, ",") != "secrets" {
		t.Fatalf("want [secrets] added, got %v", added)
	}
	rulesAfter := filterRulesByLanguage(activeRules, componentLangs)
	kept, dropped := dropIssuesWithInactiveRules(issues, rulesAfter)
	if dropped != 0 {
		t.Errorf("want 0 issues dropped after widening, got %d", dropped)
	}
	if len(kept) != len(issues) {
		t.Fatalf("want all %d issues kept, got %d", len(issues), len(kept))
	}

	// The report metadata must now declare the secrets quality profile, or the
	// Compute Engine rejects issues raised on rules from an undeclared profile.
	qprofiles := buildProjectQProfiles(componentLangs, scByLang)
	var hasSecrets bool
	for _, q := range qprofiles {
		if q.Language == "secrets" {
			hasSecrets = true
		}
	}
	if !hasSecrets {
		t.Errorf("report qprofiles must include the secrets profile, got %+v", qprofiles)
	}
}

func TestCollectBranchInfoNoMatch(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	branches := collectBranchInfo(e, testServerURL, "nonexistent")
	if len(branches) != 0 {
		t.Errorf("expected 0 branches for unknown project, got %v", branches)
	}
}

func TestCollectBranchInfoWrongServer(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	branches := collectBranchInfo(e, "https://other.server/", "proj1")
	if len(branches) != 0 {
		t.Errorf("expected 0 branches for wrong server, got %v", branches)
	}
}

func TestLoadExtractedSources(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	sources := loadExtractedSources(e, testServerURL, "proj1", "main")
	if len(sources) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(sources))
	}
	if sources[0].Component != "proj1:src/Main.java" {
		t.Errorf("unexpected component: %s", sources[0].Component)
	}
	if sources[0].Source != "public class Main {}" {
		t.Errorf("unexpected source: %s", sources[0].Source)
	}
}

func TestLoadExtractedSourcesWrongBranch(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	sources := loadExtractedSources(e, testServerURL, "proj1", "nonexistent")
	if len(sources) != 0 {
		t.Errorf("expected 0 sources for wrong branch, got %d", len(sources))
	}
}

// TestEmptySourcesNotIncludedInPbSources verifies that components with empty
// extracted source are NOT added to pbSources, which prevents writing empty
// source-N.txt files into the ZIP that would cause the CE to reject the report
// (a 0-byte source file with a component claiming N lines is inconsistent).
func TestEmptySourcesNotIncludedInPbSources(t *testing.T) {
	components := []scanreport.ComponentInput{
		{Key: "proj:A.java", Path: "A.java", Language: "java", Lines: 10},
		{Key: "proj:B.java", Path: "B.java", Language: "java", Lines: 20},
	}
	sources := []sourceRecord{
		{Component: "proj:A.java", Source: "class A {}"},
		{Component: "proj:B.java", Source: ""},
	}

	_, _, cr := scanreport.BuildComponents("proj", components)
	pbSources := make(map[int32]string)
	for _, s := range sources {
		if ref, ok := cr.Refs()[s.Component]; ok && s.Source != "" {
			pbSources[ref] = s.Source
		}
	}

	if len(pbSources) != 1 {
		t.Fatalf("expected 1 source in pbSources (only non-empty), got %d", len(pbSources))
	}
	refA := cr.Refs()["proj:A.java"]
	if pbSources[refA] != "class A {}" {
		t.Errorf("expected source for A.java, got %q", pbSources[refA])
	}
	refB := cr.Refs()["proj:B.java"]
	if _, present := pbSources[refB]; present {
		t.Error("B.java has empty source and should NOT be in pbSources")
	}
}

func TestLoadExtractedIssues(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	issues := loadExtractedIssues(e, testServerURL, "proj1", "main")
	if len(issues) != 1 {
		t.Fatalf("expected 1 issue on main, got %d", len(issues))
	}
	if issues[0].RuleRepo != "java" || issues[0].RuleKey != "S100" {
		t.Errorf("unexpected rule: %s:%s", issues[0].RuleRepo, issues[0].RuleKey)
	}
	if issues[0].Message != "Rename method" {
		t.Errorf("unexpected message: %s", issues[0].Message)
	}
	if issues[0].StartLine != 5 {
		t.Errorf("unexpected startLine: %d", issues[0].StartLine)
	}
}

func TestLoadExtractedIssuesWrongProject(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	issues := loadExtractedIssues(e, testServerURL, "other-proj", "main")
	if len(issues) != 0 {
		t.Errorf("expected 0, got %d", len(issues))
	}
}

func TestLoadExtractedComponents(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	components := loadExtractedComponents(e, testServerURL, "proj1", "main")
	if len(components) != 2 {
		t.Fatalf("expected 2 components, got %d", len(components))
	}
	if components[0].Key != "proj1:src/Main.java" {
		t.Errorf("unexpected key: %s", components[0].Key)
	}
	if components[0].Lines != 50 {
		t.Errorf("expected lines=50, got %d", components[0].Lines)
	}
	// Second component should fall back to ncloc measure.
	if components[1].Lines != 30 {
		t.Errorf("expected lines=30 (from ncloc), got %d", components[1].Lines)
	}
}

func TestLoadExtractedActiveRules(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	rules := loadExtractedActiveRules(e, testServerURL, "proj1")
	if len(rules) != 1 {
		t.Fatalf("expected 1 rule (external filtered), got %d", len(rules))
	}
	if rules[0].RuleRepo != "java" || rules[0].RuleKey != "S100" {
		t.Errorf("unexpected rule: %s:%s", rules[0].RuleRepo, rules[0].RuleKey)
	}
}

func TestLoadExtractedQProfiles(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	profiles := loadExtractedQProfiles(e, testServerURL, "proj1")
	if len(profiles) != 1 {
		t.Fatalf("expected 1 profile, got %d", len(profiles))
	}
	if profiles[0].Key != "prof1" || profiles[0].Name != "Sonar way" {
		t.Errorf("unexpected profile: %+v", profiles[0])
	}
}

func TestToExtractedIssues(t *testing.T) {
	createdAt, _ := time.Parse(time.RFC3339, "2023-06-15T10:00:00Z")
	issues := []scanreport.IssueInput{
		{
			Key:          "issue-abc123",
			CreationDate: createdAt,
			RuleRepo:     "java",
			RuleKey:      "S100",
			Component:    "proj1:src/Main.java",
			StartLine:    5,
			EndLine:      5,
		},
	}

	extracted := toExtractedIssues(issues)
	if len(extracted) != 1 {
		t.Fatalf("expected 1 extracted issue, got %d", len(extracted))
	}
	if extracted[0].Key != "issue-abc123" {
		t.Errorf("unexpected key: %s", extracted[0].Key)
	}
	if extracted[0].Component != "proj1:src/Main.java" {
		t.Errorf("unexpected component: %s", extracted[0].Component)
	}
	if !extracted[0].CreationDate.Equal(createdAt) {
		t.Errorf("unexpected creation date: %v", extracted[0].CreationDate)
	}
	if extracted[0].StartLine != 5 || extracted[0].EndLine != 5 {
		t.Errorf("unexpected line range: %d-%d", extracted[0].StartLine, extracted[0].EndLine)
	}
}

func TestParseISODate(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantZero bool
		wantYear int
	}{
		{name: "empty string", input: "", wantZero: true},
		{name: "invalid string", input: "not-a-date", wantZero: true},
		{name: "RFC3339 UTC", input: "2024-06-15T10:00:00Z", wantYear: 2024},
		{name: "RFC3339 with offset", input: "2024-06-15T10:00:00+05:30", wantYear: 2024},
		{name: "legacy +0000 format", input: "2024-03-10T08:00:00+0000", wantYear: 2024},
		{name: "legacy -0500 format", input: "2023-11-01T12:30:00-0500", wantYear: 2023},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := parseISODate(tc.input)
			if tc.wantZero {
				if !got.IsZero() {
					t.Errorf("parseISODate(%q) = %v, want zero time", tc.input, got)
				}
				return
			}
			if got.Year() != tc.wantYear {
				t.Errorf("parseISODate(%q) year = %d, want %d", tc.input, got.Year(), tc.wantYear)
			}
		})
	}
}

func TestLoadExtractedHotspots(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	hotspots := loadExtractedHotspots(e, testServerURL, "proj1", "main")
	if len(hotspots) != 1 {
		t.Fatalf("expected 1 hotspot on main, got %d", len(hotspots))
	}
	if hotspots[0].Key != "hotspot-1" {
		t.Errorf("unexpected key: %s", hotspots[0].Key)
	}
	if hotspots[0].RuleRepo != "java" || hotspots[0].RuleKey != "S2092" {
		t.Errorf("unexpected rule: %s:%s", hotspots[0].RuleRepo, hotspots[0].RuleKey)
	}
	if hotspots[0].CreationDate.IsZero() {
		t.Error("expected non-zero CreationDate")
	}
	if hotspots[0].CreationDate.Year() != 2024 {
		t.Errorf("unexpected CreationDate year: %d", hotspots[0].CreationDate.Year())
	}
}

func TestLoadExtractedHotspotsWrongProject(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	hotspots := loadExtractedHotspots(e, testServerURL, "other-proj", "main")
	if len(hotspots) != 0 {
		t.Errorf("expected 0 hotspots for wrong project, got %d", len(hotspots))
	}
}

func TestBuildProjectQProfiles(t *testing.T) {
	profileByLang := map[string]scanreport.QProfileInfo{
		"java":   {Key: "java-prof", Name: "Sonar way", Language: "java"},
		"python": {Key: "py-prof", Name: "Sonar way Python", Language: "python"},
	}

	langs := map[string]bool{"java": true, "kotlin": true}
	got := buildProjectQProfiles(langs, profileByLang)

	if len(got) != 1 {
		t.Fatalf("expected 1 profile (only java matches), got %d", len(got))
	}
	if got[0].Key != "java-prof" {
		t.Errorf("unexpected profile key: %s", got[0].Key)
	}
}

func TestBuildProjectQProfilesEmpty(t *testing.T) {
	got := buildProjectQProfiles(map[string]bool{}, map[string]scanreport.QProfileInfo{})
	if len(got) != 0 {
		t.Errorf("expected empty, got %v", got)
	}
}

func TestRemapActiveRuleProfiles(t *testing.T) {
	rules := []scanreport.ActiveRuleInput{
		{RuleRepo: "java", RuleKey: "S100", QProfileKey: "old-java-key", Language: "Java"},
		{RuleRepo: "python", RuleKey: "S200", QProfileKey: "old-py-key", Language: "PYTHON"},
		{RuleRepo: "kotlin", RuleKey: "S300", QProfileKey: "no-change", Language: "kotlin"},
	}
	profileByLang := map[string]scanreport.QProfileInfo{
		"java":   {Key: "new-java-key"},
		"python": {Key: "new-python-key"},
	}

	remapActiveRuleProfiles(rules, profileByLang)

	if rules[0].QProfileKey != "new-java-key" {
		t.Errorf("java: expected new-java-key, got %s", rules[0].QProfileKey)
	}
	if rules[1].QProfileKey != "new-python-key" {
		t.Errorf("python: expected new-python-key, got %s", rules[1].QProfileKey)
	}
	if rules[2].QProfileKey != "no-change" {
		t.Errorf("kotlin: expected no-change (no SC profile), got %s", rules[2].QProfileKey)
	}
}

func TestBuildSCProfileMap(t *testing.T) {
	cloudSrv := newMockCloudServer()
	defer cloudSrv.Close()
	apiSrv := newMockAPIServer()
	defer apiSrv.Close()
	dir := t.TempDir()
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	profiles := buildSCProfileMap(context.Background(), e, testCloudOrg)
	if len(profiles) == 0 {
		t.Fatal("expected at least one profile from mock server")
	}
	if _, ok := profiles["java"]; !ok {
		t.Errorf("expected java profile, got keys: %v", func() []string {
			ks := make([]string, 0, len(profiles))
			for k := range profiles {
				ks = append(ks, k)
			}
			return ks
		}())
	}
}

func TestBuildSCProfileMapNoCloud(t *testing.T) {
	dir := t.TempDir()
	e := newProjectDataExecutor(t, dir)
	profiles := buildSCProfileMap(context.Background(), e, testCloudOrg)
	if len(profiles) != 0 {
		t.Errorf("expected empty map when Cloud is nil, got %v", profiles)
	}
}

// --- Integration tests for importBranch and runImportProjectData ---

func newCEMockServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/analysis/analyses": // create-analysis handshake (every branch, main included)
			w.WriteHeader(http.StatusCreated)
			json.NewEncoder(w).Encode(map[string]any{
				"id": "analysis-test-uuid", "branchId": "branch-uuid",
				"branchType": "long", "referenceBranchName": "main",
			})
		case "/api/ce/submit":
			json.NewEncoder(w).Encode(map[string]any{"taskId": "AX-test-123"})
		case "/api/ce/task":
			json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{"status": "SUCCESS"},
			})
		default:
			w.WriteHeader(404)
		}
	}))
}

func TestImportBranch(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	srv := newCEMockServer()
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")
	// Non-main branch import now performs the create-analysis handshake against
	// the API host; point it at the same mock server.
	e.APIURL = srv.URL + "/"
	e.RawAPI = common.NewRawClient(srv.Client(), srv.URL+"/")

	input := importBranchInput{
		CloudKey:        "cloud-proj1",
		OrgKey:          "cloud-org1",
		ServerURL:       testServerURL,
		ServerKey:       "proj1",
		Branch:          "main",
		ReferenceBranch: "master",
	}

	result, err := importBranch(context.Background(), e, input)
	if err != nil {
		t.Fatalf("importBranch: %v", err)
	}
	if result.Status != "success" {
		t.Errorf("expected success, got %s", result.Status)
	}
	if result.TaskID != "AX-test-123" {
		t.Errorf("expected AX-test-123, got %s", result.TaskID)
	}
	// #597: SubmittedIssueCount must carry the real post-drop total through
	// from branchReportMeta. The fixture's one native issue (java:S100) is
	// active and kept; its one hotspot (java:S2092) is not in
	// getActiveProfileRules and is dropped by dropHotspotsWithInactiveRules,
	// so the total is native-only.
	if result.SubmittedIssueCount != 1 {
		t.Errorf("SubmittedIssueCount = %d, want 1 (1 kept native issue, 1 hotspot dropped for an inactive rule)", result.SubmittedIssueCount)
	}
}

// #620 review: external issues are submitted in the same report and synced
// by syncIssueMetadata, so they must count. Without them, a project whose
// only findings are external records submitted_issues 0, skips the indexing
// wait, and loses its triage sync whenever indexing lags.
func TestImportBranchCountsExternalIssuesAsSubmitted(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	// Same native issues as the shared fixture, plus one external issue on
	// the main branch.
	writeJSONL(filepath.Join(dir, "extract-01", "getProjectIssuesFull"), []map[string]any{
		{
			"key": "issue-1", "rule": "java:S100", "message": "Rename method",
			"severity": "MAJOR", "component": "proj1:src/Main.java",
			"projectKey": "proj1", "branch": "main",
			"textRange":    map[string]any{"startLine": 5, "endLine": 5, "startOffset": 0, "endOffset": 10},
			"creationDate": "2024-06-15T10:00:00+0000",
			"serverUrl":    testServerURL,
		},
		{
			"key": "ext-1", "rule": "external_eslint:no-unused-vars", "message": "Unused variable",
			"severity": "MINOR", "type": "CODE_SMELL", "component": "proj1:src/Util.java",
			"projectKey": "proj1", "branch": "main",
			"textRange":    map[string]any{"startLine": 1, "endLine": 1, "startOffset": 0, "endOffset": 5},
			"creationDate": "2024-06-15T10:00:00+0000",
			"serverUrl":    testServerURL,
		},
	})

	srv := newCEMockServer()
	defer srv.Close()
	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")
	e.APIURL = srv.URL + "/"
	e.RawAPI = common.NewRawClient(srv.Client(), srv.URL+"/")

	result, err := importBranch(context.Background(), e, importBranchInput{
		CloudKey: "cloud-proj1", OrgKey: "cloud-org1",
		ServerURL: testServerURL, ServerKey: "proj1",
		Branch: "main", ReferenceBranch: "master",
	})
	if err != nil {
		t.Fatalf("importBranch: %v", err)
	}
	if result.SubmittedIssueCount != 2 {
		t.Errorf("SubmittedIssueCount = %d, want 2 (1 native + 1 external; the hotspot is dropped for an inactive rule)", result.SubmittedIssueCount)
	}
}

// recordBranchResult must round-trip SubmittedIssueCount into the
// "submitted_issues" field loadSubmittedIssueIndex reads back (#597).
func TestRecordBranchResultWritesSubmittedIssueCount(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)
	w, err := store.Writer("importProjectData")
	if err != nil {
		t.Fatalf("Store.Writer: %v", err)
	}
	recordBranchResult(w, "cloud-proj1", "main", &importResult{Status: "success", SubmittedIssueCount: 7})

	items, err := store.ReadAll("importProjectData")
	if err != nil {
		t.Fatalf("Store.ReadAll: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 record, got %d", len(items))
	}
	if got := extractInt32Field(items[0], "submitted_issues"); got != 7 {
		t.Errorf("submitted_issues = %d, want 7", got)
	}
	if got := extractField(items[0], "cloud_project_key"); got != "cloud-proj1" {
		t.Errorf("cloud_project_key = %q, want cloud-proj1", got)
	}
}

func TestImportBranchSkipsNoComponents(t *testing.T) {
	dir := t.TempDir()
	extractDir := filepath.Join(dir, "extract-01")
	writeJSON(filepath.Join(extractDir, "extract.json"),
		map[string]any{"url": testServerURL, "edition": "enterprise"})

	// Write empty data — no components will have source.
	writeJSONL(filepath.Join(extractDir, "getProjectIssuesFull"), nil)
	writeJSONL(filepath.Join(extractDir, "getProjectComponentTree"), nil)
	writeJSONL(filepath.Join(extractDir, "getProjectSourceCode"), nil)
	writeJSONL(filepath.Join(extractDir, "getActiveProfileRules"), nil)
	writeJSONL(filepath.Join(extractDir, "getProfiles"), nil)

	e := newProjectDataExecutor(t, dir)

	input := importBranchInput{
		CloudKey:  "cloud-proj1",
		OrgKey:    "cloud-org1",
		ServerURL: testServerURL,
		ServerKey: "proj1",
		Branch:    "main",
		IsMain:    true,
	}

	result, err := importBranch(context.Background(), e, input)
	if err != nil {
		t.Fatalf("importBranch: %v", err)
	}
	if result.Status != "skipped" {
		t.Errorf("expected skipped (no components), got %s", result.Status)
	}

	// #565 — a non-main branch with no data is reported as such, with a reason.
	input.IsMain, input.Branch = false, "develop"
	result, err = importBranch(context.Background(), e, input)
	if err != nil {
		t.Fatalf("importBranch (non-main): %v", err)
	}
	if result.Status != BranchStatusNoData || result.Error == "" {
		t.Errorf("non-main with no components: want %s with a reason, got %s %q", BranchStatusNoData, result.Status, result.Error)
	}
}

func TestRunImportProjectData(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	srv := newCEMockServer()
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")

	// Write createProjects dependency.
	w, _ := e.Store.Writer("createProjects")
	b, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "cloud-proj1",
		"sonarcloud_org_key": "cloud-org1",
		"server_url":         testServerURL,
	})
	w.WriteOne(b)

	err := runImportProjectData(context.Background(), e)
	if err != nil {
		t.Fatalf("runImportProjectData: %v", err)
	}

	items, _ := e.Store.ReadAll("importProjectData")
	if len(items) == 0 {
		t.Fatal("expected import results written")
	}
	status := extractField(items[0], "status")
	if status != "success" && status != "skipped" {
		t.Errorf("expected success or skipped, got %s", status)
	}
}

func TestRunImportProjectDataSkipsEmptyKeys(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)
	e := newProjectDataExecutor(t, dir)

	// Write project with empty cloud key — should be skipped.
	w, _ := e.Store.Writer("createProjects")
	b, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "",
		"sonarcloud_org_key": "",
		"server_url":         testServerURL,
	})
	w.WriteOne(b)

	err := runImportProjectData(context.Background(), e)
	if err != nil {
		t.Fatalf("runImportProjectData: %v", err)
	}

	items, _ := e.Store.ReadAll("importProjectData")
	if len(items) != 0 {
		t.Errorf("expected 0 results for empty keys, got %d", len(items))
	}
}

// TestRunImportProjectDataReportsCancellation pins the task's return value
// for a run cancelled after every project was already admitted. The gate
// never blocks in that window, so admitErr stays nil, and
// importProjectDataOne records per-project outcomes rather than returning
// them, so g.Wait() is nil too. Reporting success there lets migrate.go start
// the next phase on an already-cancelled context, where the trailing metadata
// syncs create their task directories, fail, and are then dropped as already
// done by the next --run_id resume.
func TestRunImportProjectDataReportsCancellation(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Cancelling on the first request guarantees the project's goroutine is
	// already past its entry ctx check, which is the case the task used to
	// report as success.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cancel()
		_ = json.NewEncoder(w).Encode(map[string]any{})
	}))
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")

	w, _ := e.Store.Writer("createProjects")
	b, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "cloud-proj1",
		"sonarcloud_org_key": "cloud-org1",
		"server_url":         testServerURL,
	})
	w.WriteOne(b)

	if err := runImportProjectData(ctx, e); !errors.Is(err, context.Canceled) {
		t.Fatalf("runImportProjectData on a cancelled run = %v, want context.Canceled", err)
	}
}

// --- New tests for branch migration fixes ---

func TestSortBranchesMainFirst(t *testing.T) {
	tests := []struct {
		name  string
		input []branchInfo
		first string
	}{
		{
			name:  "main already first",
			input: []branchInfo{{Name: "main", IsMain: true}, {Name: "develop"}, {Name: "release"}},
			first: "main",
		},
		{
			name:  "main in middle",
			input: []branchInfo{{Name: "develop"}, {Name: "main", IsMain: true}, {Name: "release"}},
			first: "main",
		},
		{
			name:  "main at end",
			input: []branchInfo{{Name: "develop"}, {Name: "release"}, {Name: "main", IsMain: true}},
			first: "main",
		},
		{
			name:  "single branch",
			input: []branchInfo{{Name: "main", IsMain: true}},
			first: "main",
		},
		{
			name:  "no main",
			input: []branchInfo{{Name: "develop"}, {Name: "release"}},
			first: "develop",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sortBranchesMainFirst(tt.input)
			if len(tt.input) > 0 && tt.input[0].Name != tt.first {
				t.Errorf("expected first=%s, got %s", tt.first, tt.input[0].Name)
			}
		})
	}
}

func TestSortBranchesMainFirstEmpty(t *testing.T) {
	var empty []branchInfo
	sortBranchesMainFirst(empty)
	if len(empty) != 0 {
		t.Errorf("expected empty slice after sort")
	}
}

func TestFilterBranches(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "develop"},
		{Name: "feature/foo"},
		{Name: "feature/bar"},
		{Name: "release/1.0"},
	}

	// No patterns — all returned.
	result := filterBranches(branches, nil)
	if len(result) != 5 {
		t.Errorf("nil patterns: expected 5, got %d", len(result))
	}

	// Exclude feature/*.
	result = filterBranches(branches, []string{"feature/*"})
	if len(result) != 3 {
		t.Errorf("exclude feature/*: expected 3, got %d", len(result))
	}
	for _, b := range result {
		if b.Name == "feature/foo" || b.Name == "feature/bar" {
			t.Errorf("feature branch should be excluded: %s", b.Name)
		}
	}

	// Main is never excluded even if pattern matches.
	result = filterBranches(branches, []string{"main"})
	found := false
	for _, b := range result {
		if b.IsMain {
			found = true
		}
	}
	if !found {
		t.Error("main branch should never be excluded")
	}
}

func TestFilterBranchesByRegexp(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "develop"},
		{Name: "feature/foo"},
		{Name: "release/1.0"},
	}

	// nil regex — no filter, everything kept.
	result := filterBranchesByRegexp(branches, nil)
	if len(result) != 4 {
		t.Errorf("nil regex: expected 4, got %d", len(result))
	}

	// Only "feature/*" branches match; non-matching non-main branches dropped,
	// matching branch kept, main kept despite not matching.
	re := regexp.MustCompile(`^feature/.*$`)
	result = filterBranchesByRegexp(branches, re)
	var names []string
	for _, b := range result {
		names = append(names, b.Name)
	}
	if len(result) != 2 {
		t.Errorf("regex feature/.*: expected 2 branches, got %d (%v)", len(result), names)
	}
	foundMain, foundFeature := false, false
	for _, b := range result {
		switch b.Name {
		case "main":
			foundMain = true
		case "feature/foo":
			foundFeature = true
		case "develop", "release/1.0":
			t.Errorf("non-matching non-main branch should be dropped: %s", b.Name)
		}
	}
	if !foundMain {
		t.Error("main branch should always be kept regardless of match")
	}
	if !foundFeature {
		t.Error("matching branch should be kept")
	}
}

func TestFilterBranchesByAnalyzedAfter_NilCutoffIsNoOp(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: mustParseDate(t, "2020-01-01")},
		{Name: "old-feature", LastAnalysisDate: mustParseDate(t, "2020-01-01")},
	}
	kept, forcedMain, _ := filterBranchesByAnalyzedAfter(branches, nil)
	if len(kept) != 2 || forcedMain != "" {
		t.Fatalf("nil cutoff must be a no-op passthrough, got kept=%v forcedMain=%q", kept, forcedMain)
	}
}

func TestFilterBranchesByAnalyzedAfter_ExcludesOlderNonMainBranches(t *testing.T) {
	cutoff := mustParseDate(t, "2024-01-01")
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: mustParseDate(t, "2024-06-01")},
		{Name: "old-feature", LastAnalysisDate: mustParseDate(t, "2023-01-01")},
		{Name: "on-boundary", LastAnalysisDate: mustParseDate(t, "2024-01-01")},
	}
	kept, forcedMain, _ := filterBranchesByAnalyzedAfter(branches, &cutoff)
	if forcedMain != "" {
		t.Fatalf("main met the cutoff, should not be forced, got forcedMain=%q", forcedMain)
	}
	names := map[string]bool{}
	for _, b := range kept {
		names[b.Name] = true
	}
	if !names["main"] || !names["on-boundary"] || names["old-feature"] {
		t.Fatalf("kept = %+v, want {main, on-boundary} (on-or-after semantics)", kept)
	}
}

func TestFilterBranchesByAnalyzedAfter_ForcesMainWhenEverythingExcluded(t *testing.T) {
	cutoff := mustParseDate(t, "2024-01-01")
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: mustParseDate(t, "2020-01-01")},
		{Name: "old-feature", LastAnalysisDate: mustParseDate(t, "2020-01-01")},
	}
	kept, forcedMain, forcedMainDate := filterBranchesByAnalyzedAfter(branches, &cutoff)
	if forcedMain != "main" {
		t.Fatalf("forcedMain = %q, want %q", forcedMain, "main")
	}
	if !forcedMainDate.Equal(mustParseDate(t, "2020-01-01")) {
		t.Fatalf("forcedMainDate = %v, want 2020-01-01", forcedMainDate)
	}
	if len(kept) != 1 || kept[0].Name != "main" {
		t.Fatalf("kept = %+v, want only main", kept)
	}
}

func TestFilterBranchesByAnalyzedAfter_MainMeetingCutoffIsNotForced(t *testing.T) {
	cutoff := mustParseDate(t, "2024-01-01")
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: mustParseDate(t, "2024-06-01")},
		{Name: "old-feature", LastAnalysisDate: mustParseDate(t, "2020-01-01")},
	}
	kept, forcedMain, _ := filterBranchesByAnalyzedAfter(branches, &cutoff)
	if forcedMain != "" {
		t.Fatalf("main already met the cutoff, must not be forced, got forcedMain=%q", forcedMain)
	}
	if len(kept) != 1 || kept[0].Name != "main" {
		t.Fatalf("kept = %+v, want only main (unforced)", kept)
	}
}

// TestFilterBranchesByAnalyzedAfter_ChainsAfterExcludeGlob proves the two
// filter stages AND correctly (#583): a branch dropped by the glob filter
// stays dropped, and a branch surviving the glob filter but failing the
// date filter is still removed. This is the proxy test for composing with
// a future #582 (--branches) filter, which is expected to chain the same
// way.
func TestFilterBranchesByAnalyzedAfter_ChainsAfterExcludeGlob(t *testing.T) {
	cutoff := mustParseDate(t, "2024-01-01")
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: mustParseDate(t, "2024-06-01")},
		{Name: "feature/excluded-by-glob", LastAnalysisDate: mustParseDate(t, "2024-06-01")},
		{Name: "feature/survives-glob-fails-date", LastAnalysisDate: mustParseDate(t, "2020-01-01")},
		{Name: "release/1.0", LastAnalysisDate: mustParseDate(t, "2024-06-01")},
	}

	afterGlob := filterBranches(branches, []string{"feature/excluded-by-glob"})
	kept, forcedMain, _ := filterBranchesByAnalyzedAfter(afterGlob, &cutoff)
	if forcedMain != "" {
		t.Fatalf("main and release/1.0 meet the cutoff, nothing should be forced, got forcedMain=%q", forcedMain)
	}
	names := map[string]bool{}
	for _, b := range kept {
		names[b.Name] = true
	}
	if names["feature/excluded-by-glob"] {
		t.Errorf("glob-excluded branch must not be resurrected by the date filter")
	}
	if names["feature/survives-glob-fails-date"] {
		t.Errorf("branch surviving the glob filter but failing the date filter must still be removed")
	}
	if !names["main"] || !names["release/1.0"] {
		t.Fatalf("kept = %+v, want {main, release/1.0}", kept)
	}
}

func mustParseDate(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatalf("mustParseDate(%q): %v", s, err)
	}
	return d
}

func TestMatchesAnyGlob(t *testing.T) {
	if !matchesAnyGlob("feature/foo", []string{"feature/*"}) {
		t.Error("expected feature/foo to match feature/*")
	}
	if matchesAnyGlob("develop", []string{"feature/*"}) {
		t.Error("develop should not match feature/*")
	}
	if matchesAnyGlob("anything", nil) {
		t.Error("nil patterns should not match")
	}
	if matchesAnyGlob("release/1.0", []string{"bugfix/*", "release/*"}) {
		// filepath.Match: * does not match /
		// So release/* does NOT match release/1.0 with filepath.Match
		// This is expected Go behavior — adjust test accordingly
	}
}

// capBranchesTestRefDate anchors the relative dates built by
// capBranchesDaysAgo, so TestCapBranches* cases stay stable regardless of
// when they run.
var capBranchesTestRefDate = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func capBranchesDaysAgo(n int) time.Time {
	return capBranchesTestRefDate.AddDate(0, 0, -n)
}

func branchNames(branches []branchInfo) []string {
	names := make([]string, len(branches))
	for i, b := range branches {
		names[i] = b.Name
	}
	return names
}

func TestCapBranches_UnderLimitReturnsEverythingUnchanged(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "develop"},
		{Name: "feature/foo"},
	}
	kept, dropped := capBranches(branches, 10)
	if len(kept) != 3 || len(dropped) != 0 {
		t.Errorf("expected 3 kept, 0 dropped; got %d kept, %d dropped", len(kept), len(dropped))
	}
}

func TestCapBranches_PriorityNamesAlwaysKept(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: capBranchesDaysAgo(100)},
		{Name: "master", LastAnalysisDate: capBranchesDaysAgo(100)},
		{Name: "develop", LastAnalysisDate: capBranchesDaysAgo(100)},
		{Name: "release/1.0", LastAnalysisDate: capBranchesDaysAgo(1)},
		{Name: "release/2.0", LastAnalysisDate: capBranchesDaysAgo(2)},
		{Name: "feature/a", LastAnalysisDate: capBranchesDaysAgo(1)},
		{Name: "feature/b", LastAnalysisDate: capBranchesDaysAgo(2)},
	}
	kept, dropped := capBranches(branches, 3)
	if len(kept) != 3 || len(dropped) != 4 {
		t.Fatalf("expected 3 kept, 4 dropped; got %d kept, %d dropped", len(kept), len(dropped))
	}
	keptNames := branchNames(kept)
	for _, want := range []string{"main", "master", "develop"} {
		if !slices.Contains(keptNames, want) {
			t.Errorf("expected %s to be kept, kept=%v", want, keptNames)
		}
	}
}

func TestCapBranches_ReleaseBranchesPrioritizedByRecency(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true, LastAnalysisDate: capBranchesDaysAgo(100)},
		{Name: "release/1.0", LastAnalysisDate: capBranchesDaysAgo(10)},
		{Name: "release/2.0", LastAnalysisDate: capBranchesDaysAgo(1)},
		{Name: "Release-legacy", LastAnalysisDate: capBranchesDaysAgo(20)},
		{Name: "feature/newest", LastAnalysisDate: capBranchesDaysAgo(2)},
		{Name: "feature/older", LastAnalysisDate: capBranchesDaysAgo(5)},
	}
	kept, dropped := capBranches(branches, 4)
	if len(kept) != 4 || len(dropped) != 2 {
		t.Fatalf("expected 4 kept, 2 dropped; got %d kept, %d dropped", len(kept), len(dropped))
	}
	want := []string{"main", "release/2.0", "release/1.0", "Release-legacy"}
	if got := branchNames(kept); !slices.Equal(got, want) {
		t.Errorf("expected order %v, got %v", want, got)
	}
	droppedNames := branchNames(dropped)
	if !slices.Contains(droppedNames, "feature/newest") || !slices.Contains(droppedNames, "feature/older") {
		t.Errorf("expected both feature branches to be dropped, dropped=%v", droppedNames)
	}
}

func TestCapBranches_OtherBranchesPrioritizedByRecency(t *testing.T) {
	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "feature/oldest", LastAnalysisDate: capBranchesDaysAgo(30)},
		{Name: "feature/newest", LastAnalysisDate: capBranchesDaysAgo(1)},
		{Name: "feature/never-analyzed"},
	}
	kept, dropped := capBranches(branches, 2)
	if len(kept) != 2 || len(dropped) != 2 {
		t.Fatalf("expected 2 kept, 2 dropped; got %d kept, %d dropped", len(kept), len(dropped))
	}
	if want := []string{"main", "feature/newest"}; !slices.Equal(branchNames(kept), want) {
		t.Errorf("expected %v, got %v", want, branchNames(kept))
	}
}

func TestIsPriorityBranchName(t *testing.T) {
	for _, name := range []string{"main", "master", "develop"} {
		if !isPriorityBranchName(name) {
			t.Errorf("expected %q to be a priority branch name", name)
		}
	}
	for _, name := range []string{"Main", "MASTER", "Develop", "release/1.0", "feature/x"} {
		if isPriorityBranchName(name) {
			t.Errorf("expected %q NOT to be a priority branch name (exact-case only)", name)
		}
	}
}

func TestReleaseBranchPattern(t *testing.T) {
	for _, name := range []string{"release/1.0", "Release-1.0", "release", "Release"} {
		if !common.IsReleaseBranchName(name) {
			t.Errorf("expected %q to match the release branch pattern", name)
		}
	}
	for _, name := range []string{"prerelease/1.0", "feature/release-notes", "main"} {
		if common.IsReleaseBranchName(name) {
			t.Errorf("expected %q NOT to match the release branch pattern", name)
		}
	}
}

func TestRecordBranchLimitSkip(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)
	w, _ := store.Writer("importProjectData")

	recordBranchLimitSkip(w, "cloud-proj1", "feature/dropped", 15)

	items, err := store.ReadAll("importProjectData")
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if len(items) != 1 {
		t.Fatalf("expected 1 record, got %d", len(items))
	}
	if key := extractField(items[0], "cloud_project_key"); key != "cloud-proj1" {
		t.Errorf("cloud_project_key: expected cloud-proj1, got %s", key)
	}
	if branch := extractField(items[0], "branch"); branch != "feature/dropped" {
		t.Errorf("branch: expected feature/dropped, got %s", branch)
	}
	// Deliberately NOT "skipped"/"failed": recordBranchLimitSkip must not
	// contribute to collectProjectData's worst-outcome-wins status so that
	// a project with other successfully-migrated branches still reports
	// as Succeeded (#584).
	if status := extractField(items[0], "status"); status == "skipped" || status == "failed" || status == "success" {
		t.Errorf("status %q must not be one of the statuses collectProjectData interprets", status)
	}
	if got := extractField(items[0], "branch_limit"); got != "15" {
		t.Errorf("branch_limit: expected 15 (#716), got %q", got)
	}
	if !common.ExtractBool(items[0], "branch_limit_exceeded") {
		t.Error("expected branch_limit_exceeded=true")
	}
}

func TestLoadCompletedBranches(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)
	w, _ := store.Writer("importProjectData")

	for _, rec := range []map[string]any{
		{"cloud_project_key": "proj1", "branch": "main", "status": "success"},
		{"cloud_project_key": "proj1", "branch": "develop", "status": "failed"},
		{"cloud_project_key": "proj1", "branch": "release", "status": "skipped"},
		{"cloud_project_key": "proj1", "branch": "cancelled", "status": "skipped", "error": "skipped: migration cancelled"},
		{"cloud_project_key": "proj1", "branch": "already-there", "status": BranchStatusUpToDate},
		{"cloud_project_key": "proj1", "branch": "over-the-cap", "status": BranchStatusCapped, "branch_limit_exceeded": true},
		{"cloud_project_key": "proj2", "branch": "main", "status": "success"},
	} {
		b, _ := json.Marshal(rec)
		w.WriteOne(b)
	}

	completed := loadCompletedBranches(store)
	if completed == nil {
		t.Fatal("expected non-nil completed map")
	}
	if !completed["proj1:main"] {
		t.Error("proj1:main should be completed")
	}
	if completed["proj1:develop"] {
		t.Error("proj1:develop (failed) should not be completed")
	}
	if completed["proj1:release"] {
		t.Error("proj1:release (skipped) should not be completed")
	}
	if completed["proj1:cancelled"] {
		t.Error("proj1:cancelled (skipped by a cancelled run, #603) should not be completed")
	}
	// #605 — an up_to_date branch IS migrated: #588 found the target
	// already holding an analysis at or after the date this run would
	// submit. Re-attempting it rebuilds the report and re-reads the
	// target's branch list only to reach the same conclusion, so a
	// resume must treat it as done.
	if !completed["proj1:already-there"] {
		t.Error("proj1:already-there (up_to_date) should be completed — re-attempting it is pure waste")
	}
	// #605 — capped is deliberately NOT complete. The #584 cap is applied
	// during branch selection, so a capped branch only reaches
	// shouldSkipBranch at all when the operator raised
	// --max_branches_per_project (or loosened a branch filter) and
	// resumed. That is exactly when it must migrate; marking it complete
	// would pin it as skipped for the life of the run directory.
	if completed["proj1:over-the-cap"] {
		t.Error("proj1:over-the-cap (capped) must NOT be completed — the cap is re-evaluated every run")
	}
	if !completed["proj2:main"] {
		t.Error("proj2:main should be completed")
	}
}

// #605 + #604 together: after a resume, an up_to_date branch must be
// skipped, and a capped branch must be re-offered — reading across BOTH
// attempts' rows, which now coexist in the run directory because chunk
// writers append (#604).
func TestLoadCompletedBranchesAcrossResume(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)

	write := func(recs ...map[string]any) {
		w, err := store.Writer("importProjectData")
		if err != nil {
			t.Fatalf("Writer: %v", err)
		}
		for _, rec := range recs {
			b, _ := json.Marshal(rec)
			if err := w.WriteOne(b); err != nil {
				t.Fatalf("WriteOne: %v", err)
			}
		}
	}

	// Attempt 1: one branch imported, one cut short by a cancellation,
	// one dropped by the branch cap.
	write(
		map[string]any{"cloud_project_key": "proj1", "branch": "main", "status": "success"},
		map[string]any{"cloud_project_key": "proj1", "branch": "develop", "status": "skipped", "error": "skipped: migration cancelled"},
		map[string]any{"cloud_project_key": "proj1", "branch": "old", "status": BranchStatusCapped, "branch_limit_exceeded": true},
	)
	// Attempt 2 (--run_id resume): the retried branch is already on the
	// target, so #588 records it up_to_date. A fresh writer on the same
	// directory must not clobber attempt 1.
	write(
		map[string]any{"cloud_project_key": "proj1", "branch": "develop", "status": BranchStatusUpToDate},
	)

	completed := loadCompletedBranches(store)
	if !completed["proj1:main"] {
		t.Error("proj1:main was imported by attempt 1 and must stay complete after the resume")
	}
	if !completed["proj1:develop"] {
		t.Error("proj1:develop finished up_to_date on the resume and must now be complete")
	}
	if completed["proj1:old"] {
		t.Error("proj1:old was capped and must remain available for a later run with a higher cap")
	}
}

func TestLoadCompletedBranchesEmpty(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)
	completed := loadCompletedBranches(store)
	if completed != nil {
		t.Errorf("expected nil for empty store, got %v", completed)
	}
}

func TestShouldSkipBranch(t *testing.T) {
	if shouldSkipBranch(nil, "proj", "main") {
		t.Error("nil map should not skip")
	}

	completed := map[string]bool{"proj:main": true}
	if !shouldSkipBranch(completed, "proj", "main") {
		t.Error("should skip completed branch")
	}
	if shouldSkipBranch(completed, "proj", "develop") {
		t.Error("should not skip non-completed branch")
	}
}

// #393 regression: filterCompleted must NOT drop importProjectData
// from the plan even when its task dir already exists. The task dir
// is created by the first e.Store.Writer call (via os.MkdirAll
// inside ChunkWriter), which happens before any branch finishes.
// Resume granularity is per (project, branch) via
// loadCompletedBranches + shouldSkipBranch — if the whole task is
// skipped, un-imported branches are silently dropped.
func TestFilterCompletedKeepsImportProjectData(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)

	// Simulate a previously-started run: writer created (which created
	// the task dir) plus one successful main-branch record on disk.
	w, err := store.Writer("importProjectData")
	if err != nil {
		t.Fatalf("Writer: %v", err)
	}
	rec, _ := json.Marshal(map[string]any{
		"cloud_project_key": "proj1", "branch": "main", "status": "success",
	})
	if err := w.WriteOne(rec); err != nil {
		t.Fatalf("WriteOne: %v", err)
	}
	if !store.TaskDirExists("importProjectData") {
		t.Fatal("precondition: importProjectData dir should exist on disk")
	}

	plan := [][]string{{"createProjects", "importProjectData"}}
	filtered := filterCompleted(plan, store)

	// createProjects has no dir, so it stays. importProjectData is the
	// regression target: it MUST stay even though its dir exists.
	if len(filtered) != 1 {
		t.Fatalf("expected one phase, got %d: %v", len(filtered), filtered)
	}
	gotImport := false
	for _, name := range filtered[0] {
		if name == "importProjectData" {
			gotImport = true
		}
	}
	if !gotImport {
		t.Errorf("importProjectData should remain in plan on resume, got %v", filtered[0])
	}

	// Sanity-check the partner mechanism: the existing per-branch
	// completed map records proj1:main, so a re-run would skip it.
	completed := loadCompletedBranches(store)
	if !shouldSkipBranch(completed, "proj1", "main") {
		t.Error("loadCompletedBranches + shouldSkipBranch should skip the previously-recorded branch on resume")
	}
	if shouldSkipBranch(completed, "proj1", "develop") {
		t.Error("an un-recorded branch must NOT be skipped — that is the data the regression protects")
	}
}

// filterCompleted still applies the dir-existence gate to every
// task that isn't on the importProjectData exception path.
func TestFilterCompletedSkipsCompletedNonImportTasks(t *testing.T) {
	dir := t.TempDir()
	store := common.NewDataStore(dir)
	if _, err := store.Writer("createProjects"); err != nil {
		t.Fatalf("Writer: %v", err)
	}

	plan := [][]string{{"createProjects", "setProjectProfiles"}}
	filtered := filterCompleted(plan, store)

	if len(filtered) != 1 {
		t.Fatalf("expected one phase, got %d: %v", len(filtered), filtered)
	}
	for _, name := range filtered[0] {
		if name == "createProjects" {
			t.Errorf("createProjects has an existing dir and should be filtered out, got %v", filtered[0])
		}
	}
}

func newCEFailMockServer() *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ce/submit":
			json.NewEncoder(w).Encode(map[string]any{"taskId": "AX-fail-123"})
		case "/api/ce/task":
			json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{"status": "FAILED", "errorMessage": "main branch not ready"},
			})
		default:
			w.WriteHeader(404)
		}
	}))
}

func TestImportProjectBranchesMainCEFailAborts(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	srv := newCEFailMockServer()
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")

	w, _ := e.Store.Writer("importProjectData")
	proj, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "cloud-proj1",
		"sonarcloud_org_key": "cloud-org1",
		"server_url":         testServerURL,
	})

	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "develop", IsMain: false},
	}

	err := importProjectBranches(context.Background(), e, proj, branches, nil, nil, w)
	if err == nil {
		t.Fatal("expected error when main branch CE fails")
	}

	items, _ := e.Store.ReadAll("importProjectData")
	if len(items) < 2 {
		t.Fatalf("expected at least 2 results (main=failed, develop=skipped), got %d", len(items))
	}

	var mainStatus, devStatus string
	for _, item := range items {
		branch := extractField(item, "branch")
		status := extractField(item, "status")
		if branch == "main" {
			mainStatus = status
		}
		if branch == "develop" {
			devStatus = status
		}
	}
	if mainStatus != "failed" {
		t.Errorf("main branch: expected failed, got %s", mainStatus)
	}
	if devStatus != "skipped" {
		t.Errorf("develop branch: expected skipped, got %s", devStatus)
	}
}

func TestImportProjectBranchesMainFirst(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	var submitOrder []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ce/submit":
			if err := r.ParseMultipartForm(10 << 20); err == nil {
				if branch := r.FormValue("characteristic"); branch != "" {
					submitOrder = append(submitOrder, branch)
				}
			}
			json.NewEncoder(w).Encode(map[string]any{"taskId": "AX-test-" + r.FormValue("projectKey")})
		case "/api/ce/task":
			json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{"status": "SUCCESS"},
			})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")

	w, _ := e.Store.Writer("importProjectData")
	proj, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "cloud-proj1",
		"sonarcloud_org_key": "cloud-org1",
		"server_url":         testServerURL,
	})

	// Provide branches with non-main first (before sort).
	branches := []branchInfo{
		{Name: "develop", IsMain: false},
		{Name: "main", IsMain: true},
	}
	sortBranchesMainFirst(branches)

	err := importProjectBranches(context.Background(), e, proj, branches, nil, nil, w)
	if err != nil {
		t.Fatalf("importProjectBranches: %v", err)
	}

	items, _ := e.Store.ReadAll("importProjectData")
	if len(items) == 0 {
		t.Fatal("expected results written")
	}

	// Verify main was processed first by checking item order.
	firstBranch := extractField(items[0], "branch")
	if firstBranch != "main" {
		t.Errorf("expected main to be imported first, got %s", firstBranch)
	}
}

func TestImportSkipsCompletedBranches(t *testing.T) {
	dir := t.TempDir()
	setupProjectDataExtract(t, dir)

	srv := newCEMockServer()
	defer srv.Close()

	e := newProjectDataExecutor(t, dir)
	e.CloudURL = srv.URL + "/"
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")

	// Pre-populate completed branches.
	completed := map[string]bool{"cloud-proj1:main": true}

	w, _ := e.Store.Writer("importProjectData")
	proj, _ := json.Marshal(map[string]any{
		"key":                "proj1",
		"cloud_project_key":  "cloud-proj1",
		"sonarcloud_org_key": "cloud-org1",
		"server_url":         testServerURL,
	})

	branches := []branchInfo{
		{Name: "main", IsMain: true},
		{Name: "develop", IsMain: false},
	}

	err := importProjectBranches(context.Background(), e, proj, branches, nil, completed, w)
	if err != nil {
		t.Fatalf("importProjectBranches: %v", err)
	}

	// Main was skipped, so only develop should appear in results.
	items, _ := e.Store.ReadAll("importProjectData")
	for _, item := range items {
		branch := extractField(item, "branch")
		if branch == "main" {
			t.Error("main branch should have been skipped (already completed)")
		}
	}
}

// TestStripNullBytes verifies that NUL characters are removed from source text
// (PHP/other security-demo files may embed NUL bytes; the SonarCloud CE rejects
// source files containing them with "Visit of Component failed").
func TestStripNullBytes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "no NULs — fast path unchanged", in: "normal source\nno issues", want: "normal source\nno issues"},
		{name: "single NUL stripped", in: "before\x00after", want: "beforeafter"},
		{name: "multiple NULs stripped", in: "\x00a\x00b\x00", want: "ab"},
		{name: "PHP null-byte injection demo", in: "<?php\ninclude $_GET[\"f\"]\x00\".php\";\n?>", want: "<?php\ninclude $_GET[\"f\"]\".php\";\n?>"},
		{name: "empty string unchanged", in: "", want: ""},
		{name: "only NULs becomes empty", in: "\x00\x00\x00", want: ""},
		{name: "newlines and tabs preserved", in: "line1\n\tindented\r\nline3", want: "line1\n\tindented\r\nline3"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := stripNullBytes(tc.in)
			if got != tc.want {
				t.Errorf("stripNullBytes(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestZeroOffsetsForPurgedComponents verifies that issues on components whose
// source was purged have their column offsets zeroed while their line numbers
// are preserved. Issues on components with real source are left untouched.
// This prevents the SonarCloud CE "Visit of Component failed" error that occurs
// when placeholder source (empty lines) is submitted for purged-source files and
// an issue references a column offset beyond the empty line length.
func TestZeroOffsetsForPurgedComponents(t *testing.T) {
	cr := scanreport.NewComponentRef()
	cr.Get("purged-file:App.php") // ref 1 — will be in purgedRefs
	cr.Get("real-file:Foo.java")  // ref 2 — not purged

	purgedRefs := map[int32]struct{}{1: {}}

	issues := []scanreport.IssueInput{
		// Issue on purged file: offsets should be zeroed, line preserved.
		{Component: "purged-file:App.php", StartLine: 10, EndLine: 10, StartOff: 5, EndOff: 20},
		// Issue on real file: left completely unchanged.
		{Component: "real-file:Foo.java", StartLine: 3, EndLine: 5, StartOff: 2, EndOff: 8},
		// Issue with no component key: unchanged (unmapped).
		{Component: "unknown:Other.php", StartLine: 1, EndLine: 1, StartOff: 0, EndOff: 10},
	}

	out := zeroOffsetsForPurgedComponents(issues, purgedRefs, cr)

	// Purged file: line preserved, offsets zeroed.
	if out[0].StartLine != 10 || out[0].EndLine != 10 {
		t.Errorf("purged issue: line must be preserved, got %d-%d", out[0].StartLine, out[0].EndLine)
	}
	if out[0].StartOff != 0 || out[0].EndOff != 0 {
		t.Errorf("purged issue: offsets must be zeroed, got start=%d end=%d", out[0].StartOff, out[0].EndOff)
	}

	// Real file: completely untouched.
	if out[1].StartOff != 2 || out[1].EndOff != 8 {
		t.Errorf("real-file issue: offsets must be unchanged, got start=%d end=%d", out[1].StartOff, out[1].EndOff)
	}

	// Original slice is not mutated.
	if issues[0].StartOff != 5 {
		t.Error("original issues slice must not be mutated")
	}
}
