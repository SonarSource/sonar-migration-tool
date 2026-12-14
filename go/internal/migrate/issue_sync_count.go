// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"slices"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// Tracker names of the issue-sync work units (#718). Each is a pseudo-task
// hosted by the sync task whose items it counts: the real task keeps its
// per-project estimate (the indexing waits and per-project overhead do not
// scale with the item count), the pseudo-task adds the per-item one, and the
// ETA takes the larger of the two.
const (
	syncIssueItemsTask   = "syncIssueItems"
	syncHotspotItemsTask = "syncHotspotItems"
)

// issueSyncItemTotals counts, from already-extracted data and with no API
// calls, the items the metadata sync will touch (#718): the source issues that
// carry a manual change, and the source hotspots the sync visits. It applies
// the same per-project selection the sync uses (hasManualChanges for issues;
// cross-branch dedup for hotspots), so the count agrees with what the run does.
//
// With fast sync, a hotspot nobody has triaged is skipped without a call (see
// hotspotCategoryExcluded), so only the eligible and acknowledged ones count.
func issueSyncItemTotals(e *Executor) (issues, hotspots int) {
	projects, err := readExtractItems(e, "getProjects")
	if err != nil {
		return 0, 0
	}
	ruleDefaults := loadRuleTagDefaults(e)
	for _, p := range projects {
		serverKey := extractField(p.Data, "key")
		if serverKey == "" || (e.ProjectKeyRe != nil && !e.ProjectKeyRe.MatchString(serverKey)) {
			continue
		}
		for _, iss := range loadMatchableIssues(e, p.ServerURL, serverKey, ruleDefaults) {
			if hasManualChanges(iss) {
				issues++
			}
		}
		hotspots += hotspotSyncVisits(e, p.ServerURL, serverKey)
	}
	return issues, hotspots
}

// hotspotSyncVisits is how many of one project's hotspots the sync will count
// as work (#718): every deduplicated hotspot, or with fast sync only the ones
// that are not left untouched. hotspotCountsAsWork is the per-item test the
// sync loop applies, so the two cannot drift apart.
func hotspotSyncVisits(e *Executor, serverURL, serverKey string) int {
	hotspots, err := loadMatchableHotspots(e, serverURL, serverKey)
	if err != nil {
		return 0
	}
	n := 0
	for _, h := range dedupeActionableHotspots(hotspots) {
		if hotspotCountsAsWork(e, classifyHotspotForSync(h)) {
			n++
		}
	}
	return n
}

// hotspotCountsAsWork reports whether a hotspot of category cat is a unit of
// work for the ETA: all of them, except that with fast sync an untriaged one
// is skipped without any call.
func hotspotCountsAsWork(e *Executor, cat hotspotSyncCategory) bool {
	return !(e.FastSync && cat == hotspotCategoryExcluded)
}

// countIssueSynced and countHotspotSynced retire one item from the sync work
// the ETA counts, whatever its outcome (#718). Safe when nothing is registered;
// countHotspotSynced ignores a hotspot that was never counted as work.
func (e *Executor) countIssueSynced() {
	if e.IssueSyncProgress != nil {
		e.IssueSyncProgress.Increment()
	}
}

func (e *Executor) countHotspotSynced(cat hotspotSyncCategory) {
	if e.HotspotSyncProgress != nil && hotspotCountsAsWork(e, cat) {
		e.HotspotSyncProgress.Increment()
	}
}

// registerIssueSyncProgress gives the final issue and hotspot sync their own
// counted units of work in the overall ETA (#718): estimated at
// common.PriorSecondsPerSyncItem each, then at the rate this run measures. A
// sync that is not in the plan (--skip_issue_sync, --skip_project_data_migration)
// registers nothing, so it cannot add a phase of its own.
func registerIssueSyncProgress(e *Executor, phases [][]string) {
	inPlan := func(task string) bool {
		return slices.ContainsFunc(phases, func(p []string) bool { return slices.Contains(p, task) })
	}
	hasIssues, hasHotspots := inPlan("syncIssueMetadata"), inPlan("syncHotspotMetadata")
	if !hasIssues && !hasHotspots {
		return
	}
	issues, hotspots := issueSyncItemTotals(e)
	if hasIssues && issues > 0 {
		e.IssueSyncProgress = registerSyncItems(e, syncIssueItemsTask, "syncIssueMetadata", issues)
	}
	if hasHotspots && hotspots > 0 {
		e.HotspotSyncProgress = registerSyncItems(e, syncHotspotItemsTask, "syncHotspotMetadata", hotspots)
	}
}

// registerSyncItems registers one counted pseudo-task hosted by host.
func registerSyncItems(e *Executor, task, host string, total int) *common.ProgressLogger {
	prog := common.NewProgressLogger(e.Logger, task, total)
	e.Progress.Registry().Register(task, prog)
	e.Progress.AddPseudoTask(task, host)
	e.Progress.SetWorkPlan(task, common.PriorSecondsPerSyncItem, syncItemConcurrency(e))
	return prog
}

// syncItemConcurrency is how many items are in flight at once: the sync fans
// out over projects at the dynamic limit, and each project over its items at
// nestedSyncLoopConcurrency. Items are bounded by the smaller of that and the
// rate-limited API, so the product is capped at what the limiter allows per
// project loop level.
func syncItemConcurrency(e *Executor) func() int {
	return func() int {
		if e.ConcurrencyLimiter == nil {
			return 1
		}
		return e.ConcurrencyLimiter.Current() * nestedSyncLoopConcurrency
	}
}
