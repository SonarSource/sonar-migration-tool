// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"path/filepath"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// TestProjectAnalysisTotal covers #718's upfront count: one analysis per
// eligible branch, one more for a branch with a new code baseline (#696), plus
// the replayable history points of each branch when --migrate_history is on —
// all from extracted data, with no API calls.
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
	// One branch's new code is "previous version": extract recorded the
	// baseline analysis it needs a second scan for (#696).
	writeJSONL(filepath.Join(dir, extractRun, "getNewCodeBaselines"), []map[string]any{
		blRecord("main", "PREVIOUS_VERSION", "2024-12-01T00:00:00+0000", "0.9", "1.1"),
	})

	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	e.MigrateHistory = false
	if got := projectAnalysisTotal(e); got != 4 {
		t.Errorf("history off: total = %d, want 4 (3 branches + 1 new code baseline)", got)
	}
	e.MigrateHistory = true
	if got := projectAnalysisTotal(e); got != 8 {
		t.Errorf("history on: total = %d, want 8 (3 branches + 1 baseline + 4 history points)", got)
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
