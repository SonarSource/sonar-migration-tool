// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// IssueSyncTally (the predictive report) must count exactly what the real
// sync counts from the same extract: the same source total, the same
// actionable set and the same per-reason breakdown — and serialise them
// into the same record shape.
func TestIssueSyncTallyMatchesRealSyncFilter(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	e := newTestExecutor(srv, srv, dir)

	writeJSONL(filepath.Join(dir, "extract-01", "getRuleDetails"), []map[string]any{
		{"key": "java:S1", "sysTags": []string{"cwe"}, "serverUrl": testServerURL},
	})
	issue := func(key string, extra map[string]any) map[string]any {
		m := map[string]any{"key": key, "rule": "java:S1", "projectKey": "app", "branch": "main",
			"component": "app:src/A.java", "line": 3, "serverUrl": testServerURL}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	writeJSONL(filepath.Join(dir, "extract-01", "getProjectIssuesFull"), []map[string]any{
		issue("open", map[string]any{"status": "OPEN", "issueStatus": "OPEN"}),
		issue("default-tag", map[string]any{"status": "OPEN", "issueStatus": "OPEN", "tags": []string{"cwe"}}),
		issue("fixed", map[string]any{"status": "CLOSED", "resolution": "FIXED", "issueStatus": "FIXED"}),
		issue("fp", map[string]any{"status": "RESOLVED", "resolution": "FALSE-POSITIVE", "issueStatus": "FALSE_POSITIVE",
			"comments": []map[string]any{{"login": "alice", "markdown": "nope"}}}),
		issue("accepted", map[string]any{"status": "RESOLVED", "resolution": "WONTFIX", "issueStatus": "ACCEPTED"}),
		issue("tagged", map[string]any{"status": "OPEN", "issueStatus": "OPEN", "tags": []string{"cwe", "team"}}),
	})

	// Real-sync side: the exact filter syncProjectIssues applies.
	defaults := loadRuleTagDefaults(e)
	source := loadMatchableIssues(e, testServerURL, "app", defaults)
	var actionable []matchableIssue
	for _, s := range source {
		if hasManualChanges(s) {
			actionable = append(actionable, s)
		}
	}
	realStats := projectSyncStats{
		Actionable:  int64(len(actionable)),
		A:           int64(len(actionable)),
		SourceTotal: int64(len(source)),
		Reasons:     classifyActionableReasons(actionable),
	}

	// Predictive side.
	tally := NewIssueSyncTally(structure.ExtractItems(dir, e.Mapping, "getRuleDetails"))
	for item := range structure.ExtractItems(dir, e.Mapping, "getProjectIssuesFull") {
		tally.Add("cloud-app", item)
	}
	records := tally.Records()
	if len(records) != 1 {
		t.Fatalf("want 1 record, got %d", len(records))
	}

	var got, want map[string]any
	if err := json.Unmarshal(records[0], &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(issueSyncRecord("cloud-app", realStats), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("tally record differs from real-sync record:\n got  %v\n want %v", got, want)
	}
	// Spot-check the numbers so the test also pins behaviour.
	if got["source_total"] != float64(5) || got["actionable"] != float64(3) ||
		got["by_status_false_positive"] != float64(1) || got["by_status_accepted"] != float64(1) ||
		got["by_tag"] != float64(1) || got["by_comment"] != float64(1) {
		t.Errorf("unexpected counts: %v", got)
	}
}

// Projects with no eligible issue produce no record.
func TestIssueSyncTallyOmitsProjectsWithoutEligibleIssues(t *testing.T) {
	tally := NewIssueSyncTally(func(func(structure.ExtractItem) bool) {})
	tally.Add("p", structure.ExtractItem{ServerURL: testServerURL,
		Data: json.RawMessage(`{"key":"k","rule":"java:S1","status":"OPEN"}`)})
	if got := tally.Records(); len(got) != 0 {
		t.Errorf("want no records, got %s", got)
	}
}
