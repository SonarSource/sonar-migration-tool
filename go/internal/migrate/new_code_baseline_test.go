// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// --- #696: the baseline analysis of a "previous version" / specific-analysis
// new code definition --------------------------------------------------------

const (
	blDate1   = "2022-01-15T00:00:00Z"
	blDate2   = "2022-06-01T00:00:00Z"
	blDate3   = "2023-06-01T00:00:00Z"
	blLatest  = "2024-01-01T00:00:00Z"
	blBaseVer = "1.0"
	blLatVer  = "2.0"
)

// blRecord builds one getNewCodeBaselines extract record in the shape
// internal/extract writes.
func blRecord(branch, ncdType, date, version, latestVersion string) map[string]any {
	rec := histRecord(projMain, branch, date, version, "500")
	rec["ncdType"] = ncdType
	rec["latestProjectVersion"] = latestVersion
	if ncdType == ncdTypeSpecificAnalysis {
		rec["analysisKey"] = "AX-uuid-1"
	}
	return rec
}

// blWantSubmissions pins the CE uploads seen. The main branch makes no
// create-analysis handshake (see preCreateBranchAnalysis), so only uploads count.
func blWantSubmissions(t *testing.T, rec *histRecorder, want int) {
	t.Helper()
	if got := rec.count("/api/ce/submit"); got != want {
		t.Errorf("CE submissions = %d, want %d", got, want)
	}
}

func blSeed(e *Executor, records ...map[string]any) {
	writeJSONL(filepath.Join(e.ExportDir, extractRun, baselineExtractTask), records)
}

func TestStampBaselineVersion(t *testing.T) {
	tests := []struct {
		name, baseline, latest, want string
	}{
		{"differing versions are kept", "1.0", "2.0", "1.0"},
		{"equal versions get the suffix", "2.0", "2.0", "2.0" + baselineVersionSuffix},
		{"both empty gets a name, not a bare suffix", "", "", "ncp-baseline"},
		{"empty baseline against a real latest is kept", "", "2.0", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := stampBaselineVersion(tc.baseline, tc.latest); got != tc.want {
				t.Errorf("stampBaselineVersion(%q, %q) = %q, want %q", tc.baseline, tc.latest, got, tc.want)
			}
		})
	}
}

func blLoadTarget(t *testing.T) *histTarget {
	t.Helper()
	tgt := newHistTarget(t, 0)
	blSeed(tgt.e,
		blRecord(branchMain, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer),
		blRecord(branchDev, ncdTypeSpecificAnalysis, blDate2, blLatVer, blLatVer),
		blRecord("release", ncdTypeSpecificAnalysis, blDate2, blBaseVer, blLatVer),
		blRecord("bad-date", "PREVIOUS_VERSION", "not-a-date", blBaseVer, blLatVer),
	)
	return tgt
}

func TestLoadNewCodeBaseline(t *testing.T) {
	tgt := blLoadTarget(t)
	tests := []struct {
		name, branch, wantType, wantVersion, wantKey string
		wantFound                                    bool
	}{
		{"previous version keeps its version", branchMain, "PREVIOUS_VERSION", blBaseVer, "", true},
		{"specific analysis on the latest version is stamped", branchDev, ncdTypeSpecificAnalysis, blLatVer + baselineVersionSuffix, "AX-uuid-1", true},
		{"specific analysis on an older version is not stamped", "release", ncdTypeSpecificAnalysis, blBaseVer, "AX-uuid-1", true},
		{"an unparseable date counts as no baseline", "bad-date", "", "", "", false},
		{"another branch has none", "feature", "", "", "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			b, ok := loadNewCodeBaseline(tgt.e, testServerURL, projMain, tc.branch)
			if ok != tc.wantFound {
				t.Fatalf("found = %v, want %v", ok, tc.wantFound)
			}
			if !ok {
				return
			}
			if b.NCDType != tc.wantType || b.Snapshot.ProjectVersion != tc.wantVersion || b.AnalysisKey != tc.wantKey {
				t.Errorf("got type %q version %q key %q", b.NCDType, b.Snapshot.ProjectVersion, b.AnalysisKey)
			}
			if !b.Snapshot.Date.Equal(mustTime(t, blDate2)) || len(b.Snapshot.Measures) != 1 || !b.Snapshot.Uncounted {
				t.Errorf("unexpected snapshot %+v", b.Snapshot)
			}
		})
	}
}

func blHist(t *testing.T, dates ...string) []historySnapshot {
	t.Helper()
	out := make([]historySnapshot, len(dates))
	for i, d := range dates {
		out[i] = historySnapshot{Date: mustTime(t, d), ProjectVersion: "h" + d}
	}
	return out
}

// blSnapshotKeys renders snapshots as "version" or "version*" (uncounted).
func blSnapshotKeys(snaps []historySnapshot) []string {
	out := make([]string, len(snaps))
	for i, s := range snaps {
		out[i] = s.ProjectVersion
		if s.Uncounted {
			out[i] += "*"
		}
	}
	return out
}

func TestWithNewCodeBaseline(t *testing.T) {
	base := newCodeBaseline{Snapshot: historySnapshot{Date: mustTime(t, blDate2), ProjectVersion: "b", Uncounted: true}}
	h1, h3 := "h"+blDate1, "h"+blDate3
	tests := []struct {
		name    string
		history []string
		hasBase bool
		want    []string
	}{
		{"no baseline returns the history untouched", []string{blDate1, blDate3}, false, []string{h1, h3}},
		{"slotted in chronologically and stays uncounted", []string{blDate1, blDate3}, true, []string{h1, "b*", h3}},
		{"alone on a branch without history", nil, true, []string{"b*"}},
		{"same instant: replaces the point and takes over its count", []string{blDate1, blDate2, blDate3}, true, []string{h1, "b", h3}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := blHist(t, tc.history...)
			before := blSnapshotKeys(in)
			got := blSnapshotKeys(withNewCodeBaseline(in, base, tc.hasBase))
			if strings.Join(got, ",") != strings.Join(tc.want, ",") {
				t.Errorf("got %v, want %v", got, tc.want)
			}
			if strings.Join(blSnapshotKeys(in), ",") != strings.Join(before, ",") {
				t.Errorf("the input was modified: %v -> %v", before, blSnapshotKeys(in))
			}
		})
	}
}

// blBranch is a source branch whose regular import is stamped blLatest.
func blBranch() branchInfo {
	latest, _ := time.Parse(time.RFC3339, blLatest)
	return branchInfo{Name: branchMain, IsMain: true, LastAnalysisDate: latest}
}

// Without --migrate_history a baseline still goes out as exactly one backdated
// snapshot, ahead of the regular import, carrying the baseline's own version.
func TestMigrateBranchHistoryReplaysTheBaselineWithoutMigrateHistory(t *testing.T) {
	tgt := newHistTarget(t, 0)
	tgt.e.MigrateHistory = false
	blSeed(tgt.e, blRecord(branchMain, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer))

	migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), blBranch(), branchMain)

	blWantSubmissions(t, tgt.rec, 1)
	histWantDates(t, "submitted analysis dates", histUploadDates(t, tgt.rec), blDate2)
	if got := histMetadata(t, tgt.rec.allUploads()[0].report).GetProjectVersion(); got != blBaseVer {
		t.Errorf("baseline projectVersion = %q, want %q", got, blBaseVer)
	}
	if !strings.Contains(tgt.logs.String(), "new_code_baseline=true") {
		t.Errorf("the replay line must say a baseline is included: %s", tgt.logs.String())
	}
}

// A branch with no baseline record and no --migrate_history makes no call at
// all — the single-scan behaviour of days / reference-branch new code.
func TestMigrateBranchHistoryNoBaselineNoHistoryIsANoOp(t *testing.T) {
	tgt := newHistTarget(t, 0)
	tgt.e.MigrateHistory = false
	// A baseline exists, but for another branch.
	blSeed(tgt.e, blRecord(branchDev, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer))

	migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), blBranch(), branchMain)

	if n := tgt.rec.total(); n != 0 {
		t.Errorf("expected no network call, got %d: %v", n, tgt.rec.sequence())
	}
}

// With --migrate_history the baseline joins the replayed history in date
// order, and a history point on the baseline's instant is not sent twice.
func TestMigrateBranchHistoryMergesBaselineWithHistory(t *testing.T) {
	tgt := newHistTarget(t, 0)
	histSeedBranch(tgt.e, branchMain, blDate1, blDate2, blDate3)
	blSeed(tgt.e, blRecord(branchMain, "PREVIOUS_VERSION", blDate2, "9.9", blLatVer))

	migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), blBranch(), branchMain)

	histWantDates(t, "submitted analysis dates", histUploadDates(t, tgt.rec), blDate1, blDate2, blDate3)
	if got := histMetadata(t, tgt.rec.allUploads()[1].report).GetProjectVersion(); got != "9.9" {
		t.Errorf("the baseline must win over the history point on its instant, got version %q", got)
	}
}

// A baseline dated at or after the regular import, or at or before what the
// target already holds, would be refused by the CE and is dropped.
func TestMigrateBranchHistoryBaselineHonorsTheReplayWindow(t *testing.T) {
	t.Run("at the regular import's date", func(t *testing.T) {
		tgt := newHistTarget(t, 0)
		tgt.e.MigrateHistory = false
		blSeed(tgt.e, blRecord(branchMain, "PREVIOUS_VERSION", blLatest, blBaseVer, blLatVer))
		migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), blBranch(), branchMain)
		if tgt.rec.total() != 0 {
			t.Errorf("expected no call, got %v", tgt.rec.sequence())
		}
	})
	t.Run("at or before the target's newest analysis", func(t *testing.T) {
		tgt := newHistTarget(t, 0)
		tgt.e.MigrateHistory = false
		blSeed(tgt.e, blRecord(branchMain, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer))
		bctx := histBranchContext()
		bctx.TargetAnalysisDates = map[string]time.Time{branchMain: mustTime(t, blDate2)}
		migrateBranchHistory(context.Background(), tgt.e, bctx, blBranch(), branchMain)
		if tgt.rec.total() != 0 {
			t.Errorf("expected no call, got %v", tgt.rec.sequence())
		}
	})
}

// The baseline is not in projectHistoryPointTotal's count, so it must neither
// advance HistoryProgress nor overshoot it.
func TestMigrateBranchHistoryBaselineDoesNotAdvanceHistoryProgress(t *testing.T) {
	tgt := newHistTarget(t, 0)
	tgt.e.HistoryProgress = common.NewProgressLogger(tgt.e.Logger, "migrateProjectHistory", 2)
	histSeedBranch(tgt.e, branchMain, blDate1, blDate3)
	blSeed(tgt.e, blRecord(branchMain, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer))

	migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), blBranch(), branchMain)

	blWantSubmissions(t, tgt.rec, 3)
	if got := tgt.e.HistoryProgress.Fraction(); got != 1 {
		t.Errorf("Fraction() = %v, want exactly 1 (2 pre-counted points; the baseline is extra)", got)
	}
}

// A dropped baseline likewise leaves the count alone, while a dropped history
// point still counts.
func TestDropUnreplayableHistoryCountsOnlyPreCountedPoints(t *testing.T) {
	tgt := newHistTarget(t, 0)
	tgt.e.HistoryProgress = common.NewProgressLogger(tgt.e.Logger, "migrateProjectHistory", 1)
	branch := branchInfo{Name: branchMain, IsMain: true, LastAnalysisDate: mustTime(t, blDate2)}
	snaps := []historySnapshot{
		{Date: mustTime(t, blDate1)},
		{Date: mustTime(t, blDate3)},                   // dropped, pre-counted
		{Date: mustTime(t, blLatest), Uncounted: true}, // dropped, baseline
	}
	got := dropUnreplayableHistory(tgt.e, histBranchContext(), branch, branchMain, snaps)
	if len(got) != 1 {
		t.Fatalf("expected one survivor, got %+v", got)
	}
	// total 1: the dropped pre-counted point is one increment; a second would overshoot.
	if f := tgt.e.HistoryProgress.Fraction(); f != 1 {
		t.Errorf("Fraction() = %v, want 1", f)
	}
}

// --- runSetNewCodePeriods: which project settings a specific analysis gets ----

type blSettingCall struct{ project, key, value string }

func runBaselineNCPTest(t *testing.T, ncpRecord map[string]any, baselines []map[string]any) (calls []blSettingCall, markers []map[string]any) {
	t.Helper()
	return runBaselineNCPTestWith(t, ncpRecord, baselines, nil, "main")
}

// runBaselineNCPTestWith also seeds getBranches rows and sets the createProjects
// main_branch (empty to exercise the lookup from getBranches).
func runBaselineNCPTestWith(t *testing.T, ncpRecord map[string]any, baselines, branches []map[string]any, mainBranch string) (calls []blSettingCall, markers []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/settings/set", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		mu.Lock()
		calls = append(calls, blSettingCall{r.FormValue("component"), r.FormValue("key"), r.FormValue("value")})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	addDefaultCloudHandler(mux)
	cloudSrv := httptest.NewServer(mux)
	defer cloudSrv.Close()
	apiSrv := newMockAPIServer()
	defer apiSrv.Close()

	dir := t.TempDir()
	e := newTestExecutor(cloudSrv, apiSrv, dir)
	writeJSONL(filepath.Join(dir, extractRun, "getNewCodePeriods"), []map[string]any{ncpRecord})
	if baselines != nil {
		writeJSONL(filepath.Join(dir, extractRun, baselineExtractTask), baselines)
	}
	if branches != nil {
		writeJSONL(filepath.Join(dir, extractRun, "getBranches"), branches)
	}
	pw, _ := e.Store.Writer("createProjects")
	b, _ := json.Marshal(map[string]any{"key": "proj-sa", "server_url": testServerURL, "sonarcloud_org_key": "org1", "cloud_project_key": "org1_proj-sa", "main_branch": mainBranch})
	_ = pw.WriteOne(b)

	if err := runSetNewCodePeriods(context.Background(), e); err != nil {
		t.Fatalf("runSetNewCodePeriods: %v", err)
	}
	items, err := e.Store.ReadAll("setNewCodePeriods")
	if err != nil {
		t.Fatalf("reading the sidecar: %v", err)
	}
	for _, it := range items {
		var m map[string]any
		_ = json.Unmarshal(it, &m)
		markers = append(markers, m)
	}
	return calls, markers
}

func blSpecificAnalysisNCP() map[string]any {
	return map[string]any{"projectKey": "proj-sa", "branchKey": "main", "type": ncdTypeSpecificAnalysis, "value": "AX-uuid-1", "serverUrl": testServerURL}
}

func TestRunSetNewCodePeriodsSpecificAnalysisWithBaselineUsesPreviousVersion(t *testing.T) {
	baseline := blRecord("main", ncdTypeSpecificAnalysis, blDate2, blBaseVer, blLatVer)
	baseline["projectKey"] = "proj-sa"
	calls, markers := runBaselineNCPTest(t, blSpecificAnalysisNCP(), []map[string]any{baseline})

	want := []blSettingCall{
		{"org1_proj-sa", settingLeakPeriod, "previous_version"},
		{"org1_proj-sa", settingLeakPeriodType, "previous_version"},
	}
	if len(calls) != 2 || calls[0] != want[0] || calls[1] != want[1] {
		t.Fatalf("settings calls = %+v, want %+v (value before type)", calls, want)
	}
	if len(markers) != 1 {
		t.Fatalf("expected one sidecar marker, got %+v", markers)
	}
	m := markers[0]
	if m["ncd_specific_analysis"] != true || m["source_ncd_type"] != ncdTypeSpecificAnalysis || m["cloud_project_key"] != "org1_proj-sa" {
		t.Errorf("marker lacks the specific-analysis fields: %+v", m)
	}
	if m["analysis_key"] != "AX-uuid-1" || m["baseline_date"] != blDate2 {
		t.Errorf("marker lacks the analysis key / baseline date: %+v", m)
	}
	if _, fallback := m["ncd_fallback"]; fallback {
		t.Errorf("the project is not on the org default, ncd_fallback must be absent: %+v", m)
	}
}

func TestRunSetNewCodePeriodsSpecificAnalysisWithoutBaselineKeepsOrgDefaultFallback(t *testing.T) {
	calls, markers := runBaselineNCPTest(t, blSpecificAnalysisNCP(), nil)

	if len(calls) != 2 {
		t.Fatalf("expected the two org-default settings calls, got %+v", calls)
	}
	if len(markers) != 1 || markers[0]["ncd_fallback"] != true || markers[0]["source_ncd_type"] != ncdTypeSpecificAnalysis {
		t.Errorf("the existing ncd_fallback marker must be kept: %+v", markers)
	}
	if _, sa := markers[0]["ncd_specific_analysis"]; sa {
		t.Errorf("no baseline: the specific-analysis marker must be absent: %+v", markers[0])
	}
}

func blBranchRow(name string, isMain bool, analysisDate string) map[string]any {
	return map[string]any{"projectKey": "proj-sa", "name": name, "isMain": isMain, "type": "LONG", "analysisDate": analysisDate, "serverUrl": testServerURL}
}

// A baseline the main branch's regular import would drop (dated at or after its
// last analysis) never lands, so the project must stay on the org default.
func TestRunSetNewCodePeriodsBaselineThatCannotLandFallsBack(t *testing.T) {
	for name, date := range map[string]string{"equal to the last analysis": blLatest, "after the last analysis": "2025-01-01T00:00:00Z"} {
		t.Run(name, func(t *testing.T) {
			baseline := blRecord("main", ncdTypeSpecificAnalysis, date, blBaseVer, blLatVer)
			baseline["projectKey"] = "proj-sa"
			_, markers := runBaselineNCPTestWith(t, blSpecificAnalysisNCP(), []map[string]any{baseline},
				[]map[string]any{blBranchRow("main", true, blLatest)}, "main")
			if len(markers) != 1 || markers[0]["ncd_fallback"] != true {
				t.Fatalf("expected the ncd_fallback marker, got %+v", markers)
			}
			if _, sa := markers[0]["ncd_specific_analysis"]; sa {
				t.Errorf("specific-analysis marker must be absent: %+v", markers[0])
			}
		})
	}
	t.Run("older than the last analysis lands", func(t *testing.T) {
		baseline := blRecord("main", ncdTypeSpecificAnalysis, blDate2, blBaseVer, blLatVer)
		baseline["projectKey"] = "proj-sa"
		_, markers := runBaselineNCPTestWith(t, blSpecificAnalysisNCP(), []map[string]any{baseline},
			[]map[string]any{blBranchRow("main", true, blLatest)}, "main")
		if len(markers) != 1 || markers[0]["ncd_specific_analysis"] != true {
			t.Fatalf("expected the specific-analysis marker, got %+v", markers)
		}
	})
}

// An empty main_branch must resolve to the real main branch of getBranches, not
// "master": the baseline is recorded under the real name.
func TestRunSetNewCodePeriodsEmptyMainBranchUsesGetBranches(t *testing.T) {
	baseline := blRecord("trunk", ncdTypeSpecificAnalysis, blDate2, blBaseVer, blLatVer)
	baseline["projectKey"] = "proj-sa"
	ncp := blSpecificAnalysisNCP()
	ncp["branchKey"] = "trunk"
	calls, markers := runBaselineNCPTestWith(t, ncp, []map[string]any{baseline},
		[]map[string]any{blBranchRow("trunk", true, blLatest), blBranchRow("dev", false, blLatest)}, "")
	if len(calls) != 2 || calls[1].value != "previous_version" {
		t.Fatalf("settings calls = %+v", calls)
	}
	if len(markers) != 1 || markers[0]["ncd_specific_analysis"] != true {
		t.Fatalf("expected the specific-analysis marker, got %+v", markers)
	}
}

func TestSourceMainBranch(t *testing.T) {
	tgt := newHistTarget(t, 0)
	if got := sourceMainBranch(tgt.e, testServerURL, projMain); got != "" {
		t.Errorf("no getBranches rows: got %q, want empty", got)
	}
}

// A branch whose own NCD differs from the project-wide one gets no baseline.
func TestMigrateBranchHistoryNonMainBranchWithDifferingNCDGetsNoBaseline(t *testing.T) {
	tgt := newHistTarget(t, 0)
	tgt.e.MigrateHistory = false
	writeJSONL(filepath.Join(tgt.e.ExportDir, extractRun, "getNewCodePeriods"), []map[string]any{
		{"projectKey": projMain, "branchKey": "", "type": "NUMBER_OF_DAYS", "value": "30", "serverUrl": testServerURL},
		{"projectKey": projMain, "branchKey": branchDev, "type": "PREVIOUS_VERSION", "serverUrl": testServerURL},
	})
	blSeed(tgt.e, blRecord(branchDev, "PREVIOUS_VERSION", blDate2, blBaseVer, blLatVer))
	migrateBranchHistory(context.Background(), tgt.e, histBranchContext(), branchInfo{Name: branchDev, LastAnalysisDate: mustTime(t, blLatest)}, branchDev)
	if n := tgt.rec.total(); n != 0 {
		t.Errorf("expected no call, got %d: %v", n, tgt.rec.sequence())
	}
}

// A specific-analysis baseline that does not land puts the NCD back on the org
// default; one that lands, or is already on the target, leaves it alone.
func TestMigrateBranchHistorySpecificAnalysisBaselineRevertsWhenItDoesNotLand(t *testing.T) {
	const settings = "/api/settings/set"
	tests := []struct {
		name         string
		date         string
		target       string
		wantSettings int
		wantSubmits  int
	}{
		{"dropped: dated at the regular import", blLatest, "", 2, 0},
		{"landed", blDate2, "", 0, 1},
		{"already on the target", blDate2, blDate2, 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tgt := newHistTarget(t, 0)
			tgt.e.MigrateHistory = false
			blSeed(tgt.e, blRecord(branchMain, ncdTypeSpecificAnalysis, tc.date, blBaseVer, blLatVer))
			bctx := histBranchContext()
			if tc.target != "" {
				bctx.TargetAnalysisDates = map[string]time.Time{branchMain: mustTime(t, tc.target)}
			}
			migrateBranchHistory(context.Background(), tgt.e, bctx, blBranch(), branchMain)
			if got := tgt.rec.count(settings); got != tc.wantSettings {
				t.Errorf("settings calls = %d, want %d: %v", got, tc.wantSettings, tgt.rec.sequence())
			}
			blWantSubmissions(t, tgt.rec, tc.wantSubmits)
		})
	}
}
