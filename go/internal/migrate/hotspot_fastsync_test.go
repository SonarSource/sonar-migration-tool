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

// TestFastSyncVisitsNothingWhenEveryHotspotIsUntriaged: the common case (#699).
// A project whose hotspots are all TO_REVIEW with no user comment costs no Cloud
// call at all under fast sync: no indexing wait, no bulk issue fetch, no write.
func TestFastSyncVisitsNothingWhenEveryHotspotIsUntriaged(t *testing.T) {
	rec, res := runHotspotSync(t, true, []map[string]any{
		hotspotRecord("hs-1", "java:S2092", "TO_REVIEW"),
		hotspotRecord("hs-2", "java:S4423", "TO_REVIEW"),
	})
	if len(rec.searches) != 0 || rec.setTags != 0 {
		t.Errorf("want no Cloud lookup or write, got searches=%v setTags=%d", rec.searches, rec.setTags)
	}
	if res.Stats.Actionable != 0 {
		t.Errorf("actionable = %d, want 0", res.Stats.Actionable)
	}
}

// TestFastSyncLooksUpOnlyTheTriagedHotspots: with a mix, only the triaged
// hotspot's rule is fetched from Cloud and only it is written to.
func TestFastSyncLooksUpOnlyTheTriagedHotspots(t *testing.T) {
	rec, res := runHotspotSync(t, true, []map[string]any{
		hotspotRecord("hs-triaged", "java:S2092", "REVIEWED", map[string]any{"login": "alice", "markdown": "ok"}),
		hotspotRecord("hs-untouched", "java:S9999", "TO_REVIEW"),
		hotspotRecord("hs-commented", "java:S8888", "TO_REVIEW", map[string]any{"login": "bob", "markdown": "look"}),
	})
	var fetched strings.Builder
	for _, q := range rec.searches {
		fetched.WriteString(q + "\n")
	}
	if strings.Contains(fetched.String(), "S9999") {
		t.Errorf("an untriaged hotspot's rule must not be fetched from Cloud: %s", fetched.String())
	}
	if !strings.Contains(fetched.String(), "S2092") || !strings.Contains(fetched.String(), "S8888") {
		t.Errorf("the reviewed hotspot and the commented one must be looked up: %s", fetched.String())
	}
	if res.Stats.Actionable != 2 {
		t.Errorf("actionable = %d, want 2 (reviewed + commented)", res.Stats.Actionable)
	}
}

// TestWithoutFastSyncEveryHotspotIsStillVisited: fast sync is opt-in. Off, an
// untriaged hotspot is still looked up and tagged sqs-hotspot (#423).
func TestWithoutFastSyncEveryHotspotIsStillVisited(t *testing.T) {
	rec, _ := runHotspotSync(t, false, []map[string]any{
		hotspotRecord("hs-untouched", "java:S2092", "TO_REVIEW"),
	})
	if len(rec.searches) == 0 {
		t.Error("without fast sync the untriaged hotspot's rule must still be looked up on Cloud")
	}
	if rec.setTags != 1 {
		t.Errorf("without fast sync the untriaged hotspot must be tagged, set_tags calls = %d, want 1", rec.setTags)
	}
}

// TestFastSyncStillVisitsAnAcknowledgedHotspotWithoutAComment: reaching
// ACKNOWLEDGED is itself a user action, so such a hotspot is never "zero
// changes" even with no comment. Fast sync must keep looking it up and tagging
// it, while still dropping the untriaged one next to it.
func TestFastSyncStillVisitsAnAcknowledgedHotspotWithoutAComment(t *testing.T) {
	ack := hotspotRecord("hs-ack", "java:S2092", "REVIEWED")
	ack["resolution"] = "ACKNOWLEDGED"
	rec, res := runHotspotSync(t, true, []map[string]any{
		ack,
		hotspotRecord("hs-untouched", "java:S9999", "TO_REVIEW"),
	})
	var fetched strings.Builder
	for _, q := range rec.searches {
		fetched.WriteString(q + "\n")
	}
	if !strings.Contains(fetched.String(), "S2092") {
		t.Errorf("the acknowledged hotspot's rule must be looked up on Cloud: %s", fetched.String())
	}
	if strings.Contains(fetched.String(), "S9999") {
		t.Errorf("the untriaged hotspot's rule must not be: %s", fetched.String())
	}
	if rec.setTags != 1 {
		t.Errorf("the acknowledged hotspot must be tagged, set_tags calls = %d, want 1", rec.setTags)
	}
	if res.Stats.Actionable != 1 || res.Stats.AckDemoted != 1 {
		t.Errorf("stats = %+v, want 1 actionable and 1 acknowledged", res.Stats)
	}
}

// TestUntriagedNote: the project log line must say what really happens to the
// untriaged hotspots, which differs with fast sync.
func TestUntriagedNote(t *testing.T) {
	if got := untriagedNote(&Executor{FastSync: true}, 3); !strings.Contains(got, "skipped") || strings.Contains(got, "tagged") {
		t.Errorf("with fast sync: %q, want them reported as skipped, not tagged", got)
	}
	if got := untriagedNote(&Executor{}, 3); !strings.Contains(got, "tagged sqs-hotspot") {
		t.Errorf("without fast sync: %q, want them reported as tagged", got)
	}
}
