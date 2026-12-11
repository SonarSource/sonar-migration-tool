// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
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

// selectNCDBaseline picks the baseline analysis among points (sorted oldest
// to newest) for def, and the newest point. ok is false when the branch needs
// no second scan: the type needs none, there is no previous version / the
// analysis was purged, or the baseline is the newest analysis itself.
func selectNCDBaseline(points []historyPoint, def ncdDef) (baseline, latest historyPoint, ok bool) {
	if len(points) < 2 {
		return historyPoint{}, historyPoint{}, false
	}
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
// needs as a first scan (#696). Always on, but it makes API calls only for
// branches with such a new code definition.
func newCodeBaselinesTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		ncps, _ := e.Store.ReadAll("getNewCodePeriods")
		branches, _ := e.Store.ReadAll("getBranches")
		globals, _ := e.Store.ReadAll("getGlobalNewCodePeriod")
		resolver := newNCDResolver(ncps, branches, globals)
		return forEachProjectBranch(ctx, e, "getNewCodeBaselines",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				def := resolver.resolve(projectKey, branch)
				if def.Type != ncdTypePreviousVersion && def.Type != ncdTypeSpecificAnalysis {
					return nil
				}
				return extractNewCodeBaseline(ctx, e, projectKey, branch, def, w)
			})
	}
}

func extractNewCodeBaseline(ctx context.Context, e *Executor, projectKey, branch string, def ncdDef, w *ChunkWriter) error {
	points, err := listHistoricalAnalyses(ctx, e, projectKey, branch)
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
		e.Logger.Debug("getNewCodeBaselines skipped", "project", projectKey, "branch", branch, "err", err)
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
