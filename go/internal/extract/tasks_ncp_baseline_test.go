// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func ncpPoint(day int, version, key string) historyPoint {
	return historyPoint{Date: hhBase.AddDate(0, 0, day), ProjectVersion: version, Key: key}
}

func TestSelectNCDBaseline(t *testing.T) {
	multi := []historyPoint{
		ncpPoint(0, "1.0", "a0"), ncpPoint(5, "1.0", "a1"),
		ncpPoint(10, "2.0", "a2"), ncpPoint(15, "2.0", "a3"),
	}
	tests := []struct {
		name     string
		points   []historyPoint
		def      ncdDef
		wantOK   bool
		wantKey  string
		wantLast string
	}{
		{"previous version: last scan of previous version", multi, ncdDef{Type: ncdTypePreviousVersion}, true, "a1", "a3"},
		{"previous version: single version", []historyPoint{ncpPoint(0, "1.0", "a0"), ncpPoint(5, "1.0", "a1")}, ncdDef{Type: ncdTypePreviousVersion}, false, "", ""},
		{"previous version: single analysis", multi[:1], ncdDef{Type: ncdTypePreviousVersion}, false, "", ""},
		{"previous version: no analysis", nil, ncdDef{Type: ncdTypePreviousVersion}, false, "", ""},
		{"specific analysis: found", multi, ncdDef{Type: ncdTypeSpecificAnalysis, Value: "a1"}, true, "a1", "a3"},
		{"specific analysis: purged", multi, ncdDef{Type: ncdTypeSpecificAnalysis, Value: "gone"}, false, "", ""},
		{"specific analysis: is the newest", multi, ncdDef{Type: ncdTypeSpecificAnalysis, Value: "a3"}, false, "", ""},
		{"specific analysis: empty value", multi, ncdDef{Type: ncdTypeSpecificAnalysis}, false, "", ""},
		{"days: no baseline", multi, ncdDef{Type: "NUMBER_OF_DAYS", Value: "30"}, false, "", ""},
		{"reference branch: no baseline", multi, ncdDef{Type: "REFERENCE_BRANCH", Value: "main"}, false, "", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, latest, ok := selectNCDBaseline(tc.points, tc.def)
			if ok != tc.wantOK {
				t.Fatalf("ok = %v, want %v", ok, tc.wantOK)
			}
			if ok && (got.Key != tc.wantKey || latest.Key != tc.wantLast) {
				t.Errorf("baseline %q latest %q, want %q / %q", got.Key, latest.Key, tc.wantKey, tc.wantLast)
			}
		})
	}
}

func raws(t *testing.T, items ...map[string]any) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, 0, len(items))
	for _, it := range items {
		b, err := json.Marshal(it)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func TestNCDResolverInheritance(t *testing.T) {
	ncps := raws(t,
		map[string]any{"projectKey": "p1", "branchKey": "feature", "type": "number_of_days", "value": "30"},
		map[string]any{"projectKey": "p1", "branchKey": "main", "type": "PREVIOUS_VERSION"},
		map[string]any{"projectKey": "p2", "type": "SPECIFIC_ANALYSIS", "value": "uuid"},
		map[string]any{"projectKey": "p4", "branchKey": "trunk", "type": "REFERENCE_BRANCH", "value": "x"},
	)
	branches := raws(t,
		map[string]any{"projectKey": "p1", "name": "main", "isMain": true},
		map[string]any{"projectKey": "p4", "name": "trunk", "isMain": true},
	)
	globals := raws(t, map[string]any{"type": "PREVIOUS_VERSION"})
	r := newNCDResolver(ncps, branches, globals)

	tests := []struct {
		project, branch string
		want            ncdDef
	}{
		{"p1", "feature", ncdDef{"NUMBER_OF_DAYS", "30"}},   // own record, type upper-cased
		{"p1", "other", ncdDef{"PREVIOUS_VERSION", ""}},     // falls back to the main-branch record
		{"p2", "main", ncdDef{"SPECIFIC_ANALYSIS", "uuid"}}, // project-level record
		{"p3", "main", ncdDef{"PREVIOUS_VERSION", ""}},      // global default
		{"p4", "dev", ncdDef{"REFERENCE_BRANCH", "x"}},      // main-branch record of a differently named main
	}
	for _, tc := range tests {
		if got := r.resolve(tc.project, tc.branch); got != tc.want {
			t.Errorf("resolve(%s,%s) = %+v, want %+v", tc.project, tc.branch, got, tc.want)
		}
	}
	if got := newNCDResolver(nil, nil, nil).resolve("p", "b"); got.Type != "" {
		t.Errorf("no data: got %+v, want zero", got)
	}
}

func readBaselines(t *testing.T, e *Executor) []map[string]any {
	t.Helper()
	items, err := e.Store.ReadAll("getNewCodeBaselines")
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, it := range items {
		var m map[string]any
		if err := json.Unmarshal(it, &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

func TestExtractNewCodeBaselineRecordContract(t *testing.T) {
	// Analyses at days 0,10,20,30 carry versions v0,v10,v20,v30 and keys A<day>.
	tests := []struct {
		name    string
		def     ncdDef
		wantDay int
		wantKey bool
	}{
		{"previous version", ncdDef{Type: ncdTypePreviousVersion}, 20, false},
		{"specific analysis", ncdDef{Type: ncdTypeSpecificAnalysis, Value: "A10"}, 10, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, e := newSrvExecutor(t, hhServeHistory(&hhCalls{}, []int{0, 10, 20, 30}, nil))
			defer srv.Close()
			w, err := e.Store.Writer("getNewCodeBaselines")
			if err != nil {
				t.Fatal(err)
			}
			if err := extractNewCodeBaseline(ctx(t), e, hhProject, hhBranch, tc.def, w); err != nil {
				t.Fatal(err)
			}
			recs := readBaselines(t, e)
			if len(recs) != 1 {
				t.Fatalf("want 1 record, got %v", recs)
			}
			assertBaselineRecord(t, recs[0], tc.def.Type, tc.wantDay, tc.wantKey)
		})
	}
}

func assertBaselineRecord(t *testing.T, r map[string]any, ncdType string, wantDay int, wantKey bool) {
	t.Helper()
	want := map[string]any{
		"projectKey":           hhProject,
		"branch":               hhBranch,
		"ncdType":              ncdType,
		"date":                 hhBase.AddDate(0, 0, wantDay).Format(time.RFC3339),
		"projectVersion":       "v" + itoa(wantDay),
		"latestProjectVersion": "v30",
		"serverUrl":            "http://test/",
	}
	for k, v := range want {
		if r[k] != v {
			t.Errorf("record[%s] = %v, want %v (%v)", k, r[k], v, r)
		}
	}
	if _, has := r["analysisKey"]; has != wantKey {
		t.Errorf("analysisKey presence = %v, want %v (%v)", has, wantKey, r)
	}
	if ms, _ := r["measures"].([]any); len(ms) != 1 {
		t.Errorf("want 1 measure, got %v", r["measures"])
	}
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestExtractNewCodeBaselineNoBaselineWritesNothing(t *testing.T) {
	srv, e := newSrvExecutor(t, hhServeHistory(&hhCalls{}, []int{0}, nil))
	defer srv.Close()
	w, err := e.Store.Writer("getNewCodeBaselines")
	if err != nil {
		t.Fatal(err)
	}
	if err := extractNewCodeBaseline(ctx(t), e, hhProject, hhBranch, ncdDef{Type: ncdTypePreviousVersion}, w); err != nil {
		t.Fatal(err)
	}
	if recs := readBaselines(t, e); len(recs) != 0 {
		t.Errorf("want no record, got %v", recs)
	}
}

func TestSelectNCDBaselineTieAndABA(t *testing.T) {
	same := hhBase
	tied := []historyPoint{
		{Date: same, ProjectVersion: "2.0", Key: "k3"},
		{Date: same, ProjectVersion: "1.0", Key: "k1"},
		{Date: same, ProjectVersion: "1.0", Key: "k2"},
	}
	// Input order must not matter: key order k1,k2,k3 => latest k3 (2.0), baseline k2.
	for i := 0; i < 3; i++ {
		rot := append(append([]historyPoint{}, tied[i:]...), tied[:i]...)
		b, l, ok := selectNCDBaseline(rot, ncdDef{Type: ncdTypePreviousVersion})
		if !ok || b.Key != "k2" || l.Key != "k3" {
			t.Fatalf("rotation %d: baseline %q latest %q ok=%v", i, b.Key, l.Key, ok)
		}
	}
	aba := []historyPoint{
		ncpPoint(0, "A", "a0"), ncpPoint(1, "A", "a1"),
		ncpPoint(2, "B", "b0"), ncpPoint(3, "B", "b1"),
		ncpPoint(4, "A", "a2"), ncpPoint(5, "A", "a3"),
	}
	b, l, ok := selectNCDBaseline(aba, ncdDef{Type: ncdTypePreviousVersion})
	if !ok || b.Key != "b1" || l.Key != "a3" {
		t.Errorf("A,B,A: baseline %q latest %q ok=%v, want b1/a3", b.Key, l.Key, ok)
	}
}

// ncpTaskExecutor builds an executor whose store holds one project, its
// branch list and the given new code definitions, served by handler.
func ncpTaskExecutor(t *testing.T, handler http.HandlerFunc, ncps, globals []map[string]any) *Executor {
	t.Helper()
	srv, e := newSrvExecutor(t, handler)
	t.Cleanup(srv.Close)
	write := func(task string, items []map[string]any) {
		w, err := e.Store.Writer(task)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			b, _ := json.Marshal(it)
			if err := w.WriteOne(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	write("getBranches", []map[string]any{{"projectKey": hhProject, "name": hhBranch, "isMain": true}})
	write("getNewCodePeriods", ncps)
	write("getGlobalNewCodePeriod", globals)
	return e
}

func TestNewCodeBaselinesTaskEndToEnd(t *testing.T) {
	calls := &hhCalls{}
	e := ncpTaskExecutor(t, hhServeHistory(calls, []int{0, 10, 20, 30}, nil),
		[]map[string]any{{"projectKey": hhProject, "branchKey": hhBranch, "type": "PREVIOUS_VERSION"}}, nil)
	if err := newCodeBaselinesTask()(ctx(t), e); err != nil {
		t.Fatal(err)
	}
	recs := readBaselines(t, e)
	if len(recs) != 1 {
		t.Fatalf("want 1 record, got %v", recs)
	}
	assertBaselineRecord(t, recs[0], ncdTypePreviousVersion, 20, false)
	if got := len(calls.analysesQueries()); got != 1 {
		t.Errorf("analyses calls = %d, want 1 (single page)", got)
	}
}

func TestNewCodeBaselinesTaskNoAPICallForOtherTypes(t *testing.T) {
	for _, typ := range []string{"NUMBER_OF_DAYS", "REFERENCE_BRANCH"} {
		t.Run(typ, func(t *testing.T) {
			calls := &hhCalls{}
			e := ncpTaskExecutor(t, hhServeHistory(calls, []int{0, 10, 20}, nil),
				[]map[string]any{{"projectKey": hhProject, "branchKey": hhBranch, "type": typ, "value": "7"}}, nil)
			if err := newCodeBaselinesTask()(ctx(t), e); err != nil {
				t.Fatal(err)
			}
			if n := len(calls.analysesQueries()) + len(calls.measuresFrom()); n != 0 {
				t.Errorf("%d API calls, want 0", n)
			}
			if recs := readBaselines(t, e); len(recs) != 0 {
				t.Errorf("want no records, got %v", recs)
			}
		})
	}
}

func TestNewCodeBaselinesTaskNonFatalError(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		e := ncpTaskExecutor(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(status) },
			[]map[string]any{{"projectKey": hhProject, "branchKey": hhBranch, "type": "PREVIOUS_VERSION"}}, nil)
		if err := newCodeBaselinesTask()(ctx(t), e); err != nil {
			t.Fatalf("status %d: non-fatal error must not fail the task: %v", status, err)
		}
		if recs := readBaselines(t, e); len(recs) != 0 {
			t.Errorf("status %d: want no records, got %v", status, recs)
		}
	}
}

func TestNewCodeBaselinesTaskSkipsWithoutDefinitions(t *testing.T) {
	calls := &hhCalls{}
	e := ncpTaskExecutor(t, hhServeHistory(calls, []int{0, 10, 20}, nil), nil, nil)
	if err := newCodeBaselinesTask()(ctx(t), e); err != nil {
		t.Fatal(err)
	}
	if n := len(calls.analysesQueries()); n != 0 {
		t.Errorf("%d analyses calls, want 0 when no definitions were extracted", n)
	}
}

func TestNewCodeBaselinesTaskGlobalDefault(t *testing.T) {
	calls := &hhCalls{}
	e := ncpTaskExecutor(t, hhServeHistory(calls, []int{0, 10, 20, 30}, nil),
		nil, []map[string]any{{"type": "previous_version"}})
	if err := newCodeBaselinesTask()(ctx(t), e); err != nil {
		t.Fatal(err)
	}
	if recs := readBaselines(t, e); len(recs) != 1 {
		t.Fatalf("want 1 record from global default, got %v", recs)
	}
}

func TestListBaselineCandidatesStopsEarly(t *testing.T) {
	var pages int
	handler := func(w http.ResponseWriter, r *http.Request) {
		pages++
		analyses := make([]map[string]any, 0, ncdHistoryPageSize)
		for i := 0; i < ncdHistoryPageSize; i++ {
			analyses = append(analyses, map[string]any{
				"key": "k" + itoa(pages*1000+i), "date": hhAPIDate(1000 - pages*600 + i), "projectVersion": "A",
			})
		}
		if pages == 2 { // an older version appears on page 2
			analyses[0]["projectVersion"] = "B"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"analyses": analyses})
	}
	srv, e := newSrvExecutor(t, handler)
	defer srv.Close()
	pts, err := listBaselineCandidates(ctx(t), e, hhProject, hhBranch, ncdDef{Type: ncdTypePreviousVersion})
	if err != nil {
		t.Fatal(err)
	}
	if pages != 2 || len(pts) != 2*ncdHistoryPageSize {
		t.Errorf("pages=%d points=%d, want 2 pages and %d points", pages, len(pts), 2*ncdHistoryPageSize)
	}
}

func TestNewCodeBaselinesTaskRegistered(t *testing.T) {
	if !projectDataTaskNames["getNewCodeBaselines"] || !extractProjectDataTasks["getNewCodeBaselines"] {
		t.Error("getNewCodeBaselines missing from projectDataTaskNames / extractProjectDataTasks")
	}
	found := false
	for _, d := range RegisterAll() {
		if d.Name == "getNewCodeBaselines" {
			found = true
		}
	}
	if !found {
		t.Error("getNewCodeBaselines not registered")
	}
}
