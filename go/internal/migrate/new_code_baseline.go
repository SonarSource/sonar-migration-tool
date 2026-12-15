// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"sort"
	"strings"
)

// #696 — new-code metrics on SonarQube Cloud are computed against a baseline
// analysis, so a branch whose new code is defined by "previous version" (or by
// a specific analysis) needs TWO analyses on the target: the baseline, which
// closes the previous version, and the latest one, which the regular import
// submits. Extract writes one getNewCodeBaselines record per project+branch for
// which such a baseline exists; this file replays it as a synthetic, backdated
// snapshot through the same machinery as --migrate_history (history.go), but
// without requiring that flag. Branches with any other new code definition
// (number of days, reference branch) have no record and keep their single scan.

const (
	// baselineExtractTask is the extract task whose records name the baseline
	// analysis of each branch whose new code needs one (#696).
	baselineExtractTask = "getNewCodeBaselines"

	// ncdTypeSpecificAnalysis is the SonarQube Server new code definition that
	// pins the start of the new code to one analysis.
	ncdTypeSpecificAnalysis = "SPECIFIC_ANALYSIS"

	// baselineVersionSuffix distinguishes the baseline snapshot's project
	// version from the latest analysis's when the two are equal (see
	// stampBaselineVersion).
	baselineVersionSuffix = "-ncp-baseline"
)

// newCodeBaseline is one extracted baseline record: the snapshot to replay and
// what the source new code definition was.
type newCodeBaseline struct {
	Snapshot historySnapshot
	NCDType  string
	// AnalysisKey is the source analysis uuid, set for SPECIFIC_ANALYSIS only.
	AnalysisKey string
}

// loadNewCodeBaseline reads the baseline record of one project+branch. ok is
// false when extract wrote none: the branch's new code needs no second scan,
// or the extract predates #696. A record with an unparseable date cannot be
// placed on the target's timeline and counts as absent, exactly as for history
// points.
func loadNewCodeBaseline(e *Executor, serverURL, serverKey, branch string) (newCodeBaseline, bool) {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	for item := range scopedExtractItems(e, baselineExtractTask, scope) {
		date, ok := historyPointDate(extractField(item.Data, "date"))
		if !ok {
			continue
		}
		ncdType := extractField(item.Data, "ncdType")
		version := extractField(item.Data, "projectVersion")
		if ncdType == ncdTypeSpecificAnalysis {
			version = stampBaselineVersion(version, extractField(item.Data, "latestProjectVersion"))
		}
		return newCodeBaseline{
			Snapshot: historySnapshot{
				Date:           date,
				ProjectVersion: version,
				Measures:       extractHistoryMeasures(item.Data, serverKey),
				// Not part of the --migrate_history pre-count (see
				// withNewCodeBaseline), so it must not move HistoryProgress.
				Uncounted: true,
			},
			NCDType:     ncdType,
			AnalysisKey: extractField(item.Data, "analysisKey"),
		}, true
	}
	return newCodeBaseline{}, false
}

// sourceMainBranch returns the name of the source project's main branch as
// getBranches recorded it, or "" when extract has no main-branch record.
func sourceMainBranch(e *Executor, serverURL, serverKey string) string {
	for _, b := range collectBranchInfo(e, serverURL, serverKey) {
		if b.IsMain {
			return b.Name
		}
	}
	return ""
}

// projectNCDType returns the upper-case type of the new code definition
// SonarQube Cloud will use project-wide: the main branch's record, else the
// project-level one, else the instance-wide default. "" when extract holds none.
func projectNCDType(e *Executor, serverURL, serverKey, mainBranch string) string {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey}
	projectLevel, mainLevel := "", ""
	for item := range scopedExtractItems(e, "getNewCodePeriods", scope) {
		t := strings.ToUpper(extractField(item.Data, "type"))
		switch branch := extractField(item.Data, "branchKey"); {
		case branch == "":
			projectLevel = t
		case branch == mainBranch:
			mainLevel = t
		}
	}
	if mainLevel != "" {
		return mainLevel
	}
	if projectLevel != "" {
		return projectLevel
	}
	if items, err := readExtractItems(e, "getGlobalNewCodePeriod"); err == nil && len(items) > 0 {
		return strings.ToUpper(extractField(items[0].Data, "type"))
	}
	return ""
}

// baselineMatchesProjectNCD reports whether a baseline serves the new code
// definition SonarQube Cloud will actually apply. Cloud has one new code
// definition per project, so a branch whose own source definition differs from
// the project-wide one (a per-branch override, #134) gets none of the benefit
// of a second scan. A specific analysis is applied as "previous version", so
// the two compare as equal. Unknown project definition counts as a match.
func baselineMatchesProjectNCD(e *Executor, serverURL, serverKey, mainBranch string, base newCodeBaseline) bool {
	projectType := projectNCDType(e, serverURL, serverKey, mainBranch)
	if projectType == "" {
		return true
	}
	return normalizeNCDType(projectType) == normalizeNCDType(base.NCDType)
}

func normalizeNCDType(t string) string {
	if t == ncdTypeSpecificAnalysis {
		return "PREVIOUS_VERSION"
	}
	return t
}

// baselineReplayableOnMain predicts, from the extract alone, whether the main
// branch's regular import leaves room for the baseline: replayableHistory
// drops a point dated at or after the branch's last-analysis date. (A target
// that already holds the baseline, or a runtime submission failure, cannot be
// known here; migrateBranchHistory handles those.)
func baselineReplayableOnMain(e *Executor, serverURL, serverKey string, base newCodeBaseline) bool {
	for _, b := range collectBranchInfo(e, serverURL, serverKey) {
		if b.IsMain {
			return b.LastAnalysisDate.IsZero() || base.Snapshot.Date.Before(b.LastAnalysisDate)
		}
	}
	return true
}

// stampBaselineVersion returns the project version the baseline snapshot of a
// SPECIFIC_ANALYSIS definition is submitted with. SonarQube Cloud cannot pin the
// new code to one analysis; the migrated project uses "previous version"
// instead, which only has a reference when the project version CHANGES between
// two analyses. A source analysis in the middle of a version has the same
// version as the latest one, so the baseline would be no earlier version at
// all. A suffix makes it one, without touching the latest analysis's own
// version. A baseline that already differs from the latest keeps its version.
func stampBaselineVersion(baselineVersion, latestVersion string) string {
	if baselineVersion != latestVersion {
		return baselineVersion
	}
	if baselineVersion == "" {
		// No source version at all: avoid a bare "-ncp-baseline".
		return strings.TrimPrefix(baselineVersionSuffix, "-")
	}
	return baselineVersion + baselineVersionSuffix
}

// withNewCodeBaseline adds the baseline snapshot to a branch's extracted
// history, oldest to newest, keeping at most one snapshot per instant: the
// target refuses two analyses with the same date. Where the baseline shares an
// instant with a history point it replaces it (and takes over its place in the
// --migrate_history pre-count), since only the baseline carries the version the
// new code depends on. The input is never modified. ok false returns history
// unchanged.
func withNewCodeBaseline(history []historySnapshot, base newCodeBaseline, ok bool) []historySnapshot {
	if !ok {
		return history
	}
	out := make([]historySnapshot, 0, len(history)+1)
	snap := base.Snapshot
	for _, h := range history {
		if h.Date.Equal(snap.Date) {
			// The history point was pre-counted: so is its replacement.
			snap.Uncounted = h.Uncounted
			continue
		}
		out = append(out, h)
	}
	out = append(out, snap)
	sort.SliceStable(out, func(i, j int) bool { return out[i].Date.Before(out[j].Date) })
	return out
}

// countedSnapshots is how many of snaps count toward HistoryProgress.
func countedSnapshots(snaps []historySnapshot) int {
	n := 0
	for _, s := range snaps {
		if !s.Uncounted {
			n++
		}
	}
	return n
}

// revertSpecificAnalysisNCD puts a project whose source new code is a specific
// analysis back on the org-default definition when its baseline analysis could
// not be replayed (submission failed, no usable quality profile, ...):
// "previous version" would have no reference there. Best-effort; failures are
// logged. The setNewCodePeriods sidecar marker is not rewritten.
func revertSpecificAnalysisNCD(ctx context.Context, e *Executor, bctx branchImportContext) {
	if e.Cloud == nil || e.Cloud.Settings == nil {
		return
	}
	orgType, orgValue := projectScopeOrgDefaultNCD(e)
	e.Logger.Warn("new code baseline analysis was not replayed: reverting the project's new code definition to the org default",
		"project", bctx.CloudKey, "org_default_type", orgType)
	if err := e.Cloud.Settings.Set(ctx, bctx.CloudKey, settingLeakPeriod, orgValue, ""); err != nil {
		logAPIWarn(e.Logger, "reverting new code value failed", err, "project", bctx.CloudKey)
		return
	}
	if err := e.Cloud.Settings.Set(ctx, bctx.CloudKey, settingLeakPeriodType, orgType, ""); err != nil {
		logAPIWarn(e.Logger, "reverting new code type failed", err, "project", bctx.CloudKey)
	}
}
