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
// SPECIFIC_ANALYSIS is deliberately absent (#696): it is not applied at
// project scope either, but the migration approximates it by pushing two
// analyses instead of falling back to the org default, so the project is a
// Near Full Migration (flagged by the summary collector from the
// getNewCodePeriods extract, with the branches listed), not a Partial one.
var ncdTypesNotOnSQCProjectScope = map[string]bool{
	"REFERENCE_BRANCH": true,
}

// synthesizeSetNewCodePeriods reads each project's NCD type from the
// extract's getNewCodePeriods task and, for every project whose
// project-level NCD is one of the SQC-unsupported types (reference
// branch or specific analysis), writes a setNewCodePeriods JSONL row
// with ncd_fallback=true. The summary collector's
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

	for _, item := range ncdItems {
		cloudKey := cloudByProject[projID{item.ServerURL, jsonStringField(item.Data, "projectKey")}]
		if cloudKey == "" {
			continue
		}
		rec := ncdOverrideRecord(item.Data, cloudKey, hasReference[cloudKey] && !useSLB, seenFallback, seenBranchOverride)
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

// ncdOverrideRecord returns the setNewCodePeriods record for one extracted
// new-code item, or nil when it needs none. seenFallback and seenBranchOverride
// make each project produce at most one record of each kind.
func ncdOverrideRecord(data json.RawMessage, cloudKey string, slbHint bool, seenFallback, seenBranchOverride map[string]bool) map[string]any {
	branchKey := jsonStringField(data, "branchKey")
	ncdType := jsonStringField(data, "type")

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
	// Per-branch override that doesn't simply inherit the project-level NCD.
	// SonarQube Cloud has no per-branch NCD concept, so the branch will silently
	// inherit the project-level value. Flag the project as Partial once.
	seenBranchOverride[cloudKey] = true
	return map[string]any{
		"cloud_project_key":   cloudKey,
		"ncd_branch_override": true,
		"branch":              branchKey,
		"slb_hint":            slbHint,
	}
}
