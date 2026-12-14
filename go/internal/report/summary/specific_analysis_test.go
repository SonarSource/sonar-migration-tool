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
	cases := []struct {
		name  string
		def   projectNCD
		known []string
		want  []string
	}{
		{"own record", projectNCD{perBranch: map[string]string{"b": "SPECIFIC_ANALYSIS", "a": "SPECIFIC_ANALYSIS", "c": "NUMBER_OF_DAYS"}}, nil, []string{"a", "b"}},
		{"project level inherited by unrecorded branches", projectNCD{projectType: "SPECIFIC_ANALYSIS", perBranch: map[string]string{"dev": "NUMBER_OF_DAYS"}}, []string{"main", "dev", "rel"}, []string{"main", "rel"}},
		{"project level, no known branch falls back to main", projectNCD{projectType: "SPECIFIC_ANALYSIS", perBranch: map[string]string{}}, nil, []string{"trunk"}},
		{"other types", projectNCD{projectType: "PREVIOUS_VERSION", perBranch: map[string]string{"x": "REFERENCE_BRANCH"}}, []string{"main"}, []string{}},
	}
	for _, tc := range cases {
		got := specificAnalysisBranchNames(&tc.def, tc.known, "trunk")
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: got %v want %v", tc.name, got, tc.want)
		}
	}
}

func TestCollectSummarySpecificAnalysisNearFull(t *testing.T) {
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
	writeTaskJSONL(t, runDir, "createProjects", []map[string]any{
		{"key": "projA", "server_url": "https://sq.example.com", "main_branch": "main", "name": "Project A", "sonarcloud_org_key": "org1", "cloud_project_key": "org1_projA"},
		{"key": "projB", "server_url": "https://sq.example.com", "main_branch": "main", "name": "Project B", "sonarcloud_org_key": "org1", "cloud_project_key": "org1_projB"},
	})

	summary, err := CollectSummary(runDir, dir)
	if err != nil {
		t.Fatalf("CollectSummary: %v", err)
	}
	var projects *Section
	for i := range summary.Sections {
		if summary.Sections[i].Name == "Projects" {
			projects = &summary.Sections[i]
		}
	}
	if projects == nil {
		t.Fatal("no Projects section")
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
		if strings.Contains(l, "specific analysis") && strings.Contains(l, "org1_projA (rel)") {
			found = true
		}
	}
	if !found {
		t.Errorf("expected specific-analysis limitation naming org1_projA (rel), got %v", summary.Limitations)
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
