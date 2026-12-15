// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

// #696 — SonarQube Cloud computes "new code" metrics against a baseline
// analysis, so a branch whose new code period is "previous version" (or a
// specific analysis) needs two scans on the target: the baseline, and the
// latest one (which the regular import already submits). This task extracts
// the baseline point for every project+branch that needs one.

const (
	ncdTypePreviousVersion  = "PREVIOUS_VERSION"
	ncdTypeSpecificAnalysis = "SPECIFIC_ANALYSIS"
)

// ncdDef is one new code definition: its (upper-case) type and value.
type ncdDef struct {
	Type  string
	Value string
}

// ncdResolver resolves the effective new code definition of a branch from the
// getNewCodePeriods and getGlobalNewCodePeriod extracts and getBranches.
type ncdResolver struct {
	perBranch map[string]ncdDef // projectKey + "\x00" + branch
	project   map[string]ncdDef // project-level record (empty branchKey)
	mainName  map[string]string // projectKey -> main branch name
	global    ncdDef
}

func ncdBranchKey(projectKey, branch string) string { return projectKey + "\x00" + branch }

func newNCDResolver(ncps, branches, globals []json.RawMessage) *ncdResolver {
	r := &ncdResolver{
		perBranch: map[string]ncdDef{},
		project:   map[string]ncdDef{},
		mainName:  map[string]string{},
	}
	for _, item := range ncps {
		def := ncdDef{Type: strings.ToUpper(extractField(item, "type")), Value: extractField(item, "value")}
		projectKey := extractField(item, "projectKey")
		if branch := extractField(item, "branchKey"); branch != "" {
			r.perBranch[ncdBranchKey(projectKey, branch)] = def
		} else {
			r.project[projectKey] = def
		}
	}
	for _, b := range branches {
		if isMainBranchRecord(b) {
			r.mainName[extractField(b, "projectKey")] = extractField(b, "name")
		}
	}
	if len(globals) > 0 {
		r.global = ncdDef{Type: strings.ToUpper(extractField(globals[0], "type")), Value: extractField(globals[0], "value")}
	}
	return r
}

func isMainBranchRecord(b json.RawMessage) bool {
	return strings.EqualFold(extractField(b, "isMain"), "true")
}

// resolve returns the effective definition of projectKey's branch: the
// branch's own record, else the project-level one, else the main branch's
// record, else the instance-wide default. The zero value means unknown.
func (r *ncdResolver) resolve(projectKey, branch string) ncdDef {
	if def, ok := r.perBranch[ncdBranchKey(projectKey, branch)]; ok {
		return def
	}
	if def, ok := r.project[projectKey]; ok {
		return def
	}
	if main := r.mainName[projectKey]; main != "" {
		if def, ok := r.perBranch[ncdBranchKey(projectKey, main)]; ok {
			return def
		}
	}
	return r.global
}

// selectNCDBaseline picks the baseline analysis among points for def, and the
// newest point. points are re-sorted here (date, then analysis key) so the
// result is deterministic even when analyses share a timestamp. For
// PREVIOUS_VERSION the baseline is the newest analysis whose version differs
// from the latest one's, i.e. the last analysis of the immediately previous
// version; with a history of versions A,B,A that is the last B, just before
// the first scan of the latest contiguous run of A. ok is false when the branch needs
// no second scan: the type needs none, there is no previous version / the
// analysis was purged, or the baseline is the newest analysis itself.
func selectNCDBaseline(points []historyPoint, def ncdDef) (baseline, latest historyPoint, ok bool) {
	if len(points) < 2 {
		return historyPoint{}, historyPoint{}, false
	}
	points = sortedHistoryPoints(points)
	latest = points[len(points)-1]
	older := points[:len(points)-1]
	switch def.Type {
	case ncdTypePreviousVersion:
		for i := len(older) - 1; i >= 0; i-- {
			if older[i].ProjectVersion != latest.ProjectVersion {
				return older[i], latest, true
			}
		}
	case ncdTypeSpecificAnalysis:
		for _, p := range older {
			if def.Value != "" && p.Key == def.Value {
				return p, latest, true
			}
		}
	}
	return historyPoint{}, historyPoint{}, false
}

// newCodeBaselinesTask extracts, per project+branch whose new code is the
// previous version or a specific analysis, the baseline analysis the target
// needs as a first scan (#696). Always on, but the analysis-history API is
// called only for branches whose resolved definition is one of those two
// types (DAYS / REFERENCE_BRANCH branches cost nothing).
//
// It needs the new code definitions: when neither getNewCodePeriods nor
// getGlobalNewCodePeriod was extracted (e.g. excluded by --objects) it skips
// with a warning rather than guessing, and branches left without any
// definition are counted in a warning at the end.
func newCodeBaselinesTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		ncps, _ := e.Store.ReadAll("getNewCodePeriods")
		branches, _ := e.Store.ReadAll("getBranches")
		globals, _ := e.Store.ReadAll("getGlobalNewCodePeriod")
		if len(ncps) == 0 && len(globals) == 0 {
			e.Logger.Warn("getNewCodeBaselines skipped: no new code definitions extracted (getNewCodePeriods and getGlobalNewCodePeriod are empty or excluded)")
			return nil
		}
		resolver := newNCDResolver(ncps, branches, globals)
		unresolved := 0
		err := forEachProjectBranch(ctx, e, "getNewCodeBaselines",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				def := resolver.resolve(projectKey, branch)
				if def.Type == "" {
					unresolved++
					return nil
				}
				if def.Type != ncdTypePreviousVersion && def.Type != ncdTypeSpecificAnalysis {
					return nil
				}
				return extractNewCodeBaseline(ctx, e, projectKey, branch, def, w)
			})
		if unresolved > 0 {
			e.Logger.Warn("getNewCodeBaselines: branches with no resolvable new code definition were skipped",
				"branches", unresolved, "globalExtracted", len(globals) > 0)
		}
		return err
	}
}

// ncdHistoryPageSize and ncdHistoryMaxPages bound the baseline history scan.
const (
	ncdHistoryPageSize = 500
	ncdHistoryMaxPages = 20
)

// listBaselineCandidates walks /api/project_analyses/search newest-first and
// stops as soon as the baseline for def is guaranteed to be in the collected
// points: PREVIOUS_VERSION once an analysis of a different version than the
// newest one is seen, SPECIFIC_ANALYSIS once the analysis key is seen. This
// avoids reading the whole history (up to 20 x 500 analyses) for the common
// case where the baseline is near the top. The result is sorted oldest to
// newest. (getProjectAnalyses is not reusable: it is project-level, not
// per-branch, and filtered by CE task type and a 30-day window.)
func listBaselineCandidates(ctx context.Context, e *Executor, projectKey, branch string, def ncdDef) ([]historyPoint, error) {
	var points []historyPoint
	for page := 1; page <= ncdHistoryMaxPages; page++ {
		params := url.Values{
			"project": {projectKey},
			"p":       {strconv.Itoa(page)},
			"ps":      {strconv.Itoa(ncdHistoryPageSize)},
		}
		if branch != "" {
			params.Set("branch", branch)
		}
		raw, err := e.Raw.Get(ctx, "api/project_analyses/search", params)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Analyses []json.RawMessage `json:"analyses"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Analyses {
			date := parseHistoryDate(extractField(item, "date"))
			if date.IsZero() {
				continue
			}
			points = append(points, historyPoint{
				Date:           date,
				ProjectVersion: extractField(item, "projectVersion"),
				Key:            extractField(item, "key"),
			})
		}
		if len(resp.Analyses) < ncdHistoryPageSize || baselineReached(points, def) {
			return sortedHistoryPoints(points), nil
		}
	}
	e.Logger.Warn("getNewCodeBaselines: analysis history scan hit the page limit",
		"project", projectKey, "branch", branch, "analyses", len(points))
	return sortedHistoryPoints(points), nil
}

// baselineReached reports whether points (collected newest-first) already
// contain the baseline analysis for def.
func baselineReached(points []historyPoint, def ncdDef) bool {
	if len(points) == 0 {
		return false
	}
	switch def.Type {
	case ncdTypePreviousVersion:
		newest := sortedHistoryPoints(points)
		latest := newest[len(newest)-1].ProjectVersion
		for _, p := range points {
			if p.ProjectVersion != latest {
				return true
			}
		}
	case ncdTypeSpecificAnalysis:
		for _, p := range points {
			if p.Key == def.Value {
				return true
			}
		}
	}
	return false
}

// sortedHistoryPoints returns a copy of points sorted oldest to newest, with
// the analysis key as a tie-break so identical timestamps order stably.
func sortedHistoryPoints(points []historyPoint) []historyPoint {
	out := append([]historyPoint(nil), points...)
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].Date.Equal(out[j].Date) {
			return out[i].Date.Before(out[j].Date)
		}
		return out[i].Key < out[j].Key
	})
	return out
}

func extractNewCodeBaseline(ctx context.Context, e *Executor, projectKey, branch string, def ncdDef, w *ChunkWriter) error {
	points, err := listBaselineCandidates(ctx, e, projectKey, branch, def)
	if err == nil {
		baseline, latest, ok := selectNCDBaseline(points, def)
		if !ok {
			return nil
		}
		var measures []map[string]string
		measures, err = fetchHistoricalMeasures(ctx, e, projectKey, branch, baseline.Date)
		if err == nil {
			return writeNCDBaseline(e, w, ncdBaselineScope{projectKey, branch}, def, [2]historyPoint{baseline, latest}, measures)
		}
	}
	if isNonFatalHTTPErr(err) {
		e.Logger.Warn("getNewCodeBaselines skipped", "project", projectKey, "branch", branch, "err", err)
		return nil
	}
	return err
}

// ncdBaselineScope identifies the project+branch a baseline record belongs to.
type ncdBaselineScope struct{ ProjectKey, Branch string }

// writeNCDBaseline writes one baseline record; points is {baseline, latest}.
func writeNCDBaseline(e *Executor, w *ChunkWriter, scope ncdBaselineScope, def ncdDef, points [2]historyPoint, measures []map[string]string) error {
	baseline, latest := points[0], points[1]
	projectKey, branch := scope.ProjectKey, scope.Branch
	record := map[string]any{
		"projectKey":           projectKey,
		"branch":               branch,
		"ncdType":              def.Type,
		"date":                 baseline.Date.Format(time.RFC3339),
		"projectVersion":       baseline.ProjectVersion,
		"latestProjectVersion": latest.ProjectVersion,
		"measures":             measures,
		"serverUrl":            e.ServerURL,
	}
	if def.Type == ncdTypeSpecificAnalysis {
		record["analysisKey"] = baseline.Key
	}
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return w.WriteOne(b)
}
