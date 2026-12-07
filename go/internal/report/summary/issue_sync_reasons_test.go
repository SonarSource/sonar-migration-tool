// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package summary

import (
	"strings"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// collectSyncStats reads the by_* reason fields from a syncIssueMetadata
// record, and encodeSyncStats carries them as the ir= segment.
func TestCollectSyncStatsReadsIssueReasons(t *testing.T) {
	dir := t.TempDir()
	writeTaskJSONL(t, dir, "syncIssueMetadata", []map[string]any{
		{
			"cloud_project_key": "proj1", "synced": 6, "actionable": 6,
			"by_status_false_positive": 2, "by_status_accepted": 1, "by_status_wont_fix": 1,
			"by_manual_severity": 1, "by_tag": 1, "by_comment": 3,
		},
		// A record from before the breakdown existed: no ir= segment.
		{"cloud_project_key": "proj2", "synced": 4, "actionable": 5},
	})
	stats := collectSyncStats(common.NewDataStore(dir))

	if got, want := encodeSyncStats(stats["proj1"]), "i=6/6,ir=2/1/1/1/1/3"; got != want {
		t.Errorf("proj1 encodeSyncStats = %q, want %q", got, want)
	}
	if got, want := encodeSyncStats(stats["proj2"]), "i=4/5"; got != want {
		t.Errorf("proj2 encodeSyncStats = %q, want %q", got, want)
	}
}

func TestRenderSyncStatsLineIssueReasons(t *testing.T) {
	cases := []struct {
		name, payload, want, absent string
	}{
		{
			name:    "non-zero reasons listed in order, zeros dropped",
			payload: "i=6/6,ir=2/1/0/0/0/3",
			want:    "100% of issues with manual changes synced (6/6); by reason: 2 false positive, 1 accepted, 3 with comments (an issue counts under every reason it matches)",
		},
		{
			name:    "hotspot segment still follows",
			payload: "i=1/2,ir=1/0/0/0/0/0,h=3/3",
			want:    "by reason: 1 false positive (an issue counts under every reason it matches); 100% of hotspots",
		},
		{
			name:    "malformed ir= renders nothing for that segment",
			payload: "i=1/1,ir=1/x/0/0/0/0",
			want:    "100% of issues with manual changes synced (1/1)",
			absent:  "by reason",
		},
		{
			name:    "wrong field count renders nothing for that segment",
			payload: "i=1/1,ir=1/0",
			want:    "100% of issues with manual changes synced (1/1)",
			absent:  "by reason",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := renderSyncStatsLine(tc.payload)
			if !strings.Contains(got, tc.want) {
				t.Errorf("renderSyncStatsLine(%q) = %q, want it to contain %q", tc.payload, got, tc.want)
			}
			if tc.absent != "" && strings.Contains(got, tc.absent) {
				t.Errorf("renderSyncStatsLine(%q) = %q, must not contain %q", tc.payload, got, tc.absent)
			}
		})
	}
}

// The predictive report renders the issue line too, now that predict
// synthesizes syncIssueMetadata.
func TestSuccessDetailsPredictiveIssueSyncLine(t *testing.T) {
	item := EntityItem{Detail: "acme_proj|syncStats:i=6/6,ir=2/1/1/1/1/3"}
	got := successDetails(item, true, false, false)
	for _, want := range []string{
		"100% of issues with manual changes synced (6/6)",
		"2 false positive, 1 accepted, 1 won't fix, 1 with manual severity, 1 with custom tags, 3 with comments",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("predictive successDetails missing %q in:\n%s", want, got)
		}
	}
}
