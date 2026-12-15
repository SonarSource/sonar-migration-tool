// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package common

import (
	"fmt"
	"log/slog"
	"sync/atomic"
)

// ProgressLogger emits an INFO log line at regular intervals as a
// long-running task makes progress. Issue #202 introduced the
// pattern in the migrate package; #340 promoted it here so the same
// helper covers extract tasks too (the slow `getProject*` reads).
//
// Safe for concurrent use — the done counter is atomic so multiple
// goroutines fan-out-ing through `forEach*` helpers can all call
// Increment without coordination.
type ProgressLogger struct {
	task     string
	total    int
	done     atomic.Int64
	logger   *slog.Logger
	interval int64
}

// ProgressLogInterval names how often (in items) the progress logger
// should emit an INFO line for a given task. Per-task entries take
// precedence over the size-based fallback in NewProgressLogger.
//
// Cadence policy (#340): each task's interval is tuned so the log
// stream emits roughly every 5–10 seconds at the task's observed
// processing rate. Allowed values are {10, 20, 50, 100, 200, 500,
// 1000}. The default (set in NewProgressLogger) is 20 — applies to
// any task not listed here, including unmeasured ones.
//
// Entries below are derived from three reference runs:
// tasks_duration.log (migrate), reset.log (reset), all.log
// (extract). Tasks whose default-20 cadence already lands in the
// 5–10 s window are intentionally omitted.
//
// Many extract getProject* tasks fan out across ~78 projects in
// 5–8 s — fast enough that default-20 would emit a log every ~1 s.
// Bumping those to 100 hands operators a single "100%" end-of-task
// marker for short tasks (the interval caps at total) and a 5–10 s
// cadence for the 15 s+ ones that still iterate before completing.
//
// When a task appears in more than one run at different rates, we
// pick the interval that keeps the SLOWER run inside 5–10 s —
// over-logging on the fast side is preferable to leaving the
// operator wondering whether the migration is hung on the slow
// side. createPermissionTemplates is the one such overlap (13.3/s
// migrate, 6.0/s reset): 50 gives 8.4 s in reset versus 3.8 s in
// migrate, the right trade.
//
// importProjectData / syncIssueMetadata / syncHotspotMetadata were
// not exercised by any reference run (project-data migration was
// off). Their tunings are preserved from #311 / #326 / #300 where
// per-project work was measured separately and known to be slow.
var ProgressLogInterval = map[string]int64{
	// Very fast tasks (>~100 items/s) or short (<2 s) tasks where
	// the only useful log is the final "100%" line — pinning to 1000
	// lets the cap-to-total branch suppress mid-task chatter for
	// typical ~78-project batches.
	"setOrgGroupPermissions":  1000,
	"updateRuleDescriptions":  1000,
	"updateRuleTags":          1000,
	"getGateConditions":       1000,
	"getNewCodePeriods":       1000, // ~78 items in ~0.5 s
	"getBranches":             1000, // ~78 items in ~1 s
	"getAcceptedIssues":       1000, // ~78 items in ~0.8 s
	"getProjectAnalyses":      1000, // ~78 items in ~1.5 s
	"getProjectBindings":      1000, // ~78 items in ~1.7 s
	"getProjectDetails":       1000, // ~78 items in ~1.6 s
	"getProjectUsersScanners": 1000, // ~78 items in ~2.4 s
	"getRuleDetails":          1000, // 8k rules in ~5 s (rule's 1000 ceiling)
	// 50–100 items/s, or sub-2-s tasks with a smaller dep batch
	// (profiles, portfolios, plugins) where a single closing log
	// line is the right shape.
	"getProfileBackups":     500,
	"getProjectIds":         500,
	"getActiveProfileRules": 500, // ~per-profile in ~1 s
	"getPortfolioDetails":   500, // ~22 portfolios in ~1 s
	"getPluginRules":        500, // ~per-plugin in ~1.8 s
	// 20–50 items/s.
	"createPortfolios":    200,
	"setNewCodePeriods":   200,
	"setDefaultProfiles":  200,
	"analyzeProfileRules": 200,
	"createGroups":        200,
	"createProfiles":      200,
	// 10–20 items/s.
	"setProjectGates":            100,
	"setProjectTags":             100,
	"setProjectGroupPermissions": 100,
	"setDefaultTemplates":        100,
	"getOrgRepos":                100,
	"deleteTemplates":            100,
	// Extract getProject* tasks at 10–20 items/s — pegged to 100
	// so short batches collapse to a single final 100% line and
	// long batches stay in the 5–10 s window.
	"getProjectSourceCode":        100,
	"getProjectSCMData":           100,
	"getProjectRecentIssueTypes":  100,
	"getProjectTags":              100,
	"getProjectSettings":          100,
	"getProjectIssueTypes":        100,
	"getProjectPullRequests":      100,
	"getProjectMeasures":          100,
	"getProjectLinks":             100,
	"getProjectIssues":            100,
	"getProjectGroupsPermissions": 100,
	// 5–10 items/s.
	"createProjects":                       50,
	"createGates":                          50,
	"setDefaultGates":                      50,
	"restoreProfiles":                      50,
	"setProjectLinks":                      50,
	"setProjectSourceLink":                 50,
	"setProjectProfiles":                   50,
	"addMigrationGroupToTemplates":         50,
	"createMigrationGroups":                50,
	"setProfileParent":                     50,
	"setProjectSettings":                   50,
	"grantMigrationUserProjectPermissions": 50,
	"createPermissionTemplates":            50,
	"deleteProjects":                       50,
	// Extract getProject* tasks at 5–10 items/s.
	"getProjectHotspotsFull":  50,
	"getProjectComponentTree": 50,
	"getProjectVersions":      50,
	"getNewCodeBaselines":     50,
	// <2 items/s.
	"setProjectWebhooks":         10,
	"configurePortfolios":        10,
	"setProfileGroupPermissions": 10,
	"resetDefaultGates":          10,
	"resetDefaultProfiles":       10,
	"deleteProfiles":             10,
	"deleteGroups":               10,
	// Project-data migration tasks (see #311 / #326 / #300).
	"importProjectData":   20,
	"syncIssueMetadata":   10,
	"syncHotspotMetadata": 10,
}

// ProgressLogLabel optionally renames the message label used by
// NewProgressLogger. Tasks not in the map fall back to using the
// task name as the label (no behaviour change for them). Lets the
// log stream show ergonomic sentence-case labels instead of camelCase
// task names — e.g. the syncIssueMetadata task progress reads
// "Projects issue sync:" so operators tailing a busy run can tell
// it apart from the per-project per-issue lines that include the
// project key (#348).
var ProgressLogLabel = map[string]string{
	"syncIssueMetadata":   "Projects issue sync:",
	"syncHotspotMetadata": "Projects hotspot sync:",
}

// NewProgressLogger creates a progress logger for the given task and
// expected total. Uses the per-task entry in ProgressLogInterval when
// present, else the 20-item default. Always caps interval at total so
// the very last item still emits a "100%" line via the n==total
// branch in Increment. The message label is the per-task entry in
// ProgressLogLabel when present, else the raw task name (#348).
func NewProgressLogger(logger *slog.Logger, task string, total int) *ProgressLogger {
	// Default cadence is 20 items (#326 / #340).
	interval := int64(20)
	if explicit, ok := ProgressLogInterval[task]; ok && explicit > 0 {
		interval = explicit
	}
	label := task
	if l, ok := ProgressLogLabel[task]; ok {
		label = l
	}
	return &ProgressLogger{task: label, total: total, logger: logger, interval: capAtTotal(interval, total)}
}

// NewProgressLoggerWithInterval creates a ProgressLogger with an
// explicit per-call interval, bypassing the global ProgressLogInterval
// map. Used by inner-loop progress tracking (e.g., per-issue / per-
// hotspot sync, #300) where the label is human-facing and shared by
// many call sites, but the interval differs per metric.
func NewProgressLoggerWithInterval(logger *slog.Logger, task string, total int, interval int64) *ProgressLogger {
	if interval <= 0 {
		interval = 1
	}
	return &ProgressLogger{task: task, total: total, logger: logger, interval: capAtTotal(interval, total)}
}

// capAtTotal returns interval, but never larger than total. Both
// constructors share this rule: a very small batch (total < interval)
// must still emit its single end-of-task line via the n==total branch
// in Increment, otherwise the operator would see no completion marker
// at all.
func capAtTotal(interval int64, total int) int64 {
	if int64(total) < interval {
		return int64(total)
	}
	return interval
}

// Increment records one completed item. When the running count hits
// a multiple of the interval (or the total exactly), emits an INFO
// log line of the form "<task> N/M - X%". Safe for concurrent use.
func (p *ProgressLogger) Increment() {
	if p.interval <= 0 {
		return
	}
	n := p.done.Add(1)
	if n%p.interval == 0 || int(n) == p.total {
		percent := 0
		if p.total > 0 {
			percent = int(n * 100 / int64(p.total))
		}
		p.logger.Info(fmt.Sprintf("%s %d/%d - %d%%", p.task, n, p.total, percent))
	}
}

// Interval returns the resolved per-iteration interval (testing only).
func (p *ProgressLogger) Interval() int64 { return p.interval }

// Counts returns how many items are done and how many there are in total.
// A nil receiver reports 0, 0 so the tracker can ask a task that never
// registered a logger.
func (p *ProgressLogger) Counts() (done int64, total int) {
	if p == nil {
		return 0, 0
	}
	return p.done.Load(), p.total
}

// Fraction returns how far through the task's item count this logger has
// progressed, in [0,1]. A task with no known total (total <= 0) reports 1
// (complete) since there is nothing to wait on. Used by Tracker (#520) to
// blend in-flight task progress into the run-wide percentage without any
// task Run function needing to know about the tracker.
func (p *ProgressLogger) Fraction() float64 {
	if p.total <= 0 {
		return 1
	}
	n := p.done.Load()
	if int(n) >= p.total {
		return 1
	}
	return float64(n) / float64(p.total)
}
