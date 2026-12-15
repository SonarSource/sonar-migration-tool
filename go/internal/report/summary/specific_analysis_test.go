// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package summary

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestRenderSpecificAnalysisLine(t *testing.T) {
	if got := renderSpecificAnalysisLine(""); got != "" {
		t.Errorf("empty payload: got %q", got)
	}
	one := renderSpecificAnalysisLine("develop")
	if !strings.Contains(one, "branch "+inlineBoldStart+"develop"+inlineBoldEnd) || !strings.Contains(one, "approximate its new code") {
		t.Errorf("single branch line: %q", one)
	}
	many := renderSpecificAnalysisLine("x, y")
	if !strings.Contains(many, "branches "+inlineBoldStart+"x"+inlineBoldEnd+", "+inlineBoldStart+"y"+inlineBoldEnd) || !strings.Contains(many, "their new code") {
		t.Errorf("multi branch line: %q", many)
	}
}

func TestSpecificAnalysisBranchNames(t *testing.T) {
	sa, days := "SPECIFIC_ANALYSIS", "NUMBER_OF_DAYS"
	cases := []struct {
		name  string
		def   projectNCD
		known []string
		ev    specificEvidence
		want  []string
	}{
		{"own record needs a baseline", projectNCD{perBranch: map[string]string{"b": sa, "a": sa, "c": days}}, nil,
			specificEvidence{baselined: map[string]bool{"a": true, "b": true, "c": true}}, []string{"a", "b"}},
		{"own record without baseline is a fallback, not listed", projectNCD{perBranch: map[string]string{"b": sa}}, nil,
			specificEvidence{}, []string{}},
		{"project level inherited by baselined branches", projectNCD{projectType: sa, perBranch: map[string]string{"dev": days}},
			[]string{"trunk", "dev", "rel"}, specificEvidence{marked: true, baselined: map[string]bool{"rel": true, "dev": true}}, []string{"rel", "trunk"}},
		{"project level without marker lists nothing for main", projectNCD{projectType: sa, perBranch: map[string]string{}}, []string{"trunk"},
			specificEvidence{}, []string{}},
		{"marker names main", projectNCD{projectType: sa, perBranch: map[string]string{}}, nil,
			specificEvidence{marked: true}, []string{"trunk"}},
		{"unmigrated branch excluded", projectNCD{projectType: sa, perBranch: map[string]string{}}, []string{"trunk", "rel"},
			specificEvidence{marked: true, baselined: map[string]bool{"rel": true}, excluded: map[string]bool{"rel": true}}, []string{"trunk"}},
		{"other types", projectNCD{projectType: "PREVIOUS_VERSION", perBranch: map[string]string{"x": "REFERENCE_BRANCH"}}, []string{"main"},
			specificEvidence{baselined: map[string]bool{"x": true}}, []string{}},
	}
	for _, tc := range cases {
		got := specificAnalysisBranchNames(&tc.def, tc.known, "trunk", tc.ev)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func specificAnalysisFixture(t *testing.T, withBaseline bool) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run-sa")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	extractDir := filepath.Join(dir, "2026-08-20-0001")
	writeExtractMeta(t, extractDir, "https://sq.example.com")
	writeTaskJSONL(t, extractDir, "getNewCodePeriods", []map[string]any{
		{"projectKey": "projA", "branchKey": "main", "type": "NUMBER_OF_DAYS", "value": "30"},
		{"projectKey": "projA", "branchKey": "rel", "type": "SPECIFIC_ANALYSIS", "value": "uuid-1"},
		{"projectKey": "projB", "branchKey": "main", "type": "NUMBER_OF_DAYS", "value": "30"},
	})
	if withBaseline {
		writeTaskJSONL(t, extractDir, "getNewCodeBaselines", []map[string]any{
			{"projectKey": "projA", "branch": "rel", "ncdType": "SPECIFIC_ANALYSIS", "analysisKey": "uuid-1"},
		})
	}
	writeTaskJSONL(t, runDir, "createProjects", []map[string]any{
		{"key": "projA", "server_url": "https://sq.example.com", "main_branch": "main", "name": "Project A", "sonarcloud_org_key": "org1", "cloud_project_key": "org1_projA"},
		{"key": "projB", "server_url": "https://sq.example.com", "main_branch": "main", "name": "Project B", "sonarcloud_org_key": "org1", "cloud_project_key": "org1_projB"},
	})
	// The migrate task writes one override record per non-inherited branch.
	writeTaskJSONL(t, runDir, "setNewCodePeriods", []map[string]any{
		{"cloud_project_key": "org1_projA", "ncd_branch_override": true, "branch": "rel", "source_ncd_type": "SPECIFIC_ANALYSIS"},
	})
	return dir, runDir
}

func projectsSection(t *testing.T, dir, runDir string) (*MigrationSummary, *Section) {
	t.Helper()
	summary, err := CollectSummary(runDir, dir)
	if err != nil {
		t.Fatalf("CollectSummary: %v", err)
	}
	for i := range summary.Sections {
		if summary.Sections[i].Name == "Projects" {
			return summary, &summary.Sections[i]
		}
	}
	t.Fatal("no Projects section")
	return nil, nil
}

// A non-main branch with its own specific analysis whose baseline migrated is
// Near Full (not Partial) and not counted as a dropped branch-level override.
func TestCollectSummarySpecificAnalysisNearFull(t *testing.T) {
	dir, runDir := specificAnalysisFixture(t, true)
	summary, projects := projectsSection(t, dir, runDir)
	if len(projects.Partial) != 0 {
		t.Fatalf("branch override with a baseline must not be Partial: %+v", projects.Partial)
	}
	if len(projects.NearPerfect) != 1 || !strings.HasPrefix(projects.NearPerfect[0].Detail, "org1_projA") ||
		!strings.Contains(projects.NearPerfect[0].Detail, "|specificAnalysis:rel") {
		t.Fatalf("projA must be Near Full with the marker, got NearPerfect=%+v", projects.NearPerfect)
	}
	if len(projects.Succeeded) != 1 || strings.Contains(projects.Succeeded[0].Detail, "specificAnalysis") {
		t.Errorf("projB must stay Succeeded without the marker, got %+v", projects.Succeeded)
	}
	found := false
	for _, l := range summary.Limitations {
		if strings.Contains(l, "branch-level new code definition") {
			t.Errorf("approximated branch counted as dropped: %q", l)
		}
		if strings.Contains(l, "specific analysis") && strings.Contains(l, "org1_projA (rel)") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected specific-analysis limitation naming org1_projA (rel), got %v", summary.Limitations)
	}
}

// Without a baseline there are not two analyses: the branch override is a real
// override (Partial), and nothing claims two analyses.
func TestCollectSummarySpecificAnalysisMissingBaseline(t *testing.T) {
	dir, runDir := specificAnalysisFixture(t, false)
	summary, projects := projectsSection(t, dir, runDir)
	if len(projects.NearPerfect) != 0 {
		t.Fatalf("no baseline: no Near Full expected, got %+v", projects.NearPerfect)
	}
	if len(projects.Partial) != 1 {
		t.Fatalf("no baseline: projA must be Partial, got %+v", projects.Partial)
	}
	for _, l := range summary.Limitations {
		if strings.Contains(l, "two analyses") {
			t.Errorf("unexpected two-analyses claim: %q", l)
		}
	}
}

// A project-level specific analysis is Near Full only with the migrate marker;
// an ncd_fallback project is counted once, as an org-default fallback.
func TestCollectNCDLimitationsSpecificAnalysisNotDoubleCounted(t *testing.T) {
	dir := t.TempDir()
	runDir := filepath.Join(dir, "run-sa2")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	extractDir := filepath.Join(dir, "2026-08-20-0001")
	writeExtractMeta(t, extractDir, "https://sq.example.com")
	writeTaskJSONL(t, extractDir, "getNewCodePeriods", []map[string]any{
		{"projectKey": "ok", "branchKey": "main", "type": "SPECIFIC_ANALYSIS", "value": "u1"},
		{"projectKey": "gone", "branchKey": "main", "type": "SPECIFIC_ANALYSIS", "value": "u2"},
	})
	writeTaskJSONL(t, runDir, "createProjects", []map[string]any{
		{"key": "ok", "server_url": "https://sq.example.com", "main_branch": "main", "cloud_project_key": "org_ok"},
		{"key": "gone", "server_url": "https://sq.example.com", "main_branch": "main", "cloud_project_key": "org_gone"},
	})
	writeTaskJSONL(t, runDir, "setNewCodePeriods", []map[string]any{
		{"cloud_project_key": "org_ok", "branchKey": "main", "source_ncd_type": "SPECIFIC_ANALYSIS", "ncd_specific_analysis": true},
		{"cloud_project_key": "org_gone", "branchKey": "main", "source_ncd_type": "SPECIFIC_ANALYSIS", "ncd_fallback": true},
	})
	summary, projects := projectsSection(t, dir, runDir)
	var fallback, twoScans string
	for _, l := range summary.Limitations {
		if strings.Contains(l, "organization default") {
			fallback = l
		}
		if strings.Contains(l, "two analyses") {
			twoScans = l
		}
	}
	if !strings.Contains(fallback, "1 project(s)") {
		t.Errorf("only the fallback project counts as org default, got %q", fallback)
	}
	if !strings.Contains(twoScans, "org_ok (main)") || strings.Contains(twoScans, "org_gone") {
		t.Errorf("two-analyses bullet must list org_ok only, got %q", twoScans)
	}
	if len(projects.NearPerfect) != 1 || len(projects.Partial) != 1 {
		t.Errorf("want 1 NearPerfect (ok) and 1 Partial (gone), got %+v / %+v", projects.NearPerfect, projects.Partial)
	}
}

func TestToPredictiveTenseSpecificAnalysis(t *testing.T) {
	line := renderSpecificAnalysisLine("rel")
	got := toPredictiveTense(line, true)
	if !strings.Contains(got, "Two analyses will be migrated instead") || strings.Contains(got, "are migrated") {
		t.Errorf("details line not in future tense: %q", got)
	}
	bullet := collectSpecificAnalysisLimitation(map[string][]string{"p": {"main"}})[0]
	got = toPredictiveTense(bullet, true)
	if !strings.Contains(got, "will be migrated as near full migration") {
		t.Errorf("limitation not in future tense: %q", got)
	}
	if toPredictiveTense(bullet, false) != bullet {
		t.Error("actual report must be unchanged")
	}
}

func TestCollectSpecificAnalysisLimitationCapsListing(t *testing.T) {
	if got := collectSpecificAnalysisLimitation(nil); got != nil {
		t.Errorf("nothing affected: got %v", got)
	}
	affected := map[string][]string{}
	for _, k := range []string{"a", "b", "c", "d", "e", "f", "g", "h", "i", "j", "k", "l"} {
		affected[k] = []string{"main"}
	}
	got := collectSpecificAnalysisLimitation(affected)
	if len(got) != 1 || !strings.Contains(got[0], "and 2 more project(s)") {
		t.Errorf("listing should be capped at 10, got %v", got)
	}
}
