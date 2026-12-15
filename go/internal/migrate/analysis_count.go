// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"encoding/json"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// pushAnalysesTask is the tracker name of the analysis-push work unit (#718).
// It is a pseudo-task hosted by importProjectData: the pushes run inside it.
const pushAnalysesTask = "pushAnalyses"

// projectAnalysisTotal counts, from already-extracted data and with no API
// calls, how many analyses the project-data import will push (#718): one per
// branch that survives the run's branch filters, plus every replayable
// history point of that branch when --migrate_history is on. It mirrors
// projectHistoryPointTotal's branch pipeline so the count agrees with what the
// real import attempts.
//
// A previous-version or specific-analysis new code period needs a second,
// baseline analysis (#696). It is pushed whether or not --migrate_history is
// on, and retired by countAnalysisPushed like any other snapshot, so it is
// counted here too (see branchHasBaseline).
func projectAnalysisTotal(e *Executor) int {
	projects, err := readExtractItems(e, "getProjects")
	if err != nil || len(projects) == 0 {
		return 0
	}
	var history map[extractScope]int
	if e.MigrateHistory {
		history = countReplayableHistoryPoints(e)
	}
	baselines := countNewCodeBaselines(e)
	total := 0
	for _, p := range projects {
		serverKey := extractField(p.Data, "key")
		// createProjects skips a non-matching project, so none of its
		// analyses is ever pushed.
		if serverKey == "" || (e.ProjectKeyRe != nil && !e.ProjectKeyRe.MatchString(serverKey)) {
			continue
		}
		for _, b := range historyEligibleBranches(e, p.ServerURL, serverKey) {
			total++
			if branchHasBaseline(e, p.ServerURL, serverKey, b, baselines) {
				total++
			}
			total += history[extractScope{ServerURL: p.ServerURL, ProjectKey: serverKey, Branch: b.Name}]
		}
	}
	return total
}

// countNewCodeBaselines streams getNewCodeBaselines ONCE and returns the
// baseline loadNewCodeBaseline would pick for each (server, project, branch):
// the first record with a replayable date. The upfront count asks about every
// branch, and one pass per branch would rescan the whole extract each time.
func countNewCodeBaselines(e *Executor) map[extractScope]newCodeBaseline {
	found := make(map[extractScope]newCodeBaseline)
	for item := range structure.ExtractItems(e.ExportDir, e.Mapping, baselineExtractTask) {
		var hdr recordHeader
		if err := json.Unmarshal(item.Data, &hdr); err != nil {
			continue
		}
		scope := extractScope{ServerURL: item.ServerURL, ProjectKey: hdr.ProjectKey, Branch: hdr.Branch}
		if _, seen := found[scope]; seen {
			continue
		}
		if _, ok := historyPointDate(extractField(item.Data, "date")); !ok {
			continue
		}
		found[scope] = newCodeBaseline{NCDType: extractField(item.Data, "ncdType")}
	}
	return found
}

// branchHasBaseline reports whether migrateBranchHistory will replay a #696
// new-code baseline for the branch, given countNewCodeBaselines. It mirrors
// loadReplayableBaseline, which needs a branchImportContext this upfront count
// does not have. A short-lived branch never replays history (#655), so it has
// no baseline either.
func branchHasBaseline(e *Executor, serverURL, serverKey string, b branchInfo, baselines map[extractScope]newCodeBaseline) bool {
	if b.ShortLived {
		return false
	}
	base, ok := baselines[extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: b.Name}]
	return ok && baselineMatchesProjectNCD(e, serverURL, serverKey, sourceMainBranch(e, serverURL, serverKey), base)
}

// countAnalysisPushed records that one analysis was pushed, failed, or was
// skipped as unnecessary, toward the run-wide ETA (#718). Every outcome counts
// because each one removes a unit from the work left. Safe when no progress
// logger is registered, which is every run that has nothing to push.
func (e *Executor) countAnalysisPushed() {
	if e.AnalysisProgress != nil {
		e.AnalysisProgress.Increment()
	}
}

// analysisPushConcurrency is how many analyses are in flight at once, which
// is what the per-analysis prior is divided by (#718).
func analysisPushConcurrency(e *Executor) func() int {
	return func() int {
		if l := importProjectDataGateLimiter(e); l != nil {
			return l.Current()
		}
		return 1
	}
}

// registerAnalysisProgress gives the project-data import its own counted unit
// of work in the overall ETA (#718). It replaces the history-only unit
// of #554/#564: history points are analyses too, so one counter now covers
// them and the regular per-branch push alike.
func registerAnalysisProgress(e *Executor) {
	total := projectAnalysisTotal(e)
	if total <= 0 {
		return
	}
	e.AnalysisProgress = common.NewProgressLogger(e.Logger, pushAnalysesTask, total)
	e.Progress.Registry().Register(pushAnalysesTask, e.AnalysisProgress)
	e.Progress.AddPseudoTask(pushAnalysesTask, "importProjectData")
	e.Progress.SetWorkPlan(pushAnalysesTask, common.PriorSecondsPerAnalysis, analysisPushConcurrency(e))

	// History replay keeps its own progress lines in the log, but no longer
	// feeds the ETA on its own: the analysis counter above includes it.
	if points := projectHistoryPointTotal(e); points > 0 {
		e.HistoryProgress = common.NewProgressLogger(e.Logger, "migrateProjectHistory", points)
	}
}
