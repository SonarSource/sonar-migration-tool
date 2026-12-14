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
// analysis (an analysis id) has no equivalent on SonarQube Cloud. The
// migration approximates it by pushing two analyses, so the project is not a
// full migration: it is reported as Near Full Migration and the affected
// branches are listed in the project's Details column and in the limitations.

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

// collectSpecificAnalysisBranches returns, per cloud project key, the sorted
// branches whose effective new code definition on the source is a specific
// analysis. A branch with no record of its own inherits the project-level
// definition. Derived only from the getNewCodePeriods / getBranches extracts
// and the createProjects rows, so the actual and predictive reports share it.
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
	store := common.NewDataStore(runDir)
	created, _ := store.ReadAll("createProjects")
	result := make(map[string][]string)
	for _, p := range created {
		cloudKey, names := specificAnalysisForProject(p, definitions, branchesByProject)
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
	branchesByProject map[specificAnalysisProject][]string) (string, []string) {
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
	return cloudKey, specificAnalysisBranchNames(def, branchesByProject[pk], mainBranch)
}

// specificAnalysisBranchNames lists, sorted, the branches of one project whose
// effective definition is a specific analysis. known are the project's
// branches from the getBranches extract; when the project-level definition
// applies and none are known, the main branch stands in for them.
func specificAnalysisBranchNames(def *projectNCD, known []string, mainBranch string) []string {
	seen := make(map[string]bool)
	for branch, ncdType := range def.perBranch {
		if ncdType == ncdTypeSpecificAnalysis {
			seen[branch] = true
		}
	}
	if def.projectType == ncdTypeSpecificAnalysis {
		if len(known) == 0 {
			known = []string{mainBranch}
		}
		for _, branch := range known {
			if _, own := def.perBranch[branch]; !own {
				seen[branch] = true
			}
		}
	}
	names := make([]string, 0, len(seen))
	for branch := range seen {
		names = append(names, branch)
	}
	sort.Strings(names)
	return names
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
