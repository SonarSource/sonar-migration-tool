// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

func TestKeepGroupByRegexp(t *testing.T) {
	re := regexp.MustCompile("^team-a-.+$")
	tests := []struct {
		name string
		e    *Executor
		item string
		want bool
	}{
		{"no filter keeps everything", &Executor{}, `{"name":"whatever"}`, true},
		{"matching group kept", &Executor{GroupRe: re}, `{"name":"team-a-devs"}`, true},
		{"non-matching group dropped", &Executor{GroupRe: re}, `{"name":"team-b-devs"}`, false},
		{"Anyone always kept", &Executor{GroupRe: re}, `{"name":"Anyone"}`, true},
		{"sonar-users always kept", &Executor{GroupRe: re}, `{"name":"sonar-users"}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepGroupByRegexp(tc.e, json.RawMessage(tc.item)); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLoadExtractConfigFileGroupNameRegexp(t *testing.T) {
	tests := []struct {
		name string
		body string
		want string
	}{
		{"flat", `{"url":"u","token":"t","group_name_regexp":"flat-.+"}`, "flat-.+"},
		{"unified top-level fallback", `{"group_name_regexp":"top-.+","source":{"url":"u","token":"t"}}`, "top-.+"},
		{"unified source wins", `{"group_name_regexp":"top-.+","source":{"url":"u","token":"t","group_name_regexp":"src-.+"}}`, "src-.+"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/cfg.json"
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.GroupNameRegexp != tc.want {
				t.Errorf("GroupNameRegexp: got %q, want %q", cfg.GroupNameRegexp, tc.want)
			}
		})
	}
}

func TestIsGroupScopedTask(t *testing.T) {
	for _, name := range []string{"getGroups", "getUserGroups", GroupInventoryTask} {
		if !IsGroupScopedTask(name) {
			t.Errorf("%s must be group-scoped", name)
		}
	}
	for _, name := range []string{"getUsers", "getProfileGroups", "getProjects"} {
		if IsGroupScopedTask(name) {
			t.Errorf("%s must not be group-scoped", name)
		}
	}
}

// #739: the group inventory is registered, belongs to the groups --objects
// category, and needs no other task.
func TestGroupInventoryTaskRegistered(t *testing.T) {
	var found *TaskDef
	for _, td := range userTasks() {
		if td.Name == GroupInventoryTask {
			found = &td
			break
		}
	}
	if found == nil {
		t.Fatalf("%s is not registered", GroupInventoryTask)
	}
	if len(found.Dependencies) != 0 {
		t.Errorf("%s dependencies = %v, want none", GroupInventoryTask, found.Dependencies)
	}
	if !slices.Contains(common.ExtractCategoryTasks(common.ObjectGroups), GroupInventoryTask) {
		t.Errorf("%s is not in the groups --objects category", GroupInventoryTask)
	}
}

// #739: a server that refuses api/user_groups/search only loses the
// inventory; the extract goes on.
func TestRunGetGroupInventoryToleratesRefusal(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()
			e := newTestExecutor(t)
			e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")
			if err := runGetGroupInventory(context.Background(), e); err != nil {
				t.Errorf("got %v, want nil", err)
			}
		})
	}
}

// #739: every group is listed, with or without permissions, and
// --group_name_regexp still applies (the built-ins are always kept).
func TestRunGetGroupInventoryListsGroups(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/user_groups/search" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(`{"paging":{"pageIndex":1,"pageSize":100,"total":3},"groups":[` +
			`{"id":"1","name":"team-gh-dev"},{"id":"2","name":"team-gl-dev"},{"id":"3","name":"sonar-users","default":true}]}`))
	}))
	defer srv.Close()
	e := newTestExecutor(t)
	e.Raw = common.NewRawClient(srv.Client(), srv.URL+"/")
	e.ServerURL = "https://sq.example.invalid"
	e.GroupRe = regexp.MustCompile("^(?:.*-gh-.*)$")

	if err := runGetGroupInventory(context.Background(), e); err != nil {
		t.Fatalf("runGetGroupInventory: %v", err)
	}
	items, err := e.Store.ReadAll(GroupInventoryTask)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, it := range items {
		names = append(names, extractField(it, "name"))
		if extractField(it, "serverUrl") != e.ServerURL {
			t.Errorf("record not enriched with serverUrl: %s", it)
		}
	}
	if want := []string{"team-gh-dev", "sonar-users"}; !slices.Equal(names, want) {
		t.Errorf("names = %v, want %v", names, want)
	}
}

func TestIsPartialExtract_GroupNameRegexp(t *testing.T) {
	if !isPartialExtract(ExtractConfig{GroupNameRegexp: "a.*"}) {
		t.Error("a group slice must be a partial extract")
	}
}

// #669: a group slice resumed with --extract_id alone takes the recorded
// group_name_regexp, so it stays the same slice and stays partial.
func TestRestoreResumeScope_GroupNameRegexp(t *testing.T) {
	dir := t.TempDir()
	writeRecordedMeta(t, dir, map[string]any{"partial": true, "group_name_regexp": "team-a-.+"})
	cfg := ExtractConfig{ExportDirectory: dir, ExtractID: resumeTestID}
	restoreResumeScope(&cfg, quietLogger)
	if cfg.GroupNameRegexp != "team-a-.+" {
		t.Errorf("GroupNameRegexp = %q, want team-a-.+", cfg.GroupNameRegexp)
	}
	if !isPartialExtract(cfg) {
		t.Error("resumed group slice must stay partial")
	}
}

// getUserGroups lists the members of the groups a slice migrates. Anyone
// has none, and sonar-users (every user, never migrated as a group) is
// listed only when the slice's pattern names it.
func TestKeepGroupMembersByRegexp(t *testing.T) {
	re := regexp.MustCompile("^team-a-.+$")
	tests := []struct {
		name string
		e    *Executor
		item string
		want bool
	}{
		{"no filter lists sonar-users", &Executor{}, `{"name":"sonar-users"}`, true},
		{"no filter never lists Anyone", &Executor{}, `{"name":"Anyone"}`, false},
		{"slice lists a matching group", &Executor{GroupRe: re}, `{"name":"team-a-devs"}`, true},
		{"slice skips sonar-users members", &Executor{GroupRe: re}, `{"name":"sonar-users"}`, false},
		{"slice naming sonar-users lists it", &Executor{GroupRe: regexp.MustCompile("^sonar-.+$")}, `{"name":"sonar-users"}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := keepGroupMembersByRegexp(tc.e, json.RawMessage(tc.item)); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
