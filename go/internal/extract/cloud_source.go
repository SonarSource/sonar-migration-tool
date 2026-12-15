// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	sqapi "github.com/sonar-solutions/sq-api-go"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// SonarQube Cloud as an extract source (#552, use case 2: moving projects
// from one SonarQube Cloud organization to another).
//
// The extract pipeline was written against SonarQube Server. Pointing it at a
// SonarQube Cloud organization needs four adjustments, all confined to this
// file and switched on by ExtractConfig.SourceOrganization:
//
//  1. Every request carries organization=<key>. Most SonarQube Cloud web
//     services require it (projects/search, qualityprofiles/search,
//     qualitygates/list, rules/search, permissions/*), and the ones that do
//     not declare it ignore it.
//  2. Version and edition are fixed rather than detected. SonarQube Cloud
//     answers api/server/version with "8.0.0.<build>", which would select the
//     pre-10 code paths (Basic auth, the deprecated statuses/resolutions
//     issue filters, no MQR facets) although it serves the current API, and
//     api/system/info does not exist there.
//  3. Tasks that read SonarQube Server-only endpoints are left out of the
//     plan (cloudSourceUnsupportedTasks).
//  4. Tasks whose SonarQube Server endpoint has a different SonarQube Cloud
//     equivalent are replaced (cloudSourceReplacementTasks): DevOps platform
//     bindings come from api/navigation/component, new code periods from the
//     sonar.leak.period settings, and the main branch name is added to the
//     project details.
//
// The migrate side needs no change: its target already is SonarQube Cloud.

// cloudSourceVersion is the version the extract assumes for a SonarQube Cloud
// source. It only has to be newer than every version gate in the extract
// (the newest is aiCodeFixV2Available, 2025.3) so that the current API shapes
// are used, and at least 10 so that the SDK sends a Bearer token.
var cloudSourceVersion = common.MustParseVersion("2026.1")

// isCloudSource reports whether the extract reads a SonarQube Cloud
// organization rather than a SonarQube Server.
func (cfg ExtractConfig) isCloudSource() bool {
	return strings.TrimSpace(cfg.SourceOrganization) != ""
}

// initCloudSourceClient is initClient for a SonarQube Cloud source: no version
// or edition detection, an organization-scoped HTTP client, and a pre-flight
// check that the organization exists and is visible to the token, so a typo
// fails here instead of as an empty extract.
func initCloudSourceClient(ctx context.Context, cfg ExtractConfig) (*sqapi.Client, *RawClient, common.Version, Edition, error) {
	org := strings.TrimSpace(cfg.SourceOrganization)
	client := sqapi.NewServerClient(cfg.URL, cfg.Token, cloudSourceVersion.LegacyFloat(), baseSDKOptions(cfg)...)
	if client.CertErr() != nil {
		return nil, nil, nil, "", fmt.Errorf("certificate error: %w", client.CertErr())
	}
	raw := common.NewSharedRawClient(withOrganizationParam(client.HTTPClient(), org), client.BaseURL())
	if err := checkSourceOrganization(ctx, raw, org); err != nil {
		return nil, nil, nil, "", err
	}
	slog.Default().Info("source is a SonarQube Cloud organization", "url", cfg.URL, "organization", org)
	return client, raw, cloudSourceVersion, EditionCloud, nil
}

// checkSourceOrganization fails unless api/organizations/search returns org.
func checkSourceOrganization(ctx context.Context, raw *RawClient, org string) error {
	items, err := raw.GetArray(ctx, "api/organizations/search", "organizations", url.Values{"organizations": {org}})
	if err != nil {
		return fmt.Errorf("checking source organization %q: %w", org, err)
	}
	for _, item := range items {
		if extractField(item, "key") == org {
			return nil
		}
	}
	return fmt.Errorf("source organization %q does not exist or is not visible to the source token", org)
}

// organizationParamTransport adds organization=<key> to every request that
// does not already name an organization.
type organizationParamTransport struct {
	base http.RoundTripper
	org  string
}

func (t organizationParamTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	q := req.URL.Query()
	// A component-scoped request already names its organization through the
	// component, and api/settings/values answers 400 "component and
	// organization parameters can't be used together" when both are sent,
	// which would stop getProjectSettings and getNewCodePeriods.
	if q.Get("organization") != "" || q.Get("component") != "" {
		return t.base.RoundTrip(req)
	}
	clone := req.Clone(req.Context())
	q.Set("organization", t.org)
	clone.URL.RawQuery = q.Encode()
	return t.base.RoundTrip(clone)
}

// withOrganizationParam returns a copy of c whose requests carry
// organization=<org>. c itself is left untouched.
func withOrganizationParam(c *http.Client, org string) *http.Client {
	base := c.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	scoped := *c
	scoped.Transport = organizationParamTransport{base: base, org: org}
	return &scoped
}

// cloudSourceUnsupportedTasks lists the tasks left out of a SonarQube Cloud
// extract, with the reason logged when the plan is built. None of them is a
// dependency of a task that stays in the plan.
const (
	reasonCloudPortfolios   = "portfolios belong to the enterprise on SonarQube Cloud; api/views does not exist"
	reasonCloudApplications = "SonarQube Cloud has no applications"
)

var cloudSourceUnsupportedTasks = map[string]string{
	"getServerInfo":         "api/system/info does not exist on SonarQube Cloud",
	"getPlugins":            "api/plugins/installed does not exist on SonarQube Cloud",
	"getUsage":              "api/projects/license_usage does not exist on SonarQube Cloud",
	"getAiCodeFixConfig":    "reads the SonarQube Server api/v2 fix-suggestions feature enablements",
	"getUsers":              "api/users/search does not exist on SonarQube Cloud: organization members come from the DevOps platform or SSO",
	"getUserTokens":         "tokens are personal on SonarQube Cloud and cannot be migrated",
	"getGateGroups":         "api/qualitygates/search_groups does not exist on SonarQube Cloud",
	"getGateUsers":          "api/qualitygates/search_users does not exist on SonarQube Cloud",
	"getPortfolios":         reasonCloudPortfolios,
	"getPortfolioDetails":   reasonCloudPortfolios,
	"getPortfolioProjects":  reasonCloudPortfolios,
	"getApplications":       reasonCloudApplications,
	"getApplicationDetails": reasonCloudApplications,
	"getTasks":              "the instance-wide Compute Engine activity is not readable on SonarQube Cloud; only the report uses it",
}

// cloudSourceRegistry builds the extract registry for a SonarQube Cloud
// source from the full registry: the Enterprise-edition task set, without
// cloudSourceUnsupportedTasks, with cloudSourceReplacementTasks swapped in,
// and every task tolerant of HTTP 403 (skipForbiddenOnCloud).
func cloudSourceRegistry(full map[string]*TaskDef) map[string]*TaskDef {
	reg := FilterByEdition(full, EditionEnterprise)
	for name, reason := range cloudSourceUnsupportedTasks {
		if _, ok := reg[name]; ok {
			slog.Default().Debug("task not run on a SonarQube Cloud source", "task", name, "reason", reason)
			delete(reg, name)
		}
	}
	for _, def := range cloudSourceReplacementTasks() {
		d := def
		reg[d.Name] = &d
	}
	skipForbiddenOnCloud(reg)
	return reg
}

// skipForbiddenOnCloud wraps every task in reg so that an HTTP 403 is logged
// and the task skipped instead of failing the whole extract. A project-scoped
// transfer out of a SonarQube Cloud organization can be run by a member who
// is not an organization admin; the admin-only organization data (groups,
// permission templates, global permissions, webhooks) is then unreadable,
// and it is not needed to move a project. Every skip is logged as a warning.
func skipForbiddenOnCloud(reg map[string]*TaskDef) {
	for _, def := range reg {
		run, name := def.Run, def.Name
		if run == nil {
			continue
		}
		def.Run = func(ctx context.Context, e *Executor) error {
			err := run(ctx, e)
			if err != nil && common.IsHTTPError(err, http.StatusForbidden) {
				e.Logger.Warn("task skipped: the SonarQube Cloud source token lacks permission",
					"task", name, "err", err)
				return nil
			}
			return err
		}
	}
}

// cloudSourceReplacementTasks returns the SonarQube Cloud versions of the
// tasks whose SonarQube Server endpoint does not exist there. Each writes the
// record shape its SonarQube Server counterpart writes, so structure and
// migrate read them unchanged.
func cloudSourceReplacementTasks() []TaskDef {
	editions := []Edition{EditionCloud}
	return []TaskDef{
		{Name: "getProjects", Editions: editions,
			Run: cloudProjectsTask},
		{Name: "getProjectDetails", Editions: editions, Dependencies: []string{"getProjects", "getBranches"},
			Run: cloudProjectDetailsTask},
		{Name: "getBindings", Editions: editions, Dependencies: []string{"getProjectDetails"},
			Run: cloudBindingsTask},
		{Name: "getProjectBindings", Editions: editions, Dependencies: []string{"getProjectDetails"},
			Run: cloudProjectBindingsTask},
		{Name: "getNewCodePeriods", Editions: editions, Dependencies: []string{"getProjectDetails"},
			Run: cloudNewCodePeriodsTask},
		{Name: "getGlobalNewCodePeriod", Editions: editions,
			Run: cloudGlobalNewCodePeriodTask},
	}
}

// cloudProjectsTask is getProjects for a SonarQube Cloud source. SonarQube
// Cloud's api/projects/search returns only the private projects the caller
// can access, never the public ones, so a public project would silently drop
// out of the extract (or fail --project_key_regexp resolution). The keys come
// from e.ProjectKeys, or from api/components/search for a whole-organization
// extract, and every key api/projects/search left out is read with
// api/components/show and written in the api/projects/search item shape. A
// key that does not exist (404) or cannot be read (403) is left out.
func cloudProjectsTask(ctx context.Context, e *Executor) error {
	const taskName = "getProjects"
	if err := acquireSem(ctx, e.Sem); err != nil {
		return fmt.Errorf(taskErrFmt, taskName, err)
	}
	defer func() { <-e.Sem }()

	wanted := e.ProjectKeys
	if len(wanted) == 0 {
		keys, err := listCloudProjectKeys(ctx, e.Raw)
		if err != nil {
			return fmt.Errorf(taskErrFmt, taskName, err)
		}
		wanted = keys
	}
	opts := PaginatedOpts{Path: "api/projects/search", ResultKey: "components"}
	if len(e.ProjectKeys) > 0 {
		opts.Params = url.Values{"projects": {strings.Join(e.ProjectKeys, ",")}}
	}
	items, err := e.Raw.GetPaginated(ctx, opts)
	if err != nil {
		return fmt.Errorf(taskErrFmt, taskName, err)
	}
	found := make(map[string]bool, len(items))
	for _, it := range items {
		found[extractField(it, "key")] = true
	}
	for _, key := range wanted {
		if found[key] {
			continue
		}
		item, err := cloudProjectFromComponent(ctx, e.Raw, key)
		if err != nil {
			if isNonFatalHTTPErr(err) {
				e.Logger.Warn(taskName+": project not readable on the SonarQube Cloud source",
					"project", key, "err", err)
				continue
			}
			return fmt.Errorf(taskErrFmt, taskName, err)
		}
		items = append(items, item)
	}
	w, err := e.Store.Writer(taskName)
	if err != nil {
		return err
	}
	return w.WriteChunk(enrichAll(items, map[string]any{"serverUrl": e.ServerURL}))
}

// cloudProjectFromComponent reads one project with api/components/show and
// returns it in the api/projects/search item shape.
func cloudProjectFromComponent(ctx context.Context, raw *RawClient, key string) (json.RawMessage, error) {
	body, err := raw.Get(ctx, "api/components/show", url.Values{"component": {key}})
	if err != nil {
		return nil, err
	}
	var resp struct {
		Component struct {
			Key          string `json:"key"`
			Name         string `json:"name"`
			Organization string `json:"organization"`
			Qualifier    string `json:"qualifier"`
			Visibility   string `json:"visibility"`
			AnalysisDate string `json:"analysisDate"`
		} `json:"component"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("decoding api/components/show for %s: %w", key, err)
	}
	c := resp.Component
	item := map[string]any{
		"key":          c.Key,
		"name":         c.Name,
		"organization": c.Organization,
		"qualifier":    c.Qualifier,
		"visibility":   c.Visibility,
	}
	if c.AnalysisDate != "" {
		item["lastAnalysisDate"] = c.AnalysisDate
	}
	return json.Marshal(item)
}

// listCloudProjectKeys lists every project key of the SonarQube Cloud source
// organization, public ones included. api/projects/search would miss the
// public projects.
func listCloudProjectKeys(ctx context.Context, raw *RawClient) ([]string, error) {
	items, err := raw.GetPaginated(ctx, PaginatedOpts{
		Path:      "api/components/search",
		Params:    url.Values{"qualifiers": {"TRK"}},
		ResultKey: "components",
	})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, it := range items {
		if k := extractField(it, "key"); k != "" {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

// cloudGlobalNewCodePeriodTask writes no record: api/new_code_periods does not
// exist on SonarQube Cloud, and the organization default stays on the target
// organization. The task stays in the registry so that tasks depending on it,
// such as getNewCodeBaselines, still resolve; they read an empty result, as
// when the task is excluded by --objects.
func cloudGlobalNewCodePeriodTask(_ context.Context, e *Executor) error {
	e.Logger.Info("getGlobalNewCodePeriod: no global new code period on a SonarQube Cloud source; the target organization default applies")
	return nil
}

// mainBranchNames maps each project key to its main branch name, read from
// the getBranches output.
func mainBranchNames(e *Executor) (map[string]string, error) {
	items, err := e.Store.ReadAll("getBranches")
	if err != nil {
		return nil, fmt.Errorf("reading getBranches: %w", err)
	}
	names := make(map[string]string)
	for _, item := range items {
		if common.ExtractBool(item, "isMain") {
			names[extractField(item, "projectKey")] = extractField(item, "name")
		}
	}
	return names, nil
}

// cloudProjectDetailsTask is getProjectDetails plus a "branch" field holding
// the main branch name. SonarQube Cloud's api/navigation/component does not
// return it, and structure otherwise assumes "master", which picks the wrong
// new code definition for a project whose main branch is "main".
func cloudProjectDetailsTask(ctx context.Context, e *Executor) error {
	mains, err := mainBranchNames(e)
	if err != nil {
		return err
	}
	return forEachDep(ctx, e, "getProjectDetails", "getProjects",
		func(ctx context.Context, item json.RawMessage, w *ChunkWriter) error {
			key := extractField(item, "key")
			raw, err := e.Raw.Get(ctx, "api/navigation/component", url.Values{"component": {key}})
			if err != nil {
				if isNonFatalHTTPErr(err) {
					e.Logger.Warn("getProjectDetails"+skippedSuffix, "project", key, "err", err)
					e.RecordSkipped(key)
					return nil
				}
				return err
			}
			meta := map[string]any{"projectKey": key, "serverUrl": e.ServerURL}
			if main := mains[key]; main != "" && extractField(raw, "branch") == "" {
				meta["branch"] = main
			}
			return w.WriteOne(EnrichRaw(raw, meta))
		})
}

// cloudBinding is a DevOps platform binding derived from the "alm" object of
// SonarQube Cloud's api/navigation/component, in SonarQube Server terms.
type cloudBinding struct {
	Key        string // binding (ALM setting) key
	ALM        string
	URL        string // platform API URL, as SonarQube Server reports it
	Repository string // owner/name
	Slug       string
}

// cloudBindingOf derives the binding of a project from its getProjectDetails
// record. Only GitHub.com is supported: SonarQube Cloud does not expose the
// identifiers the other platforms' bindings need (the GitLab project id, the
// Azure DevOps project, the Bitbucket workspace), so their projects migrate
// unbound, with a warning.
func cloudBindingOf(e *Executor, detail json.RawMessage) (cloudBinding, bool) {
	var d struct {
		Key string `json:"key"`
		ALM *struct {
			Key string `json:"key"`
			URL string `json:"url"`
		} `json:"alm"`
	}
	if err := json.Unmarshal(detail, &d); err != nil || d.ALM == nil || d.ALM.Key == "" {
		return cloudBinding{}, false
	}
	if d.ALM.Key != "github" {
		e.Logger.Warn("SonarQube Cloud source: only GitHub.com bindings are migrated; the project migrates unbound",
			"project", d.Key, "alm", d.ALM.Key)
		return cloudBinding{}, false
	}
	repo := githubRepository(d.ALM.URL)
	if repo == "" {
		e.Logger.Warn("SonarQube Cloud source: cannot read the GitHub repository of the project binding; the project migrates unbound",
			"project", d.Key, "url", d.ALM.URL)
		return cloudBinding{}, false
	}
	repo = rewriteRepositoryOwner(repo, e.RepositoryOwnerMap)
	return cloudBinding{Key: "github", ALM: "github", URL: "https://api.github.com/", Repository: repo, Slug: repo}, true
}

// githubRepository returns "owner/name" from a github.com repository URL, or
// "" when the URL is not one.
func githubRepository(repoURL string) string {
	u, err := url.Parse(repoURL)
	if err != nil || !strings.EqualFold(u.Host, "github.com") {
		return ""
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return ""
	}
	return parts[0] + "/" + strings.TrimSuffix(parts[1], ".git")
}

// rewriteRepositoryOwner replaces the owner of "owner/name" when owners maps
// it (case-insensitively, as GitHub owners are), and returns repo otherwise.
func rewriteRepositoryOwner(repo string, owners map[string]string) string {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return repo
	}
	for from, to := range owners {
		if strings.EqualFold(owner, from) && to != "" {
			return to + "/" + name
		}
	}
	return repo
}

// cloudBindingsTask writes one getBindings record per DevOps platform the
// extracted projects are bound to: the SonarQube Server ALM settings that
// structure reads to classify bindings.
func cloudBindingsTask(_ context.Context, e *Executor) error {
	items, err := e.Store.ReadAll("getProjectDetails")
	if err != nil {
		return fmt.Errorf("getBindings: reading getProjectDetails: %w", err)
	}
	w, err := e.Store.Writer("getBindings")
	if err != nil {
		return err
	}
	seen := make(map[string]bool)
	for _, item := range items {
		b, ok := cloudBindingOf(e, item)
		if !ok || seen[b.Key] {
			continue
		}
		seen[b.Key] = true
		rec, err := json.Marshal(map[string]any{"key": b.Key, "alm": b.ALM, "url": b.URL, "serverUrl": e.ServerURL})
		if err != nil {
			return err
		}
		if err := w.WriteOne(rec); err != nil {
			return err
		}
	}
	return nil
}

// cloudProjectBindingsTask writes the getProjectBindings record of every
// bound project, in the shape of SonarQube Server's api/alm_settings/get_binding.
func cloudProjectBindingsTask(ctx context.Context, e *Executor) error {
	return forEachDep(ctx, e, "getProjectBindings", "getProjectDetails",
		func(_ context.Context, item json.RawMessage, w *ChunkWriter) error {
			b, ok := cloudBindingOf(e, item)
			if !ok {
				return nil
			}
			rec, err := json.Marshal(map[string]any{
				"key": b.Key, "alm": b.ALM, "url": b.URL,
				"repository": b.Repository, "slug": b.Slug, "monorepo": false,
				"projectKey": extractField(item, "projectKey"), "serverUrl": e.ServerURL,
			})
			if err != nil {
				return err
			}
			return w.WriteOne(rec)
		})
}

// cloudNewCodePeriodTypes maps SonarQube Cloud's sonar.leak.period.type
// values to the SonarQube Server new code period types structure maps.
var cloudNewCodePeriodTypes = map[string]string{
	"days":             "NUMBER_OF_DAYS",
	"previous_version": "PREVIOUS_VERSION",
}

// cloudNewCodePeriodsTask reads each project's new code definition from the
// sonar.leak.period / sonar.leak.period.type settings and writes it as the
// main-branch record of SonarQube Server's api/new_code_periods/list.
// A type SonarQube Cloud cannot set on project creation (a date or a
// reference branch) is left out, so the target organization default applies,
// as it does for a SonarQube Server source.
func cloudNewCodePeriodsTask(ctx context.Context, e *Executor) error {
	return forEachDep(ctx, e, "getNewCodePeriods", "getProjectDetails",
		func(ctx context.Context, item json.RawMessage, w *ChunkWriter) error {
			key := extractField(item, "projectKey")
			items, err := e.Raw.GetArray(ctx, "api/settings/values", "settings",
				url.Values{"component": {key}, "keys": {"sonar.leak.period,sonar.leak.period.type"}})
			if err != nil {
				if isNonFatalHTTPErr(err) {
					e.Logger.Warn("getNewCodePeriods: cannot read the new code definition; the target organization default applies",
						"project", key, "err", err)
					return nil
				}
				return err
			}
			values := make(map[string]string, len(items))
			for _, s := range items {
				values[extractField(s, "key")] = extractField(s, "value")
			}
			ncdType, ok := cloudNewCodePeriodTypes[strings.ToLower(values["sonar.leak.period.type"])]
			if !ok {
				e.Logger.Warn("getNewCodePeriods: new code definition type not migrated; the target organization default applies",
					"project", key, "type", values["sonar.leak.period.type"], "value", values["sonar.leak.period"])
				return nil
			}
			rec := map[string]any{
				"projectKey": key, "branchKey": extractField(item, "branch"),
				"type": ncdType, "serverUrl": e.ServerURL,
			}
			if ncdType == "NUMBER_OF_DAYS" {
				rec["value"] = values["sonar.leak.period"]
			}
			out, err := json.Marshal(rec)
			if err != nil {
				return err
			}
			return w.WriteOne(out)
		})
}
