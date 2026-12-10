// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

func TestOrganizationParamTransport(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.URL.Query().Get("organization"))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := withOrganizationParam(srv.Client(), "source-org")
	for _, path := range []string{"/api/projects/search?p=1", "/api/rules/search?organization=other"} {
		resp, err := client.Get(srv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
	}
	if len(seen) != 2 || seen[0] != "source-org" || seen[1] != "other" {
		t.Errorf("organization params = %v, want [source-org other]", seen)
	}
	if srv.Client().Transport == client.Transport {
		t.Error("withOrganizationParam must not modify the client it is given")
	}
}

func TestIsCloudSource(t *testing.T) {
	if (ExtractConfig{}).isCloudSource() {
		t.Error("an empty SourceOrganization must keep the SonarQube Server source")
	}
	if (ExtractConfig{SourceOrganization: "   "}).isCloudSource() {
		t.Error("a blank SourceOrganization must keep the SonarQube Server source")
	}
	if !(ExtractConfig{SourceOrganization: "sonarsource"}).isCloudSource() {
		t.Error("a SourceOrganization must select the SonarQube Cloud source")
	}
}

// The cloud source version must clear every version gate of the extract and
// keep Bearer authentication.
func TestCloudSourceVersionClearsGates(t *testing.T) {
	for _, gate := range []common.Version{sqs10, acceptedIssuesRename, issueStatusesRename, mqrIntroVersion, mqr5SeveritiesVersion, aiCodeFixV2Available} {
		if cloudSourceVersion.Less(gate) {
			t.Errorf("cloudSourceVersion %s is older than gate %s", cloudSourceVersion, gate)
		}
	}
	if cloudSourceVersion.LegacyFloat() < 10 {
		t.Errorf("cloudSourceVersion %s would make the SDK use Basic auth", cloudSourceVersion)
	}
}

func TestCloudSourceRegistry(t *testing.T) {
	reg := cloudSourceRegistry(BuildRegistry(RegisterAll()))
	for name := range cloudSourceUnsupportedTasks {
		if _, ok := reg[name]; ok {
			t.Errorf("unsupported task %s is in the cloud source registry", name)
		}
	}
	for _, def := range cloudSourceReplacementTasks() {
		got, ok := reg[def.Name]
		if !ok || len(got.Editions) != 1 || got.Editions[0] != EditionCloud {
			t.Errorf("task %s is not the cloud replacement", def.Name)
		}
	}
	for _, name := range []string{"getProjects", "getProjectIssuesFull", "getProjectSourceCode", "getProjectPullRequests", "getProfileBackups", "getGates"} {
		if _, ok := reg[name]; !ok {
			t.Errorf("task %s is missing from the cloud source registry", name)
		}
	}
}

// Every plan a cloud source can build must resolve: no kept task may depend
// on a task that was left out.
func TestBuildPlanCloudSource(t *testing.T) {
	for _, withData := range []bool{false, true} {
		_, plan, targets, err := buildPlan(ExtractConfig{IncludeProjectData: withData}, EditionCloud)
		if err != nil {
			t.Fatalf("buildPlan(includeProjectData=%v): %v", withData, err)
		}
		if len(plan) == 0 || len(targets) == 0 {
			t.Fatalf("buildPlan(includeProjectData=%v) returned an empty plan", withData)
		}
		for _, phase := range plan {
			for _, name := range phase {
				if _, bad := cloudSourceUnsupportedTasks[name]; bad {
					t.Errorf("plan contains unsupported task %s", name)
				}
			}
		}
	}
}

func TestGithubRepository(t *testing.T) {
	cases := map[string]string{
		"https://github.com/SonarSource/sonar-dummy":      "SonarSource/sonar-dummy",
		"https://github.com/SonarSource/sonar-dummy.git/": "SonarSource/sonar-dummy",
		"https://GitHub.com/Org/repo/tree/main":           "Org/repo",
		"https://gitlab.com/group/repo":                   "",
		"https://github.com/only-owner":                   "",
		"not a url %":                                     "",
	}
	for in, want := range cases {
		if got := githubRepository(in); got != want {
			t.Errorf("githubRepository(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRewriteRepositoryOwner(t *testing.T) {
	owners := map[string]string{"SonarSource": "Sonar-Private"}
	cases := map[string]string{
		"SonarSource/sonar-dummy": "Sonar-Private/sonar-dummy",
		"sonarsource/sonar-dummy": "Sonar-Private/sonar-dummy",
		"Other/sonar-dummy":       "Other/sonar-dummy",
		"no-slash":                "no-slash",
	}
	for in, want := range cases {
		if got := rewriteRepositoryOwner(in, owners); got != want {
			t.Errorf("rewriteRepositoryOwner(%q) = %q, want %q", in, got, want)
		}
	}
	if got := rewriteRepositoryOwner("SonarSource/x", nil); got != "SonarSource/x" {
		t.Errorf("nil map rewrote %q", got)
	}
}

// fakeCloudSource serves the SonarQube Cloud endpoints the replacement tasks
// call, and fails the test on a request without organization=source-org.
func fakeCloudSource(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("organization") != "source-org" {
			t.Errorf("%s called without organization=source-org", r.URL.Path)
		}
		component := r.URL.Query().Get("component")
		switch r.URL.Path {
		case "/api/navigation/component":
			body := map[string]any{"key": component, "organization": "source-org"}
			switch component {
			case "bound":
				body["alm"] = map[string]any{"key": "github", "url": "https://github.com/SonarSource/bound"}
			case "gitlab":
				body["alm"] = map[string]any{"key": "gitlab", "url": "https://gitlab.com/group/gitlab"}
			}
			json.NewEncoder(w).Encode(body)
		case "/api/settings/values":
			settings := []map[string]any{{"key": "sonar.leak.period", "value": "30"}, {"key": "sonar.leak.period.type", "value": "days"}}
			switch component {
			case "unbound":
				settings = []map[string]any{{"key": "sonar.leak.period", "value": "previous_version"}, {"key": "sonar.leak.period.type", "value": "previous_version"}}
			case "gitlab":
				settings = []map[string]any{{"key": "sonar.leak.period", "value": "2026-01-01"}, {"key": "sonar.leak.period.type", "value": "date"}}
			}
			json.NewEncoder(w).Encode(map[string]any{"settings": settings})
		default:
			http.NotFound(w, r)
		}
	}))
}

func readRecords(t *testing.T, e *Executor, task string) map[string]map[string]any {
	t.Helper()
	items, err := e.Store.ReadAll(task)
	if err != nil {
		t.Fatalf("reading %s: %v", task, err)
	}
	out := make(map[string]map[string]any, len(items))
	for _, item := range items {
		var rec map[string]any
		if err := json.Unmarshal(item, &rec); err != nil {
			t.Fatalf("%s record: %v", task, err)
		}
		key, _ := rec["projectKey"].(string)
		if key == "" {
			key, _ = rec["key"].(string)
		}
		out[key] = rec
	}
	return out
}

func TestCloudReplacementTasks(t *testing.T) {
	srv := fakeCloudSource(t)
	defer srv.Close()

	e := &Executor{
		Raw:                common.NewRawClient(withOrganizationParam(srv.Client(), "source-org"), srv.URL+"/"),
		Store:              NewDataStore(t.TempDir()),
		ServerURL:          "https://sonarcloud.example/",
		Edition:            EditionCloud,
		Version:            cloudSourceVersion,
		Logger:             slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
		Sem:                make(chan struct{}, 2),
		RepositoryOwnerMap: map[string]string{"SonarSource": "Sonar-Private"},
	}
	pw, _ := e.Store.Writer("getProjects")
	bw, _ := e.Store.Writer("getBranches")
	for _, key := range []string{"bound", "unbound", "gitlab"} {
		b, _ := json.Marshal(map[string]any{"key": key})
		pw.WriteOne(b)
		br, _ := json.Marshal(map[string]any{"projectKey": key, "name": "main", "isMain": true})
		bw.WriteOne(br)
	}

	ctx := context.Background()
	for _, run := range []struct {
		name string
		fn   func(context.Context, *Executor) error
	}{
		{"getProjectDetails", cloudProjectDetailsTask},
		{"getBindings", cloudBindingsTask},
		{"getProjectBindings", cloudProjectBindingsTask},
		{"getNewCodePeriods", cloudNewCodePeriodsTask},
	} {
		if err := run.fn(ctx, e); err != nil {
			t.Fatalf("%s: %v", run.name, err)
		}
	}

	details := readRecords(t, e, "getProjectDetails")
	if len(details) != 3 || details["bound"]["branch"] != "main" {
		t.Errorf("getProjectDetails = %v, want 3 records with branch=main", details)
	}

	bindings := readRecords(t, e, "getBindings")
	if len(bindings) != 1 || bindings["github"]["url"] != "https://api.github.com/" {
		t.Errorf("getBindings = %v, want one GitHub.com binding", bindings)
	}

	projectBindings := readRecords(t, e, "getProjectBindings")
	if len(projectBindings) != 1 {
		t.Fatalf("getProjectBindings = %v, want only the GitHub-bound project", projectBindings)
	}
	if got := projectBindings["bound"]["repository"]; got != "Sonar-Private/bound" {
		t.Errorf("bound repository = %v, want the rewritten owner Sonar-Private/bound", got)
	}

	ncd := readRecords(t, e, "getNewCodePeriods")
	if ncd["bound"]["type"] != "NUMBER_OF_DAYS" || ncd["bound"]["value"] != "30" || ncd["bound"]["branchKey"] != "main" {
		t.Errorf("bound new code period = %v", ncd["bound"])
	}
	if ncd["unbound"]["type"] != "PREVIOUS_VERSION" || ncd["unbound"]["value"] != nil {
		t.Errorf("unbound new code period = %v", ncd["unbound"])
	}
	if _, ok := ncd["gitlab"]; ok {
		t.Errorf("a date new code period must be left to the target default, got %v", ncd["gitlab"])
	}
}

func TestCheckSourceOrganization(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var orgs []map[string]any
		if strings.Contains(r.URL.Query().Get("organizations"), "known") {
			orgs = append(orgs, map[string]any{"key": "known"})
		}
		json.NewEncoder(w).Encode(map[string]any{"organizations": orgs})
	}))
	defer srv.Close()
	raw := common.NewRawClient(srv.Client(), srv.URL+"/")

	if err := checkSourceOrganization(context.Background(), raw, "known"); err != nil {
		t.Errorf("known organization: %v", err)
	}
	if err := checkSourceOrganization(context.Background(), raw, "missing"); err == nil {
		t.Error("a missing organization must fail the pre-flight")
	}
}

func TestLoadExtractConfigFileCloudSource(t *testing.T) {
	path := t.TempDir() + "/config.json"
	body := `{"source": {"url": "https://sonarcloud.io", "token": "x", "organization_key": "sonarsource",
		"repository_owner_map": {"SonarSource": "Sonar-Private"}}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("LoadExtractConfigFile: %v", err)
	}
	if cfg.SourceOrganization != "sonarsource" || !cfg.isCloudSource() {
		t.Errorf("SourceOrganization = %q, want sonarsource", cfg.SourceOrganization)
	}
	if cfg.RepositoryOwnerMap["SonarSource"] != "Sonar-Private" {
		t.Errorf("RepositoryOwnerMap = %v", cfg.RepositoryOwnerMap)
	}
}
