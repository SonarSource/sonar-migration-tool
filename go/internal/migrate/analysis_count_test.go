// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"path/filepath"
	"regexp"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// TestProjectAnalysisTotal covers #718's upfront count: one analysis per
// eligible branch, plus the replayable history points of each branch when
// --migrate_history is on — all from extracted data, with no API calls.
func TestProjectAnalysisTotal(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	writeJSONL(filepath.Join(dir, extractRun, "getProjects"), []map[string]any{
		{"key": projMain},
		{"key": "proj2"},
	})
	writeJSONL(filepath.Join(dir, extractRun, "getBranches"), []map[string]any{
		{"projectKey": projMain, "name": "main", "isMain": true, "type": "BRANCH"},
		{"projectKey": "proj2", "name": "main", "isMain": true, "type": "BRANCH"},
		{"projectKey": "proj2", "name": "feature", "isMain": false, "type": "BRANCH"},
	})
	writeJSONL(filepath.Join(dir, extractRun, "getProjectAnalysisHistory"), []map[string]any{
		histRecord(projMain, "main", "2025-01-01T00:00:00+0000", "1.0", "100"),
		histRecord(projMain, "main", "2025-02-01T00:00:00+0000", "1.1", "110"),
		histRecord("proj2", "main", "2025-01-01T00:00:00+0000", "2.0", "50"),
		histRecord("proj2", "feature", "2025-01-15T00:00:00+0000", "2.0-dev", "55"),
	})

	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	e.MigrateHistory = false
	if got := projectAnalysisTotal(e); got != 3 {
		t.Errorf("history off: total = %d, want 3 (one regular analysis per branch)", got)
	}
	e.MigrateHistory = true
	if got := projectAnalysisTotal(e); got != 7 {
		t.Errorf("history on: total = %d, want 7 (3 regular + 4 history points)", got)
	}
}

// TestProjectAnalysisTotalCountsBaselines: a #696 new-code baseline is one more
// analysis on its branch, pushed with --migrate_history on or off, so the total
// must include it or the counter overshoots and the ETA reads zero too early.
// A baseline whose definition differs from the project-wide one is not replayed.
func TestProjectAnalysisTotalCountsBaselines(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	writeJSONL(filepath.Join(dir, extractRun, "getProjects"), []map[string]any{{"key": projMain}})
	writeJSONL(filepath.Join(dir, extractRun, "getBranches"), []map[string]any{
		{"projectKey": projMain, "name": "main", "isMain": true, "type": "BRANCH"},
		{"projectKey": projMain, "name": "feature", "isMain": false, "type": "BRANCH"},
	})
	writeJSONL(filepath.Join(dir, extractRun, "getNewCodePeriods"), []map[string]any{
		{"projectKey": projMain, "type": "PREVIOUS_VERSION"},
	})
	base := func(branch, ncdType string) map[string]any {
		rec := histRecord(projMain, branch, "2022-01-15T00:00:00+0000", "1.0", "500")
		rec["ncdType"] = ncdType
		return rec
	}
	writeJSONL(filepath.Join(dir, extractRun, baselineExtractTask), []map[string]any{
		base("main", "PREVIOUS_VERSION"),
		base("feature", "NUMBER_OF_DAYS"), // differs from the project-wide definition
	})

	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	if got := projectAnalysisTotal(e); got != 3 {
		t.Errorf("total = %d, want 3 (2 branches + the main branch's baseline)", got)
	}
}

// TestProjectAnalysisTotalNothingExtracted: no projects, no analyses.
func TestProjectAnalysisTotalNothingExtracted(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	if got := projectAnalysisTotal(e); got != 0 {
		t.Errorf("total = %d, want 0", got)
	}
}

// TestCountAnalysisPushed: nil-safe, and counts toward the registered logger.
func TestCountAnalysisPushed(t *testing.T) {
	e := &Executor{}
	e.countAnalysisPushed() // no logger registered: must not panic

	e.AnalysisProgress = common.NewProgressLogger(nil, pushAnalysesTask, 5)
	e.countAnalysisPushed()
	e.countAnalysisPushed()
	if done, total := e.AnalysisProgress.Counts(); done != 2 || total != 5 {
		t.Errorf("counts = %d/%d, want 2/5", done, total)
	}
}

// TestRegisterAnalysisProgress: the count registers a counter hosted by
// importProjectData, nothing registers when there is nothing to push, and the
// concurrency follows the gate limiter.
func TestRegisterAnalysisProgress(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	writeJSONL(filepath.Join(dir, extractRun, "getProjects"), []map[string]any{{"key": projMain}})
	writeJSONL(filepath.Join(dir, extractRun, "getBranches"), []map[string]any{
		{"projectKey": projMain, "name": "main", "isMain": true, "type": "BRANCH"},
	})
	writeJSONL(filepath.Join(dir, extractRun, "getProjectAnalysisHistory"), []map[string]any{
		histRecord(projMain, "main", "2025-01-01T00:00:00+0000", "1.0", "100"),
	})
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)
	e.MigrateHistory = true
	e.Progress = common.NewTracker(e.Logger, [][]string{{"importProjectData"}}, common.ExpectedTaskDuration)

	registerAnalysisProgress(e)
	if e.AnalysisProgress == nil {
		t.Fatal("analyses to push: the counter must register")
	}
	if d, n := e.AnalysisProgress.Counts(); d != 0 || n != 2 {
		t.Errorf("counts = %d/%d, want 0/2 (branch + 1 history point)", d, n)
	}
	if e.HistoryProgress == nil {
		t.Error("history points to replay: HistoryProgress must keep its own log lines")
	}
	if got, want := analysisPushConcurrency(e)(), e.ConcurrencyLimiter.Current(); got != want {
		t.Errorf("concurrency = %d, want %d", got, want)
	}
	e.ConcurrencyLimiter = nil
	if got := analysisPushConcurrency(e)(); got != 1 {
		t.Errorf("no limiter: concurrency = %d, want 1", got)
	}

	empty := newTestExecutor(cloudSrv, apiSrv, t.TempDir())
	empty.Progress = common.NewTracker(empty.Logger, [][]string{{"importProjectData"}}, common.ExpectedTaskDuration)
	registerAnalysisProgress(empty)
	if empty.AnalysisProgress != nil {
		t.Error("nothing to push: no counter may register")
	}
}

// TestProjectAnalysisTotalHonoursProjectKeyRegexp: createProjects skips a
// project that does not match --project_key_regexp, so its analyses (and
// baselines) are not work the run will do.
func TestProjectAnalysisTotalHonoursProjectKeyRegexp(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	writeJSONL(filepath.Join(dir, extractRun, "getProjects"), []map[string]any{{"key": projMain}, {"key": "other"}})
	writeJSONL(filepath.Join(dir, extractRun, "getBranches"), []map[string]any{
		{"projectKey": projMain, "name": "main", "isMain": true, "type": "BRANCH"},
		{"projectKey": "other", "name": "main", "isMain": true, "type": "BRANCH"},
		{"projectKey": "other", "name": "dev", "isMain": false, "type": "BRANCH"},
	})
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	if got := projectAnalysisTotal(e); got != 3 {
		t.Fatalf("no filter: total = %d, want 3", got)
	}
	e.ProjectKeyRe = regexp.MustCompile("^" + projMain + "$")
	if got := projectAnalysisTotal(e); got != 1 {
		t.Errorf("filtered: total = %d, want 1 (only the matching project)", got)
	}
}

// TestCountNewCodeBaselines: one pass keeps the first replayable record per
// branch and ignores one with no usable date, as loadNewCodeBaseline does.
func TestCountNewCodeBaselines(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	rec := func(branch, ncd, date string) map[string]any {
		r := histRecord(projMain, branch, date, "1.0", "1")
		r["ncdType"] = ncd
		return r
	}
	writeJSONL(filepath.Join(dir, extractRun, baselineExtractTask), []map[string]any{
		rec("main", "PREVIOUS_VERSION", ""), // no date: skipped
		rec("main", "PREVIOUS_VERSION", "2022-01-15T00:00:00+0000"),
		rec("main", "NUMBER_OF_DAYS", "2022-02-15T00:00:00+0000"), // later duplicate: ignored
		rec("dev", "NUMBER_OF_DAYS", "2022-01-15T00:00:00+0000"),
	})
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	got := countNewCodeBaselines(e)
	if len(got) != 2 {
		t.Fatalf("baselines = %d, want 2", len(got))
	}
	if g := got[extractScope{ServerURL: testServerURL, ProjectKey: projMain, Branch: "main"}].NCDType; g != "PREVIOUS_VERSION" {
		t.Errorf("main baseline type = %q, want the first replayable record's PREVIOUS_VERSION", g)
	}
	if !branchHasBaseline(e, testServerURL, projMain, branchInfo{Name: "main"}, got) {
		t.Error("main has a baseline")
	}
	if branchHasBaseline(e, testServerURL, projMain, branchInfo{Name: "main", ShortLived: true}, got) {
		t.Error("a short-lived branch never replays one")
	}
	if branchHasBaseline(e, testServerURL, projMain, branchInfo{Name: "none"}, got) {
		t.Error("a branch with no record has no baseline")
	}
}
