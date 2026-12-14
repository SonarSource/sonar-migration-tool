// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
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
