// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fastSyncCloud is a Cloud mock that records every issues/search query and
// every set_tags call, so a test can say what the hotspot sync looked up and
// wrote (#699).
type fastSyncCloud struct {
	mu       sync.Mutex
	searches []string
	setTags  int
}

func newFastSyncCloud(t *testing.T) (*httptest.Server, *fastSyncCloud) {
	t.Helper()
	rec := &fastSyncCloud{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/issues/search", func(w http.ResponseWriter, r *http.Request) {
		rec.mu.Lock()
		rec.searches = append(rec.searches, r.URL.RawQuery)
		rec.mu.Unlock()
		if r.URL.Query().Get("rules") == "" { // the project-wide indexing probe
			json.NewEncoder(w).Encode(map[string]any{
				"issues": []map[string]any{}, "paging": map[string]any{"pageIndex": 1, "pageSize": 1, "total": 1},
			})
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"issues": []map[string]any{{
				"key": "cloud-hs", "rule": "java:S2092", "component": "cloud-proj:src/Main.java", "line": 7,
				"tags": []string{"secret"}, "transitions": []string{"accept", "confirm"},
			}},
			"paging": map[string]any{"pageIndex": 1, "pageSize": 500, "total": 1},
		})
	})
	mux.HandleFunc("POST /api/issues/set_tags", func(w http.ResponseWriter, _ *http.Request) {
		rec.mu.Lock()
		rec.setTags++
		rec.mu.Unlock()
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { json.NewEncoder(w).Encode(map[string]any{}) })
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, rec
}

func hotspotRecord(key, rule, status string, comments ...map[string]any) map[string]any {
	rec := map[string]any{
		"key": key, "ruleKey": rule, "component": "proj1:src/Main.java", "project": "proj1",
		"line": 7, "branch": "main", "status": status, "serverUrl": testServerURL,
	}
	if status == "REVIEWED" {
		rec["resolution"] = "SAFE"
	}
	if len(comments) > 0 {
		rec["comment"] = comments
	}
	return rec
}

func runHotspotSync(t *testing.T, fastSync bool, hotspots []map[string]any) (*fastSyncCloud, syncHotspotResult) {
	t.Helper()
	dir := t.TempDir()
	writeHotspotExtract(t, dir, hotspots)
	cloudSrv, rec := newFastSyncCloud(t)
	apiSrv := newMockAPIServer()
	t.Cleanup(apiSrv.Close)
	e := newTestExecutor(cloudSrv, apiSrv, dir)
	e.FastSync = fastSync
	res := syncProjectHotspots(context.Background(), e, syncHotspotInput{
		CloudKey: "cloud-proj", OrgKey: "cloud-org", ServerURL: testServerURL, ServerKey: "proj1",
	})
	if res.Error != "" {
		t.Fatalf("unexpected error: %s", res.Error)
	}
	return rec, res
}

// fetchedRules is every issues/search query the sync made, as one string.
func (r *fastSyncCloud) fetchedRules() string {
	var b strings.Builder
	for _, q := range r.searches {
		b.WriteString(q + "\n")
	}
	return b.String()
}

var userComment = map[string]any{"login": "alice", "markdown": "ok"}

// A comment SonarQube wrote itself has no login (#527): it must not select a
// TO_REVIEW hotspot.
var technicalComment = map[string]any{"login": "", "markdown": "status changed automatically"}

// TestNothingIsSelectedWhenEveryHotspotIsToReview: the common case (#699). A
// project whose hotspots are all untouched TO_REVIEW ones costs no Cloud call
// at all — no indexing wait, no bulk issue fetch, no write — in either mode.
func TestNothingIsSelectedWhenEveryHotspotIsToReview(t *testing.T) {
	for _, fastSync := range []bool{false, true} {
		rec, res := runHotspotSync(t, fastSync, []map[string]any{
			hotspotRecord("hs-1", "java:S2092", "TO_REVIEW"),
			hotspotRecord("hs-2", "java:S4423", "TO_REVIEW", technicalComment),
		})
		if len(rec.searches) != 0 || rec.setTags != 0 {
			t.Errorf("fast_sync=%v: want no Cloud lookup or write, got searches=%v setTags=%d", fastSync, rec.searches, rec.setTags)
		}
		if res.Stats.Actionable != 0 {
			t.Errorf("fast_sync=%v: actionable = %d, want 0", fastSync, res.Stats.Actionable)
		}
	}
}

// TestFastSyncOnSyncsOnlyHotspotsThatAreNotToReview: with fast sync on a
// TO_REVIEW hotspot is skipped even when a user commented on it.
func TestFastSyncOnSyncsOnlyHotspotsThatAreNotToReview(t *testing.T) {
	rec, res := runHotspotSync(t, true, []map[string]any{
		hotspotRecord("hs-reviewed", "java:S2092", "REVIEWED", userComment),
		hotspotRecord("hs-untouched", "java:S9999", "TO_REVIEW"),
		hotspotRecord("hs-commented", "java:S8888", "TO_REVIEW", userComment),
	})
	fetched := rec.fetchedRules()
	if !strings.Contains(fetched, "S2092") {
		t.Errorf("the reviewed hotspot must be looked up: %s", fetched)
	}
	if strings.Contains(fetched, "S9999") || strings.Contains(fetched, "S8888") {
		t.Errorf("TO_REVIEW hotspots, commented or not, must not be looked up with fast sync on: %s", fetched)
	}
	if res.Stats.Actionable != 1 {
		t.Errorf("actionable = %d, want 1 (only the reviewed hotspot)", res.Stats.Actionable)
	}
}

// TestFastSyncOffAlsoSyncsToReviewHotspotsWithAUserComment: with fast sync off
// a TO_REVIEW hotspot is selected when a user commented on it, but not when
// it only has an automatic comment or none.
func TestFastSyncOffAlsoSyncsToReviewHotspotsWithAUserComment(t *testing.T) {
	rec, res := runHotspotSync(t, false, []map[string]any{
		hotspotRecord("hs-reviewed", "java:S2092", "REVIEWED"),
		hotspotRecord("hs-commented", "java:S8888", "TO_REVIEW", userComment),
		hotspotRecord("hs-technical", "java:S7777", "TO_REVIEW", technicalComment),
		hotspotRecord("hs-untouched", "java:S9999", "TO_REVIEW"),
	})
	fetched := rec.fetchedRules()
	if !strings.Contains(fetched, "S2092") || !strings.Contains(fetched, "S8888") {
		t.Errorf("the reviewed and the user-commented hotspots must be looked up: %s", fetched)
	}
	if strings.Contains(fetched, "S7777") || strings.Contains(fetched, "S9999") {
		t.Errorf("a TO_REVIEW hotspot with no user comment must not be looked up: %s", fetched)
	}
	if res.Stats.Actionable != 2 {
		t.Errorf("actionable = %d, want 2", res.Stats.Actionable)
	}
}

// TestFastSyncStillVisitsAnAcknowledgedHotspotWithoutAComment: reaching
// ACKNOWLEDGED is itself a user action, and it is not TO_REVIEW, so both modes
// keep looking such a hotspot up and tagging it.
func TestFastSyncStillVisitsAnAcknowledgedHotspotWithoutAComment(t *testing.T) {
	for _, fastSync := range []bool{false, true} {
		ack := hotspotRecord("hs-ack", "java:S2092", "REVIEWED")
		ack["resolution"] = "ACKNOWLEDGED"
		rec, res := runHotspotSync(t, fastSync, []map[string]any{
			ack,
			hotspotRecord("hs-untouched", "java:S9999", "TO_REVIEW"),
		})
		fetched := rec.fetchedRules()
		if !strings.Contains(fetched, "S2092") || strings.Contains(fetched, "S9999") {
			t.Errorf("fast_sync=%v: only the acknowledged hotspot's rule must be looked up: %s", fastSync, fetched)
		}
		if rec.setTags != 1 {
			t.Errorf("fast_sync=%v: the acknowledged hotspot must be tagged, set_tags calls = %d, want 1", fastSync, rec.setTags)
		}
		if res.Stats.Actionable != 1 || res.Stats.AckDemoted != 1 {
			t.Errorf("fast_sync=%v: stats = %+v, want 1 actionable and 1 acknowledged", fastSync, res.Stats)
		}
	}
}
