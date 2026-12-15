// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package predict

import (
	"encoding/json"
	"fmt"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// ncdTypesNotOnSQCProjectScope lists the SonarQube Server new-code-
// definition types that exist on SQC at org level but NOT at project
// level — the real migrate task falls back to the org default for
// these. Mirrored from migrate.sqcProjectNewCodeType (the inverse set).
//
// SPECIFIC_ANALYSIS is handled apart (#696): when its baseline analysis is
// available the migration sets previous_version and pushes two analyses (a
// Near Full Migration, forecast with an ncd_specific_analysis record); when the
// baseline is gone it falls back to the org default like the other types.
var ncdTypesNotOnSQCProjectScope = map[string]bool{
	"REFERENCE_BRANCH": true,
}

const ncdTypeSpecificAnalysis = "SPECIFIC_ANALYSIS"

// specificBaselines is the set of (cloud key, branch) that have a
// SPECIFIC_ANALYSIS record in the getNewCodeBaselines extract, i.e. whose
// baseline analysis still exists on the source.
type specificBaselines map[string]map[string]bool

func (b specificBaselines) has(cloudKey, branch string) bool { return b[cloudKey][branch] }

// readSpecificBaselines reads the getNewCodeBaselines extract, keyed by cloud
// project key.
func readSpecificBaselines(exportDir string, extractMapping structure.ExtractMapping, cloudByProject map[projID]string) specificBaselines {
	out := specificBaselines{}
	for item := range structure.ExtractItems(exportDir, extractMapping, "getNewCodeBaselines") {
		if jsonStringField(item.Data, "ncdType") != ncdTypeSpecificAnalysis {
			continue
		}
		cloudKey := cloudByProject[projID{item.ServerURL, jsonStringField(item.Data, "projectKey")}]
		branch := jsonStringField(item.Data, "branch")
		if cloudKey == "" || branch == "" {
			continue
		}
		if out[cloudKey] == nil {
			out[cloudKey] = map[string]bool{}
		}
		out[cloudKey][branch] = true
	}
	return out
}

// synthesizeSetNewCodePeriods reads each project's NCD type from the
// extract's getNewCodePeriods task and, for every project whose
// project-level NCD is one of the SQC-unsupported types (reference
// branch, or specific analysis without an available baseline), writes a
// setNewCodePeriods JSONL row with ncd_fallback=true. A specific analysis
// whose baseline is available gets an ncd_specific_analysis row instead (two
// analyses, Near Full Migration). The summary collector's
// applyNCDFallbackPartials picks those rows up and moves the project
// from Succeeded → Partial with an explanatory Issue (#240
// follow-up).
//
// The synthesizer joins extract items back to the synthesized
// createProjects rows by (server_url, projectKey) so the
// cloud_project_key matches what the rest of the predict pipeline
// uses.
func synthesizeSetNewCodePeriods(exportDir, runDir string, extractMapping structure.ExtractMapping, useSLB bool) error {
	ncdItems, err := structure.ReadExtractData(exportDir, extractMapping, "getNewCodePeriods")
	if err != nil {
		return fmt.Errorf("reading getNewCodePeriods extract: %w", err)
	}
	if len(ncdItems) == 0 {
		return nil
	}

	store := common.NewDataStore(runDir)
	projects, err := store.ReadAll("createProjects")
	if err != nil || len(projects) == 0 {
		return nil
	}

	// Index (server_url, source key) → cloud_project_key.
	cloudByProject := buildCloudByProject(projects)

	w, err := store.Writer("setNewCodePeriods")
	if err != nil {
		return err
	}

	// Projects with reference-branch new code anywhere (project level or on a
	// branch), decided up front: a project's override record is written once,
	// possibly for a different branch than the reference-branch one (#655).
	hasReference := make(map[string]bool)
	for _, item := range ncdItems {
		if jsonStringField(item.Data, "type") == "REFERENCE_BRANCH" {
			hasReference[cloudByProject[projID{item.ServerURL, jsonStringField(item.Data, "projectKey")}]] = true
		}
	}

	seenFallback := make(map[string]bool, len(ncdItems))
	seenBranchOverride := make(map[string]bool, len(ncdItems))
	ctx := ncdContext{
		baselines: readSpecificBaselines(exportDir, extractMapping, cloudByProject),
		mainByKey: mainBranchByCloudKey(projects),
	}

	for _, item := range ncdItems {
		cloudKey := cloudByProject[projID{item.ServerURL, jsonStringField(item.Data, "projectKey")}]
		if cloudKey == "" {
			continue
		}
		rec := ncdOverrideRecord(item.Data, cloudKey, hasReference[cloudKey] && !useSLB, ctx, seenFallback, seenBranchOverride)
		if rec == nil {
			continue
		}
		b, _ := json.Marshal(rec)
		if err := w.WriteOne(b); err != nil {
			return err
		}
	}
	return nil
}

// ncdContext carries what ncdOverrideRecord needs beyond the record itself.
type ncdContext struct {
	baselines specificBaselines
	mainByKey map[string]string
}

// mainBranchByCloudKey maps cloud project key to the main branch recorded in
// createProjects (default "master", as the migrate task assumes).
func mainBranchByCloudKey(projects []json.RawMessage) map[string]string {
	out := make(map[string]string, len(projects))
	for _, p := range projects {
		main := jsonStringField(p, "main_branch")
		if main == "" {
			main = "master"
		}
		out[jsonStringField(p, "cloud_project_key")] = main
	}
	return out
}

// ncdOverrideRecord returns the setNewCodePeriods record for one extracted
// new-code item, or nil when it needs none. seenFallback and seenBranchOverride
// make each project produce at most one record of each kind.
func ncdOverrideRecord(data json.RawMessage, cloudKey string, slbHint bool, ctx ncdContext, seenFallback, seenBranchOverride map[string]bool) map[string]any {
	branchKey := jsonStringField(data, "branchKey")
	ncdType := jsonStringField(data, "type")
	main := ctx.mainByKey[cloudKey]
	if main == "" {
		main = "master"
	}

	if ncdType == ncdTypeSpecificAnalysis && (branchKey == "" || branchKey == main) {
		return specificAnalysisRecord(cloudKey, main, ncdType, slbHint, ctx, seenFallback)
	}
	if branchKey == "" {
		// Project-level record. Only flag fallback for SQC-unsupported NCD types.
		if !ncdTypesNotOnSQCProjectScope[ncdType] || seenFallback[cloudKey] {
			return nil
		}
		seenFallback[cloudKey] = true
		return map[string]any{
			"cloud_project_key": cloudKey,
			"source_ncd_type":   ncdType,
			"ncd_fallback":      true,
			"slb_hint":          slbHint,
		}
	}
	if jsonBoolField(data, "inherited") || seenBranchOverride[cloudKey] {
		return nil
	}
	// A non-main branch with its own specific analysis and a migrated baseline
	// is approximated with two analyses (#696): not an override to flag.
	if ncdType == ncdTypeSpecificAnalysis && ctx.baselines.has(cloudKey, branchKey) {
		return nil
	}
	// Per-branch override that doesn't simply inherit the project-level NCD.
	// SonarQube Cloud has no per-branch NCD concept, so the branch will silently
	// inherit the project-level value. Flag the project as Partial once.
	seenBranchOverride[cloudKey] = true
	return map[string]any{
		"cloud_project_key":   cloudKey,
		"ncd_branch_override": true,
		"branch":              branchKey,
		"source_ncd_type":     ncdType,
		"slb_hint":            slbHint,
	}
}

// specificAnalysisRecord forecasts a project-level specific-analysis new code:
// previous version with two analyses when the main branch's baseline is
// available (ncd_specific_analysis), else the org-default fallback.
func specificAnalysisRecord(cloudKey, main, ncdType string, slbHint bool, ctx ncdContext, seenFallback map[string]bool) map[string]any {
	if seenFallback[cloudKey] {
		return nil
	}
	seenFallback[cloudKey] = true
	if ctx.baselines.has(cloudKey, main) {
		return map[string]any{
			"cloud_project_key":     cloudKey,
			"source_ncd_type":       ncdType,
			"ncd_specific_analysis": true,
			"branchKey":             main,
			"slb_hint":              slbHint,
		}
	}
	return map[string]any{
		"cloud_project_key": cloudKey,
		"source_ncd_type":   ncdType,
		"ncd_fallback":      true,
		"slb_hint":          slbHint,
	}
}
