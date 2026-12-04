// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package predict

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// The predictive report forecasts the issue-metadata sync with the same
// eligibility rule real migrate applies (migrate.hasManualChanges), so the
// predicted count and per-reason breakdown match what the migration syncs.
func TestSynthesizeSyncIssueMetadataEligibility(t *testing.T) {
	exportDir := t.TempDir()

	writeFile(t, exportDir, "organizations.csv",
		"sonarqube_org_key,sonarcloud_org_key,server_url\n"+
			"default,target-org,"+testServerURL+"\n")
	writeFile(t, exportDir, "projects.csv",
		"name,key,server_url,sonarqube_org_key\n"+
			"App,com.example:app,"+testServerURL+",default\n")
	writeFile(t, exportDir, "gates.csv",
		"name,server_url,source_gate_key,is_default,sonarqube_org_key\n")

	extractDir := filepath.Join(exportDir, "2026-08-20-0001")
	writeFile(t, extractDir, "extract.json", `{"url":"`+testServerURL+`"}`)

	// java:S1 carries "cwe" as a rule default tag: an issue tagged only
	// "cwe" has no user tag and must not count as tagged.
	writeJSONL(t, filepath.Join(extractDir, "getRuleDetails", "rules.jsonl"),
		[]map[string]any{{"key": "java:S1", "tags": []string{}, "sysTags": []string{"cwe"}}})

	const proj = "com.example:app"
	writeJSONL(t, filepath.Join(extractDir, "getProjectIssuesFull", "issues.jsonl"),
		[]map[string]any{
			// Not eligible: untouched OPEN issue.
			{"key": "i1", "projectKey": proj, "rule": "java:S1", "status": "OPEN", "issueStatus": "OPEN"},
			// Not eligible: only the rule-default tag.
			{"key": "i2", "projectKey": proj, "rule": "java:S1", "status": "OPEN", "issueStatus": "OPEN", "tags": []string{"cwe"}},
			// Excluded entirely: FIXED and CLOSED have no Cloud counterpart.
			{"key": "i3", "projectKey": proj, "rule": "java:S1", "status": "CLOSED", "resolution": "FIXED", "issueStatus": "FIXED"},
			{"key": "i4", "projectKey": proj, "rule": "java:S1", "status": "CLOSED"},
			// Eligible: modern false positive, also commented.
			{"key": "i5", "projectKey": proj, "rule": "java:S1", "status": "RESOLVED", "resolution": "FALSE-POSITIVE", "issueStatus": "FALSE_POSITIVE",
				"comments": []map[string]any{{"login": "alice", "markdown": "not a bug"}}},
			// Eligible: legacy (pre-10.4) false positive — resolution only.
			{"key": "i6", "projectKey": proj, "rule": "java:S1", "status": "RESOLVED", "resolution": "FALSE-POSITIVE"},
			// Eligible: accepted (status=RESOLVED, resolution=WONTFIX, issueStatus=ACCEPTED).
			{"key": "i7", "projectKey": proj, "rule": "java:S1", "status": "RESOLVED", "resolution": "WONTFIX", "issueStatus": "ACCEPTED"},
			// Eligible: legacy won't fix.
			{"key": "i8", "projectKey": proj, "rule": "java:S1", "status": "RESOLVED", "resolution": "WONTFIX"},
			// Eligible: manual severity override.
			{"key": "i9", "projectKey": proj, "rule": "java:S1", "status": "OPEN", "issueStatus": "OPEN", "manualSeverity": true},
			// Eligible: user tag on top of the rule default.
			{"key": "i10", "projectKey": proj, "rule": "java:S1", "status": "OPEN", "issueStatus": "OPEN", "tags": []string{"cwe", "team-a"}},
			// Ignored: belongs to a project that is not being migrated.
			{"key": "i11", "projectKey": "other", "rule": "java:S1", "status": "RESOLVED", "resolution": "FALSE-POSITIVE"},
		})

	runDir, err := BuildPredictiveRun(exportDir)
	if err != nil {
		t.Fatalf("BuildPredictiveRun: %v", err)
	}
	rows, err := common.NewDataStore(runDir).ReadAll("syncIssueMetadata")
	if err != nil {
		t.Fatalf("read syncIssueMetadata: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 syncIssueMetadata record, got %d: %s", len(rows), rows)
	}

	var rec map[string]any
	if err := json.Unmarshal(rows[0], &rec); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := map[string]float64{
		"synced":                   6, // i5..i10, assumed to match 1:1
		"actionable":               6,
		"line_mismatch":            0,
		"not_found":                0,
		"source_total":             8, // i1, i2, i5..i10 (FIXED/CLOSED excluded)
		"by_status_false_positive": 2, // i5, i6
		"by_status_accepted":       1, // i7
		"by_status_wont_fix":       1, // i8
		"by_manual_severity":       1, // i9
		"by_tag":                   1, // i10
		"by_comment":               1, // i5
	}
	for field, w := range want {
		if got, _ := rec[field].(float64); got != w {
			t.Errorf("%s = %v, want %v", field, rec[field], w)
		}
	}
	if rec["cloud_project_key"] == "" || rec["cloud_project_key"] == nil {
		t.Errorf("record has no cloud_project_key: %v", rec)
	}
}

// A project whose issues are all untouched gets no record, so the report
// renders no issue-sync line for it.
func TestSynthesizeSyncIssueMetadataNoEligibleIssues(t *testing.T) {
	exportDir := t.TempDir()
	writeFile(t, exportDir, "organizations.csv",
		"sonarqube_org_key,sonarcloud_org_key,server_url\n"+
			"default,target-org,"+testServerURL+"\n")
	writeFile(t, exportDir, "projects.csv",
		"name,key,server_url,sonarqube_org_key\n"+
			"App,com.example:app,"+testServerURL+",default\n")
	extractDir := filepath.Join(exportDir, "2026-08-20-0001")
	writeFile(t, extractDir, "extract.json", `{"url":"`+testServerURL+`"}`)
	writeJSONL(t, filepath.Join(extractDir, "getProjectIssuesFull", "issues.jsonl"),
		[]map[string]any{{"key": "i1", "projectKey": "com.example:app", "rule": "java:S1", "status": "OPEN"}})

	runDir, err := BuildPredictiveRun(exportDir)
	if err != nil {
		t.Fatalf("BuildPredictiveRun: %v", err)
	}
	rows, _ := common.NewDataStore(runDir).ReadAll("syncIssueMetadata")
	if len(rows) != 0 {
		t.Fatalf("expected no syncIssueMetadata record, got %s", rows)
	}
}
