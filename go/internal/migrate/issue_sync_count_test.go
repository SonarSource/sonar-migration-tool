// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"path/filepath"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// TestHotspotCountsAsWork: every hotspot is work, except that with fast sync an
// untriaged one is skipped without any call (#718).
func TestHotspotCountsAsWork(t *testing.T) {
	e := &Executor{}
	for _, cat := range []hotspotSyncCategory{hotspotCategoryEligible, hotspotCategoryAcknowledged, hotspotCategoryExcluded} {
		if !hotspotCountsAsWork(e, cat) {
			t.Errorf("without fast sync, category %v must count as work", cat)
		}
	}
	e.FastSync = true
	if hotspotCountsAsWork(e, hotspotCategoryExcluded) {
		t.Error("with fast sync, an untriaged hotspot must not count as work")
	}
	if !hotspotCountsAsWork(e, hotspotCategoryEligible) || !hotspotCountsAsWork(e, hotspotCategoryAcknowledged) {
		t.Error("with fast sync, eligible and acknowledged hotspots still count as work")
	}
}

// TestCountSyncItems: nil-safe, and counts toward the registered loggers.
func TestCountSyncItems(t *testing.T) {
	e := &Executor{}
	e.countIssueSynced()
	e.countHotspotSynced(hotspotCategoryEligible) // nothing registered: must not panic

	e.IssueSyncProgress = common.NewProgressLogger(nil, syncIssueItemsTask, 4)
	e.HotspotSyncProgress = common.NewProgressLogger(nil, syncHotspotItemsTask, 4)
	e.countIssueSynced()
	e.countIssueSynced()
	e.countHotspotSynced(hotspotCategoryEligible)
	e.FastSync = true
	e.countHotspotSynced(hotspotCategoryExcluded) // never counted as work under fast sync
	if d, n := e.IssueSyncProgress.Counts(); d != 2 || n != 4 {
		t.Errorf("issues = %d/%d, want 2/4", d, n)
	}
	if d, n := e.HotspotSyncProgress.Counts(); d != 1 || n != 4 {
		t.Errorf("hotspots = %d/%d, want 1/4", d, n)
	}
}

// TestIssueSyncItemTotalsNothingExtracted: no projects, nothing to sync, and a
// sync that is not in the plan registers nothing — it must not add a phase.
func TestIssueSyncItemTotalsNothingExtracted(t *testing.T) {
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)

	if i, h := issueSyncItemTotals(e); i != 0 || h != 0 {
		t.Errorf("totals = %d issues, %d hotspots, want 0, 0", i, h)
	}

	e.Progress = common.NewTracker(e.Logger, [][]string{{"createProjects"}}, common.ExpectedTaskDuration)
	registerIssueSyncProgress(e, [][]string{{"createProjects"}}) // sync tasks not in the plan
	if e.IssueSyncProgress != nil || e.HotspotSyncProgress != nil {
		t.Error("a sync absent from the plan must not register a work unit")
	}
}

// syncCountFixture extracts one project with two issues (one triaged, one not)
// and two distinct hotspots, and returns an executor with a tracker whose plan
// holds both syncs.
func syncCountFixture(t *testing.T) (*Executor, [][]string) {
	t.Helper()
	dir := t.TempDir()
	writeExtractMetaJSON(t, dir, extractRun, testServerURL)
	writeJSONL(filepath.Join(dir, extractRun, "getProjects"), []map[string]any{{"key": projMain}})
	writeJSONL(filepath.Join(dir, extractRun, "getProjectIssuesFull"), []map[string]any{
		{"key": "i1", "projectKey": projMain, "branch": "main", "rule": "go:S1", "component": projMain + ":a.go", "status": "RESOLVED", "issueStatus": "ACCEPTED"},
		{"key": "i2", "projectKey": projMain, "branch": "main", "rule": "go:S1", "component": projMain + ":b.go", "status": "OPEN", "issueStatus": "OPEN"},
	})
	writeJSONL(filepath.Join(dir, extractRun, "getProjectHotspotsFull"), []map[string]any{
		{"key": "h1", "project": projMain, "ruleKey": "go:S2", "component": projMain + ":a.go", "line": 3, "status": "REVIEWED", "resolution": "SAFE"},
		{"key": "h2", "project": projMain, "ruleKey": "go:S2", "component": projMain + ":b.go", "line": 9, "status": "TO_REVIEW"},
	})
	cloudSrv := newMockCloudServer()
	t.Cleanup(cloudSrv.Close)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)
	phases := [][]string{{"importProjectData"}, {"syncIssueMetadata", "syncHotspotMetadata"}}
	e.Progress = common.NewTracker(e.Logger, phases, common.ExpectedTaskDuration)
	return e, phases
}

// TestIssueSyncItemTotals: only the issue carrying a manual change counts, and
// every hotspot counts without fast sync. With fast sync, an untriaged hotspot
// that the sync skips without a call does not.
func TestIssueSyncItemTotals(t *testing.T) {
	e, _ := syncCountFixture(t)
	issues, hotspots := issueSyncItemTotals(e)
	if issues != 1 || hotspots != 2 {
		t.Errorf("totals = %d issues, %d hotspots, want 1, 2", issues, hotspots)
	}
	e.FastSync = true
	if _, fast := issueSyncItemTotals(e); fast > hotspots {
		t.Errorf("fast sync hotspots = %d, must not exceed %d", fast, hotspots)
	}
}

// TestRegisterIssueSyncProgress: a sync in the plan registers its counter, and
// the per-item concurrency follows the limiter times the nested loop width.
func TestRegisterIssueSyncProgress(t *testing.T) {
	e, phases := syncCountFixture(t)
	registerIssueSyncProgress(e, phases)
	if e.IssueSyncProgress == nil || e.HotspotSyncProgress == nil {
		t.Fatal("both syncs are in the plan and have work: both must register")
	}
	if d, n := e.IssueSyncProgress.Counts(); d != 0 || n != 1 {
		t.Errorf("issues = %d/%d, want 0/1", d, n)
	}
	if d, n := e.HotspotSyncProgress.Counts(); d != 0 || n != 2 {
		t.Errorf("hotspots = %d/%d, want 0/2", d, n)
	}

	if got, want := syncItemConcurrency(e)(), e.ConcurrencyLimiter.Current()*nestedSyncLoopConcurrency; got != want {
		t.Errorf("concurrency = %d, want %d", got, want)
	}
	e.ConcurrencyLimiter = nil
	if got := syncItemConcurrency(e)(); got != 1 {
		t.Errorf("no limiter: concurrency = %d, want 1", got)
	}

	// Only the issue sync in the plan: the hotspot counter must stay unset.
	e2, _ := syncCountFixture(t)
	registerIssueSyncProgress(e2, [][]string{{"syncIssueMetadata"}})
	if e2.IssueSyncProgress == nil || e2.HotspotSyncProgress != nil {
		t.Error("only the sync in the plan may register")
	}
}
