// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package summary

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// #696 — a SonarQube Server branch whose new code is defined by a specific
// analysis (an analysis id) has no equivalent on SonarQube Cloud. When the
// baseline analysis is still available, the migration approximates it with
// "previous version" and two pushed analyses, so the project is not a full
// migration: it is reported as Near Full Migration and the affected branches
// are listed in the project's Details column and in the limitations. When the
// baseline is missing (purged), the project falls back to the org default (an
// ncd_fallback record, Partial) and is NOT listed here.
//
// Evidence of "two analyses" comes from the migrate-written (or predict-
// synthesized) setNewCodePeriods marker ncd_specific_analysis for the main /
// project-level definition, and from the getNewCodeBaselines extract for any
// other branch. Branches that are not migrated (noData / branchLimit) are
// excluded.

// ncdTypeSpecificAnalysis is the SonarQube Server new-code-definition type.
const ncdTypeSpecificAnalysis = "SPECIFIC_ANALYSIS"

// defaultMainBranch is the main branch assumed when createProjects carries
// none, matching runSetNewCodePeriods.
const defaultMainBranch = "master"

// maxListedSpecificAnalysisProjects caps how many projects the limitation
// bullet spells out; the rest are summarized as a count.
const maxListedSpecificAnalysisProjects = 10

// projectNCD is one project's extracted new-code definitions: the type of the
// project-level record (branchKey empty), if any, and the type of every
// branch that has a record of its own.
type projectNCD struct {
	projectType string
	perBranch   map[string]string
}

// specificAnalysisProject identifies a source project by server and key.
type specificAnalysisProject struct {
	serverURL, projectKey string
}

// specificEvidence is what proves that a specific-analysis branch really gets
// two analyses on the target.
type specificEvidence struct {
	// marked is true when the setNewCodePeriods ncd_specific_analysis marker
	// exists for the project; markedBranch is the branch it names ("" = main).
	marked       bool
	markedBranch string
	// baselined are the branches with a SPECIFIC_ANALYSIS getNewCodeBaselines
	// record (their baseline analysis still exists on the source).
	baselined map[string]bool
	// excluded are branches that are not migrated (noData / branchLimit).
	excluded map[string]bool
}

// collectSpecificAnalysisMarkers returns, per cloud project key, the branch
// named by the ncd_specific_analysis marker in setNewCodePeriods ("" when the
// marker carries none, meaning the main branch).
func collectSpecificAnalysisMarkers(store *common.DataStore) map[string]string {
	items, err := store.ReadAll("setNewCodePeriods")
	if err != nil {
		return nil
	}
	out := make(map[string]string)
	for _, item := range items {
		if !jsonBool(item, "ncd_specific_analysis") {
			continue
		}
		if key := jsonStr(item, "cloud_project_key"); key != "" {
			out[key] = jsonStr(item, "branchKey")
		}
	}
	return out
}

// collectSpecificAnalysisBaselines returns the branches that have a
// SPECIFIC_ANALYSIS baseline record in the getNewCodeBaselines extract, per
// source project.
func collectSpecificAnalysisBaselines(exportDir string, mapping structure.ExtractMapping) map[specificAnalysisProject]map[string]bool {
	out := make(map[specificAnalysisProject]map[string]bool)
	if mapping == nil {
		return out
	}
	for item := range structure.ExtractItems(exportDir, mapping, "getNewCodeBaselines") {
		if !strings.EqualFold(common.ExtractField(item.Data, "ncdType"), ncdTypeSpecificAnalysis) {
			continue
		}
		branch := common.ExtractField(item.Data, "branch")
		if branch == "" {
			continue
		}
		pk := specificAnalysisProject{item.ServerURL, common.ExtractField(item.Data, "projectKey")}
		if out[pk] == nil {
			out[pk] = map[string]bool{}
		}
		out[pk][branch] = true
	}
	return out
}

// baselinedByCloudKey re-keys the baselines by cloud project key using the
// createProjects rows.
func baselinedByCloudKey(runDir, exportDir string, mapping structure.ExtractMapping) map[string]map[string]bool {
	base := collectSpecificAnalysisBaselines(exportDir, mapping)
	out := make(map[string]map[string]bool)
	if len(base) == 0 {
		return out
	}
	created, _ := common.NewDataStore(runDir).ReadAll("createProjects")
	for _, p := range created {
		pk := specificAnalysisProject{common.ExtractField(p, "server_url"), common.ExtractField(p, "key")}
		if cloudKey := common.ExtractField(p, "cloud_project_key"); cloudKey != "" && base[pk] != nil {
			out[cloudKey] = base[pk]
		}
	}
	return out
}

// collectSpecificAnalysisBranches returns, per cloud project key, the sorted
// branches whose effective new code definition on the source is a specific
// analysis AND for which two analyses are evidenced (see specificEvidence).
// A branch with no record of its own inherits the project-level definition.
// The actual and predictive reports share it: predict synthesizes the same
// setNewCodePeriods markers.
func collectSpecificAnalysisBranches(runDir, exportDir string, mapping structure.ExtractMapping) map[string][]string {
	if mapping == nil {
		return nil
	}
	items, err := structure.ReadExtractData(exportDir, mapping, "getNewCodePeriods")
	if err != nil || len(items) == 0 {
		return nil
	}
	definitions := groupProjectNCDs(items)
	branchesByProject := specificAnalysisProjectBranches(exportDir, mapping)
	baselines := collectSpecificAnalysisBaselines(exportDir, mapping)
	store := common.NewDataStore(runDir)
	markers := collectSpecificAnalysisMarkers(store)
	noData, limited := collectBranchNoData(store), collectBranchLimitSkips(store)
	created, _ := store.ReadAll("createProjects")
	result := make(map[string][]string)
	for _, p := range created {
		pk := specificAnalysisProject{common.ExtractField(p, "server_url"), common.ExtractField(p, "key")}
		cloudKey := common.ExtractField(p, "cloud_project_key")
		markedBranch, marked := markers[cloudKey]
		ev := specificEvidence{
			marked: marked, markedBranch: markedBranch, baselined: baselines[pk],
			excluded: toSet(noData[cloudKey], limited[cloudKey]),
		}
		cloudKey, names := specificAnalysisForProject(p, definitions, branchesByProject, ev)
		if len(names) > 0 {
			result[cloudKey] = names
		}
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

// groupProjectNCDs folds the getNewCodePeriods records into one projectNCD per
// source project.
func groupProjectNCDs(items []structure.ExtractItem) map[specificAnalysisProject]*projectNCD {
	definitions := make(map[specificAnalysisProject]*projectNCD)
	for _, item := range items {
		pk := specificAnalysisProject{item.ServerURL, common.ExtractField(item.Data, "projectKey")}
		def := definitions[pk]
		if def == nil {
			def = &projectNCD{perBranch: map[string]string{}}
			definitions[pk] = def
		}
		ncdType := strings.ToUpper(common.ExtractField(item.Data, "type"))
		if branch := common.ExtractField(item.Data, "branchKey"); branch != "" {
			def.perBranch[branch] = ncdType
		} else {
			def.projectType = ncdType
		}
	}
	return definitions
}

// specificAnalysisForProject resolves one createProjects row to its cloud key
// and the branches whose new code is a specific analysis (none when the
// project has no definition or no cloud key).
func specificAnalysisForProject(p json.RawMessage, definitions map[specificAnalysisProject]*projectNCD,
	branchesByProject map[specificAnalysisProject][]string, ev specificEvidence) (string, []string) {
	pk := specificAnalysisProject{common.ExtractField(p, "server_url"), common.ExtractField(p, "key")}
	cloudKey := common.ExtractField(p, "cloud_project_key")
	def := definitions[pk]
	if def == nil || cloudKey == "" {
		return "", nil
	}
	mainBranch := common.ExtractField(p, "main_branch")
	if mainBranch == "" {
		mainBranch = defaultMainBranch
	}
	return cloudKey, specificAnalysisBranchNames(def, branchesByProject[pk], mainBranch, ev)
}

// toSet builds a set from branch name lists.
func toSet(lists ...[]string) map[string]bool {
	out := make(map[string]bool)
	for _, l := range lists {
		for _, b := range l {
			out[b] = true
		}
	}
	return out
}

// specificAnalysisBranchNames lists, sorted, the branches of one project whose
// effective definition is a specific analysis and that get two analyses. known
// are the project's branches from the getBranches extract. The main branch
// (the project-level definition) needs the ncd_specific_analysis marker; any
// other branch needs a SPECIFIC_ANALYSIS baseline record. Without the evidence
// the project fell back to the org default and is not listed.
func specificAnalysisBranchNames(def *projectNCD, known []string, mainBranch string, ev specificEvidence) []string {
	projectType := def.projectType
	if projectType == "" {
		projectType = def.perBranch[mainBranch]
	}
	seen := make(map[string]bool)
	if ev.marked {
		main := ev.markedBranch
		if main == "" {
			main = mainBranch
		}
		seen[main] = true
	}
	addBaselinedBranches(seen, def, known, mainBranch, projectType, ev)
	names := make([]string, 0, len(seen))
	for branch := range seen {
		if !ev.excluded[branch] {
			names = append(names, branch)
		}
	}
	sort.Strings(names)
	return names
}

// addBaselinedBranches adds the non-main branches that carry a baseline record
// and whose effective definition is a specific analysis: their own override, or
// the project-level type for a branch with no override of its own.
func addBaselinedBranches(seen map[string]bool, def *projectNCD, known []string, mainBranch, projectType string, ev specificEvidence) {
	for branch, ncdType := range def.perBranch {
		if ncdType == ncdTypeSpecificAnalysis && branch != mainBranch && ev.baselined[branch] {
			seen[branch] = true
		}
	}
	if projectType != ncdTypeSpecificAnalysis {
		return
	}
	for _, branch := range known {
		if _, own := def.perBranch[branch]; !own && branch != mainBranch && ev.baselined[branch] {
			seen[branch] = true
		}
	}
}

// specificAnalysisProjectBranches reads the branch names of every project from
// the getBranches extract, short-lived branches excluded (they are never
// migrated as long-lived branches with their own new code definition).
func specificAnalysisProjectBranches(exportDir string, mapping structure.ExtractMapping) map[specificAnalysisProject][]string {
	out := make(map[specificAnalysisProject][]string)
	for item := range structure.ExtractItems(exportDir, mapping, "getBranches") {
		name := common.ExtractField(item.Data, "name")
		if name == "" || strings.EqualFold(common.ExtractField(item.Data, "type"), "SHORT") {
			continue
		}
		pk := specificAnalysisProject{item.ServerURL, common.ExtractField(item.Data, "projectKey")}
		out[pk] = append(out[pk], name)
	}
	return out
}

// specificAnalysisFailures turns the affected projects into route-only
// Near Full Migration failures (empty Operation): the |specificAnalysis: note
// carries the branch names, exactly like #565's |noData: note.
func specificAnalysisFailures(affected map[string][]string) []projectFailure {
	keys := make([]string, 0, len(affected))
	for key := range affected {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]projectFailure, 0, len(keys))
	for _, key := range keys {
		out = append(out, projectFailure{CloudProjectKey: key, Bucket: projectBucketNearPerfect})
	}
	return out
}

// attachSpecificAnalysis appends a "|specificAnalysis:branchA,branchB" marker
// to each affected project's Detail field (#696).
func attachSpecificAnalysis(projects []EntityItem, affected map[string][]string) {
	attachBranchMarker(projects, affected, "specificAnalysis")
}

// renderSpecificAnalysisLine turns a |specificAnalysis:branchA,branchB marker
// payload into the operator-facing line for #696. Empty payload yields "".
func renderSpecificAnalysisLine(payload string) string {
	var branches []string
	for _, b := range strings.Split(payload, ",") {
		if b = strings.TrimSpace(b); b != "" {
			branches = append(branches, inlineBoldStart+b+inlineBoldEnd)
		}
	}
	if len(branches) == 0 {
		return ""
	}
	noun, pronoun := "branch", "its"
	if len(branches) > 1 {
		noun, pronoun = "branches", "their"
	}
	return fmt.Sprintf(
		"New code based on a specific analysis (analysis id) is not supported on SonarQube Cloud, for %s %s. "+
			"Two analyses are migrated instead (the start of the new code and the latest one) to approximate %s new code.",
		noun, strings.Join(branches, ", "), pronoun)
}

// collectSpecificAnalysisLimitation returns the limitation bullet naming the
// affected projects and branches, or nil when there are none (#696).
func collectSpecificAnalysisLimitation(affected map[string][]string) []string {
	if len(affected) == 0 {
		return nil
	}
	keys := make([]string, 0, len(affected))
	for key := range affected {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	shown := keys
	if len(shown) > maxListedSpecificAnalysisProjects {
		shown = shown[:maxListedSpecificAnalysisProjects]
	}
	parts := make([]string, 0, len(shown))
	for _, key := range shown {
		parts = append(parts, fmt.Sprintf("%s (%s)", key, strings.Join(affected[key], ", ")))
	}
	list := strings.Join(parts, "; ")
	if rest := len(keys) - len(shown); rest > 0 {
		list += fmt.Sprintf("; and %d more project(s)", rest)
	}
	return []string{fmt.Sprintf(
		"SonarQube Cloud does not support new code defined by a specific analysis (analysis id); "+
			"these projects are migrated as near full migration, with two analyses pushed per branch to approximate it. Affected projects (branches): %s.",
		list)}
}
