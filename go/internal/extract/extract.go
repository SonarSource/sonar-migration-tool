// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	smtver "github.com/sonar-solutions/sonar-migration-tool/internal/version"
	sqapi "github.com/sonar-solutions/sq-api-go"
	"golang.org/x/sync/errgroup"
)

// ExtractConfig holds all parameters for an extract run.
type ExtractConfig struct {
	URL             string
	Token           string
	ExportDirectory string
	ExtractType     string // "all" or report type
	PEMFilePath     string
	KeyFilePath     string
	CertPassword    string
	// Insecure skips TLS certificate verification on the source
	// SonarQube Server connection (#586) — for a trusted internal server
	// whose certificate is self-signed or not signed by a trusted CA.
	// Defaults to false; nothing about the connection changes unless set.
	Insecure                 bool
	Concurrency              int
	Timeout                  int
	ExtractID                string
	TargetTask               string
	IncludeProjectData       bool
	SkipProjectDataMigration bool // #303. Set true to skip project-data tasks (issues, source, SCM blame).
	// SkipIssueSync, when true, omits the per-issue / per-hotspot sync
	// metadata from the extract: drops additionalFields=_all on
	// /api/issues/search (no comments/changelog) and skips the
	// /api/hotspots/show round-trip used to enrich REVIEWED hotspots
	// with comments. Pair with migrate-side --skip_issue_sync so the
	// trailing sync also skips. #398.
	SkipIssueSync bool
	// SourceOrganization, when non-empty, makes the source a SonarQube
	// Cloud organization instead of a SonarQube Server (#552): every
	// request carries organization=<key>, the Server-only tasks are left
	// out of the plan and the bindings and new code periods are read
	// through their Cloud equivalents. See cloud_source.go.
	SourceOrganization string
	// RepositoryOwnerMap rewrites the owner of the GitHub repositories read
	// from a SonarQube Cloud source's project bindings (old owner → new
	// owner), for repositories transferred to another GitHub organization
	// since they were bound: SonarQube Cloud still reports the old owner,
	// and the target organization can only bind repositories it sees (#552).
	RepositoryOwnerMap map[string]string
	Debug              bool // Enable HTTP request/response logging via SDK debug transport
	// ProjectKeys, when non-empty, limits extraction to these project keys.
	// The /api/projects/search endpoint filters server-side, so only the
	// requested projects are fetched and all downstream per-project tasks
	// naturally scope to the same set.
	ProjectKeys []string
	// ProjectKey is the raw --project_key regexp pattern (or config-file
	// "project_key" value) before resolution. cmd/extract.go resolves it
	// into ProjectKeys via ResolveProjectKeys before calling RunExtract
	// (#536, mirrors #529's transfer-side flag).
	ProjectKey string
	// BranchRegexp, when non-empty, limits which branches of each project get
	// extracted (both the getBranches task's own written records and every
	// downstream per-branch task that fans out from them — issues, hotspots,
	// source, SCM, versions, history). Always compiled as a full-match regex
	// implicitly anchored with ^ and $ (mirrors ProjectKey/CompileProjectKeyPattern,
	// #529/#536). The project's main branch is always kept regardless of
	// whether it matches. Empty means "extract every branch" (#582).
	BranchRegexp string
	// PortfolioKeyRegexp / PortfolioNameRegexp, when non-empty, limit which
	// portfolios get extracted: the getPortfolios task writes only matching
	// portfolios, so getPortfolioDetails and getPortfolioProjects (which
	// iterate its output) follow. Implicitly anchored (^...$) like
	// ProjectKey. Mutually exclusive — RunExtract rejects setting both
	// (common.ErrPortfolioRegexpConflict). Applications are not portfolios
	// and are never filtered. Empty means every portfolio (#666).
	PortfolioKeyRegexp  string
	PortfolioNameRegexp string
	// GroupNameRegexp, when non-empty, limits which user groups get
	// extracted: only groups whose name matches are written by getGroups, and
	// getUserGroups follows since it fans out from getGroups. Always compiled
	// as a full-match regex implicitly anchored with ^ and $ (same as
	// BranchRegexp). The built-in "Anyone" pseudo-group is always kept.
	// Empty means "extract every group" (#669).
	GroupNameRegexp string
	// PermissionTemplateRegexp, when non-empty, limits extraction to the
	// permission templates whose name matches (and so the group/user
	// permissions of those templates only). Always compiled as a full-match
	// regex implicitly anchored with ^ and $, like ProjectKey. Lets large
	// instances migrate templates in slices. Empty means "extract every
	// template" (#665).
	PermissionTemplateRegexp string
	// Objects, when non-nil, limits extraction to the selected object
	// categories (settings, permission_templates, quality_profiles,
	// quality_gates, projects, portfolios, groups, license_profiles —
	// aliases qp/qg/pt/lp). nil means "everything" — same semantics as
	// common.ParseObjects's empty-input contract (#536).
	Objects map[string]bool
	// objectsRaw carries the raw --objects / config-file "objects" values
	// from LoadExtractConfigFile's parsing step through to the
	// common.ParseObjects call that fills in Objects, so parsing logic
	// lives in one place (config_file.go) instead of being duplicated
	// between the config-file loader and cmd/extract.go's CLI handling.
	// Cleared once Objects is populated; not meant to be read afterward.
	objectsRaw []string
	// resumedPartial is set by restoreResumeScope when the run resumes an
	// extract recorded as partial, so the resumed extract stays partial
	// whatever flags it was resumed with (#666).
	resumedPartial bool
	// ProgressCallback, when set, is invoked with the same run-wide
	// percent/ETA snapshot as the #520 log line, on every tick and once
	// more at completion. Nil for CLI callers (go/cmd/extract.go); the
	// GUI wizard sets it to drive a progress bar (#519).
	ProgressCallback func(percent float64, eta time.Duration, known bool)

	// MigrateHistory opts into the project-history migration PoC (#554):
	// walk each project+branch's SonarQube Server analysis history and
	// extract a bounded set of historical (date, project-level measures)
	// snapshots, so the migrate phase can replay them as separate,
	// backdated analyses on the target. Defaults to false — when unset,
	// getProjectAnalysisHistory makes zero extra API calls and behavior is
	// unchanged from before this feature existed.
	MigrateHistory bool
	// HistoryMaxPoints bounds how many historical snapshots are selected
	// per project+branch when MigrateHistory is set. <=0 means no cap —
	// which is also the default (accuracy over speed: an unbounded,
	// unrequested run should still capture every real historical point
	// rather than silently sampling a subset).
	HistoryMaxPoints int
	// HistoryMinIntervalDays is the minimum spacing, in days, enforced
	// between two selected historical snapshots. HistoryUnset resolves to
	// the default (0) in applyDefaults; 0 — whether defaulted or passed
	// explicitly — means "no spacing rule, take every analysis".
	HistoryMinIntervalDays int

	// BranchAnalyzedAfter is the raw --branch_analyzed_after value (or the
	// config file's resolved branch_analyzed_after / source.branch_analyzed_after),
	// in YYYY-MM-DD form. "" means unset — no filter, every branch is
	// selected (current behavior). #583.
	BranchAnalyzedAfter string
}

// Executor is the runtime context passed to every task function.
type Executor struct {
	Raw           *RawClient
	Store         *DataStore
	ServerURL     string
	Edition       Edition
	Version       common.Version
	Sem           chan struct{}
	Logger        *slog.Logger
	ProjectKeys   []string        // non-empty → limit extraction to these project keys
	SkipIssueSync bool            // drop additionalFields=_all + hotspot detail enrichment. #398.
	Progress      *common.Tracker // run-wide progress/ETA estimator (#520)

	// BranchRe is the compiled form of ExtractConfig.BranchRegexp, or nil
	// when unset (meaning "no branch filtering"). #582.
	BranchRe *regexp.Regexp

	// PortfolioFilter is the compiled form of ExtractConfig.PortfolioKeyRegexp
	// / PortfolioNameRegexp. Nil (or inactive) means no portfolio filtering. #666.
	PortfolioFilter *common.PortfolioFilter
	// GroupRe is the compiled form of ExtractConfig.GroupNameRegexp, or nil
	// when unset (meaning "no group filtering"). #669.
	GroupRe *regexp.Regexp
	// PermissionTemplateRe is the compiled form of
	// ExtractConfig.PermissionTemplateRegexp, or nil when unset. #665.
	PermissionTemplateRe *regexp.Regexp

	// Truncation collects every truncated API response observed during
	// the run, for the end-of-run console block and the
	// extract_truncation.json artefact the migration report reads
	// (#574). Nil-safe on every method, so hand-built executors (tests,
	// and anything that does not go through RunExtract) need no change
	// and simply record nothing.
	Truncation *TruncationTracker

	// MigrateHistory / HistoryMaxPoints / HistoryMinIntervalDays — see
	// ExtractConfig. #554.
	MigrateHistory         bool
	HistoryMaxPoints       int
	HistoryMinIntervalDays int

	// BranchAnalyzedAfter — see ExtractConfig. nil means unset: no filter,
	// every branch is selected. #583.
	BranchAnalyzedAfter *time.Time

	// RepositoryOwnerMap — see ExtractConfig. Only read on a SonarQube
	// Cloud source (#552).
	RepositoryOwnerMap map[string]string

	mu              sync.Mutex
	skippedProjects map[string]bool

	// failedProjects are the projects a per-project request failed for
	// after every retry (see recordProjectFailure). They are skipped for
	// the rest of the run like skippedProjects, and written to
	// common.FailedProjectsFileName so structure leaves them out of the
	// migration. failStreak counts per-project failures since the last
	// per-project success.
	failedProjects map[string]common.FailedProject
	failStreak     atomic.Int32

	// streakKeys are the projects that failed in the current run of
	// failures, and doneInStreak the tasks that finished during it. When
	// the run stops on maxConsecutiveProjectFailures they are taken back
	// (see endOutage). outage is set then, so no task is recorded as
	// finished afterwards. All three are guarded by mu.
	streakKeys   []string
	doneInStreak []string
	outage       bool

	// mqrMode caches whether the source server is configured in MQR
	// (Multi-Quality Rule) mode, probed lazily the first time the
	// issue-search facet-slicing cascade needs it (#630, see
	// IsMQRMode in slice_facets.go) — nil means "not yet probed". The
	// setting is instance-wide, so every project's slicer shares one
	// probe instead of asking again per atomic second.
	mqrMode   *bool
	mqrModeMu sync.Mutex
}

// RecordSkipped marks a project as skipped due to insufficient privileges.
//
// On a SonarQube Cloud source (EditionCloud) it does not: a member who can
// browse a project but not administer it gets 404 "Project doesn't exist"
// from admin-only project endpoints such as api/permissions/groups, and
// skipping the project there would drop its source code and issues, which
// the member can read. The admin-only data is still left out by the request
// that failed.
func (e *Executor) RecordSkipped(projectKey string) {
	if e.Edition == EditionCloud {
		e.Logger.Debug("project kept: SonarQube Cloud source, admin-only data unreadable",
			"project", projectKey)
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.skippedProjects == nil {
		e.skippedProjects = make(map[string]bool)
	}
	e.skippedProjects[projectKey] = true
}

// IsSkipped returns true if the project has been marked as skipped, for
// insufficient privileges or after a failed request.
func (e *Executor) IsSkipped(projectKey string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, failed := e.failedProjects[projectKey]
	return e.skippedProjects[projectKey] || failed
}

// maxConsecutiveProjectFailures is how many per-project failures in a
// row, with no per-project success between them, stop the extract. One
// slow or failing project is skipped so the run can finish; this many in
// a row means the server or the network is down, and skipping every
// remaining project would only produce an empty migration. A variable so
// tests can lower it.
var maxConsecutiveProjectFailures = int32(25)

// recordProjectFailure skips projectKey for the rest of the run after a
// request for it in taskName failed with err, and returns how many
// projects in a row have now failed. A project counts once: a second
// failure of a project already skipped, from a request that was in
// flight in another task, neither replaces its first one nor adds to the
// count, and isNew is false for it.
func (e *Executor) recordProjectFailure(projectKey, taskName string, err error) (streak int32, isNew bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, seen := e.failedProjects[projectKey]; seen {
		return e.failStreak.Load(), false
	}
	if e.failedProjects == nil {
		e.failedProjects = make(map[string]common.FailedProject)
	}
	e.failedProjects[projectKey] = common.FailedProject{Key: projectKey, Task: taskName, Error: err.Error()}
	e.streakKeys = append(e.streakKeys, projectKey)
	return e.failStreak.Add(1), true
}

// recordProjectSuccess ends a run of per-project failures. The projects
// that failed in it stay skipped: the server answered in between, so
// their failure was their own.
func (e *Executor) recordProjectSuccess() {
	if e.failStreak.Load() == 0 {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.streakKeys, e.doneInStreak = nil, nil
	e.failStreak.Store(0)
}

// endOutage is called when maxConsecutiveProjectFailures projects have
// failed in a row and the run is about to stop: the server or the
// network is down, so those failures say nothing about the projects. It
// takes them back, so they are not written to the failed projects list
// and a resumed run extracts them, and it clears the done marker of every
// task that finished during the run of failures, which may have skipped
// some of them, so a resumed run does those tasks again. From here on no
// task is recorded as finished.
func (e *Executor) endOutage() error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.outage = true
	for _, key := range e.streakKeys {
		delete(e.failedProjects, key)
	}
	var errs []error
	for _, task := range e.doneInStreak {
		errs = append(errs, e.Store.ClearDone(task))
	}
	e.streakKeys, e.doneInStreak = nil, nil
	return errors.Join(errs...)
}

// markTaskDone records that a task finished, on disk (see
// DataStore.MarkDone), unless the run is stopping on an outage. A task
// that finishes during a run of failures is noted, so endOutage can take
// it back.
func (e *Executor) markTaskDone(name string) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.outage {
		return nil
	}
	if err := e.Store.MarkDone(name); err != nil {
		return err
	}
	if e.failStreak.Load() > 0 {
		e.doneInStreak = append(e.doneInStreak, name)
	}
	return nil
}

// FailedProjects returns the projects skipped after a failed request,
// sorted by key.
func (e *Executor) FailedProjects() []common.FailedProject {
	e.mu.Lock()
	defer e.mu.Unlock()
	list := make([]common.FailedProject, 0, len(e.failedProjects))
	for _, fp := range e.failedProjects {
		list = append(list, fp)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	return list
}

// restoreFailedProjects takes back the projects an earlier attempt of
// this extract skipped, so a resumed run keeps skipping them. Their data
// is missing from the tasks that finished before, so trying them again
// in the tasks still to run would only give them part of their data.
func (e *Executor) restoreFailedProjects(list []common.FailedProject) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, fp := range list {
		if e.failedProjects == nil {
			e.failedProjects = make(map[string]common.FailedProject)
		}
		e.failedProjects[fp.Key] = fp
	}
}

// SkippedProjectKeys returns a sorted list of project keys that were skipped.
func (e *Executor) SkippedProjectKeys() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	keys := make([]string, 0, len(e.skippedProjects))
	for k := range e.skippedProjects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// RunExtract is the main entry point for the extract command.
// It returns the list of project keys that were skipped due to insufficient privileges.
func RunExtract(ctx context.Context, cfg ExtractConfig) ([]string, error) {
	cfg.applyDefaults()
	restoreResumeScope(&cfg, slog.Default())

	// #666: reject a conflicting/invalid portfolio regexp pair before any
	// network call.
	portfolioFilter, err := common.NewPortfolioFilter(cfg.PortfolioKeyRegexp, cfg.PortfolioNameRegexp)
	if err != nil {
		return nil, err
	}

	cmdStart := time.Now()
	// End-of-command timing line (#311) — defer so it fires on every
	// exit path. Logger is slog.Default() so initClient failures
	// before any per-run logger install still surface the duration.
	defer common.LogCommandDuration(slog.Default(), "extract", cmdStart)

	client, raw, version, edition, err := initClient(ctx, cfg)
	if err != nil {
		return nil, err
	}

	extractID, extractDir, err := prepareExtractDir(cfg)
	if err != nil {
		return nil, err
	}

	registry, plan, targets, err := buildPlan(cfg, edition)
	if err != nil {
		return nil, err
	}

	meta := extractMeta{
		Plan: plan, RunID: extractID, Version: version,
		Edition: edition, URL: cfg.URL, Targets: targets, Registry: registry,
		// A run limited to some objects, projects portfolios or permission templates is a partial
		// extract: readers merge it onto the latest full extract instead of
		// replacing it (#664, #666).
		Partial:             isPartialExtract(cfg),
		ProjectKeys:         cfg.ProjectKeys,
		Objects:             sortedObjects(cfg.Objects),
		PortfolioKeyRegexp:  cfg.PortfolioKeyRegexp,
		PortfolioNameRegexp: cfg.PortfolioNameRegexp,
		GroupNameRegexp:     cfg.GroupNameRegexp,
		// #665
		PermissionTemplateRegexp: cfg.PermissionTemplateRegexp,
	}
	if err := writeMetadataFile(extractDir, meta); err != nil {
		return nil, err
	}

	store := NewDataStore(extractDir)
	plan, failedBefore, err := prepareResume(plan, store, extractDir)
	if err != nil {
		return nil, err
	}

	executor := newExecutor(raw, store, client.BaseURL(), edition, version, cfg.Concurrency)
	executor.ProjectKeys = cfg.ProjectKeys
	executor.SkipIssueSync = cfg.SkipIssueSync
	executor.MigrateHistory = cfg.MigrateHistory
	executor.HistoryMaxPoints = cfg.HistoryMaxPoints
	executor.HistoryMinIntervalDays = cfg.HistoryMinIntervalDays
	executor.RepositoryOwnerMap = cfg.RepositoryOwnerMap
	executor.restoreFailedProjects(failedBefore)

	if cfg.BranchRegexp != "" {
		branchRe, err := CompileProjectKeyPattern(cfg.BranchRegexp)
		if err != nil {
			return nil, fmt.Errorf("invalid branch regexp pattern %q: %w", cfg.BranchRegexp, err)
		}
		executor.BranchRe = branchRe
	}
	if cfg.GroupNameRegexp != "" {
		groupRe, err := CompileProjectKeyPattern(cfg.GroupNameRegexp)
		if err != nil {
			return nil, fmt.Errorf("invalid group name regexp pattern %q: %w", cfg.GroupNameRegexp, err)
		}
		executor.GroupRe = groupRe
	}
	if cfg.PermissionTemplateRegexp != "" {
		ptRe, err := CompileProjectKeyPattern(cfg.PermissionTemplateRegexp)
		if err != nil {
			return nil, fmt.Errorf("invalid permission template regexp pattern %q: %w", cfg.PermissionTemplateRegexp, err)
		}
		executor.PermissionTemplateRe = ptRe
	}
	// Defensive re-validation (#583): cmd/extract.go already validates
	// --branch_analyzed_after before calling RunExtract, but this entry
	// point also serves direct callers (e.g. the GUI wizard) that may not.
	branchAnalyzedAfter, err := common.ParseBranchAnalyzedAfter(cfg.BranchAnalyzedAfter)
	if err != nil {
		return nil, err
	}
	executor.BranchAnalyzedAfter = branchAnalyzedAfter
	executor.PortfolioFilter = portfolioFilter

	// Truncation tracking (#574). The observer is installed on the raw
	// client — one installation covering all of its call sites,
	// including the ones nobody remembers to wire — and it is installed
	// HERE, before any task can run: a record produced by a task that
	// started first would otherwise be dropped, and the failure mode of
	// installing it late is the feature being dead in production while
	// every unit test stays green.
	executor.Truncation = NewTruncationTracker()
	raw.SetTruncationObserver(executor.Truncation.Record)

	// Overall progress/ETA logging (#520) — every 10s for the duration of
	// the run, stopped once phases finish (success or error).
	executor.Progress = common.NewTracker(executor.Logger, plan, common.ExpectedTaskDuration)
	executor.Progress.OnUpdate(cfg.ProgressCallback)
	executor.Progress.Start(ctx, 10*time.Second)
	defer executor.Progress.Stop()

	phaseErr := executePhases(ctx, executor, plan, registry, store)
	// Flushed on both exits: the truncation a completed phase recorded
	// is real whether or not a later phase then failed, and the tracker
	// is the only place it exists until the artefact is written (#574).
	flushTruncation(extractDir, executor.Truncation, executor.Logger)
	phaseErr = keepFailedProjects(extractDir, executor, phaseErr)
	if phaseErr != nil {
		return nil, phaseErr
	}
	executor.Progress.Stop() // silence the ticker before the closing line
	executor.Progress.LogFinal()

	// Before the success banner, not after it: printing in place here
	// rather than widening RunExtract's return gives all of its callers
	// (extract, transfer, sync_issues, the wizard) the same warning.
	PrintTruncationBlock(os.Stderr, executor.Truncation.State())
	PrintFailedProjectsBlock(os.Stderr, executor.FailedProjects())

	fmt.Printf("%s %s - Extract Complete: %s\n", smtver.ToolName, smtver.Version, extractID)
	return executor.SkippedProjectKeys(), nil
}

func initClient(ctx context.Context, cfg ExtractConfig) (*sqapi.Client, *RawClient, common.Version, Edition, error) {
	if cfg.isCloudSource() {
		return initCloudSourceClient(ctx, cfg)
	}
	opts := baseSDKOptions(cfg)

	version, err := detectVersion(ctx, cfg)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("detecting server version: %w", err)
	}

	// The SDK still picks Bearer vs Basic auth from a float; major.minor
	// is sufficient for that gate (10.x+ = Bearer).
	client := sqapi.NewServerClient(cfg.URL, cfg.Token, version.LegacyFloat(), opts...)
	if client.CertErr() != nil {
		return nil, nil, nil, "", fmt.Errorf("certificate error: %w", client.CertErr())
	}

	// Shared, so page sizes the --project_key_regexp pre-flight
	// (ListAllProjectKeys) learned carry over to the run that follows.
	raw := common.NewSharedRawClient(client.HTTPClient(), client.BaseURL())
	edition, err := detectEdition(ctx, raw)
	if err != nil {
		return nil, nil, nil, "", fmt.Errorf("detecting edition: %w", err)
	}

	return client, raw, version, edition, nil
}

// ListAllProjectKeys connects to the source SonarQube Server and returns
// every project key visible to the token, unfiltered, across all pages.
// Used to resolve a --project_key regex pattern (#529) before the real,
// key-scoped extract run — the only call that should fan out across
// every matched project's per-project tasks. Reuses initClient, so this
// pre-flight call gets the same version detection, auth and mTLS
// handling as the real extract run.
func ListAllProjectKeys(ctx context.Context, cfg ExtractConfig) ([]string, error) {
	cfg.applyDefaults()
	_, raw, _, _, err := initClient(ctx, cfg)
	if err != nil {
		return nil, err
	}
	if cfg.isCloudSource() {
		// api/projects/search misses public projects on SonarQube Cloud.
		return listCloudProjectKeys(ctx, raw)
	}
	items, err := raw.GetPaginated(ctx, PaginatedOpts{
		Path:      "api/projects/search",
		ResultKey: "components",
	})
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(items))
	for _, item := range items {
		if k := common.ExtractField(item, "key"); k != "" {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func prepareExtractDir(cfg ExtractConfig) (string, string, error) {
	extractID := cfg.ExtractID
	if extractID == "" {
		extractID = common.GenerateRunID(cfg.ExportDirectory)
	}
	extractDir := filepath.Join(cfg.ExportDirectory, extractID)
	if err := os.MkdirAll(extractDir, 0o755); err != nil {
		return "", "", fmt.Errorf("creating extract dir: %w", err)
	}
	return extractID, extractDir, nil
}

func buildPlan(cfg ExtractConfig, edition Edition) (map[string]*TaskDef, [][]string, []string, error) {
	allDefs := RegisterAll()
	registry := BuildRegistry(allDefs)
	if edition == EditionCloud {
		registry = cloudSourceRegistry(registry)
	} else {
		registry = FilterByEdition(registry, edition)
	}

	var targets []string
	if cfg.IncludeProjectData {
		targets = TargetTasksWithProjectData(registry, cfg.TargetTask, cfg.ExtractType, cfg.Objects)
	} else {
		targets = TargetTasks(registry, cfg.TargetTask, cfg.ExtractType, cfg.Objects)
	}

	// #365 — issue-count queries migrate never reads: skip them when issues
	// or their sync are not migrated. An explicit target_task always wins.
	if cfg.TargetTask == "" && (cfg.SkipIssueSync || !cfg.IncludeProjectData) {
		targets = DropIssueCountTasks(targets)
	}

	var taskSet map[string]bool
	var excluded map[string]bool
	if cfg.Objects != nil {
		// An --objects filter is active: exclude cross-category
		// dependency edges too, so an excluded category's task doesn't
		// get pulled back in just because a selected task happens to
		// declare it as a dependency (#536).
		excluded = excludedExtractTasks(cfg.Objects)
		taskSet = ResolveDependenciesExcluding(targets, registry, excluded)
	} else {
		taskSet = ResolveDependencies(targets, registry)
	}
	if taskSet == nil {
		return nil, nil, nil, fmt.Errorf("cannot resolve dependencies for target tasks")
	}

	plan, err := PlanPhasesExcluding(taskSet, registry, excluded)
	if err != nil {
		return nil, nil, nil, err
	}
	return registry, plan, targets, nil
}

func newExecutor(raw *RawClient, store *DataStore, baseURL string, edition Edition, version common.Version, concurrency int) *Executor {
	// Delegate to slog.Default() so the global --debug persistent flag
	// (configured in cmd.root.PersistentPreRun) controls visibility of
	// e.Logger.Debug calls here. Hardcoding LevelInfo previously hid
	// every Debug entry the extract pipeline emits.
	return &Executor{
		Raw:       raw,
		Store:     store,
		ServerURL: baseURL,
		Edition:   edition,
		Version:   version,
		Sem:       make(chan struct{}, concurrency),
		Logger:    slog.Default(),
	}
}

func executePhases(ctx context.Context, executor *Executor, plan [][]string, registry map[string]*TaskDef, store *DataStore) error {
	for i, phase := range plan {
		executor.Logger.Info("starting phase", "phase", i+1, "tasks", len(phase))
		if err := runPhase(ctx, executor, phase, registry); err != nil {
			return fmt.Errorf("phase %d: %w", i+1, err)
		}
		for _, taskName := range phase {
			store.MarkComplete(taskName)
		}
	}
	return nil
}

func runPhase(ctx context.Context, e *Executor, taskNames []string, registry map[string]*TaskDef) error {
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(cap(e.Sem))
	for _, name := range taskNames {
		def := registry[name]
		e.Logger.Info("running task", "task", name)
		g.Go(func() error {
			taskStart := time.Now()
			// Marked here rather than before g.Go: the errgroup is
			// limited, so a task can sit queued well after the loop hands
			// it over. Stamping the start at hand-over makes the tracker
			// read queue wait as execution time, which both inflates the
			// duration MarkTaskComplete banks and distorts the in-flight
			// credit a queued-but-not-running task receives (#564).
			e.Progress.MarkTaskStarted(name)
			err := def.Run(ctx, e)
			// Per-task end-of-run timing line (#311), emitted on
			// both success and failure paths.
			common.LogTaskDuration(e.Logger, name, time.Since(taskStart))
			if err != nil {
				return fmt.Errorf("task %s: %w", name, err)
			}
			// On disk, so a resumed run knows this task finished even
			// when another task in the phase failed.
			if err := e.markTaskDone(name); err != nil {
				return err
			}
			e.Progress.MarkTaskComplete(name)
			return nil
		})
	}
	return g.Wait()
}

func (cfg *ExtractConfig) applyDefaults() {
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = 25
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 60
	}
	if cfg.ExportDirectory == "" {
		cfg.ExportDirectory = "/app/files/"
	}
	if cfg.ExtractType == "" {
		cfg.ExtractType = "all"
	}
	// #554 — only default the history bounds when the feature is actually
	// requested; an unused MigrateHistory=false run never touches these.
	if cfg.MigrateHistory {
		if cfg.HistoryMaxPoints <= 0 {
			cfg.HistoryMaxPoints = DefaultHistoryMaxPoints
		}
		// Unset is HistoryUnset (a negative sentinel), NOT 0: zero is a
		// meaningful, explicitly-requestable value here — "no spacing rule,
		// take every analysis" — so it must survive defaulting. Treating
		// <=0 as unset silently turned an explicit 0 into 30, which made
		// "give me everything" quietly mean "give me one point a month".
		if cfg.HistoryMinIntervalDays < 0 {
			cfg.HistoryMinIntervalDays = DefaultHistoryMinIntervalDays
		}
	}
	// Ensure trailing slash on URL.
	if cfg.URL != "" && cfg.URL[len(cfg.URL)-1] != '/' {
		cfg.URL += "/"
	}
}

// DefaultHistoryMaxPoints / DefaultHistoryMinIntervalDays are the PoC
// history-migration bounds (#554) applied when --migrate_history is set but
// --history_max_points / --history_min_interval_days are not: no cap, no
// minimum spacing — every real historical analysis becomes a candidate.
// Accuracy takes priority over migration speed here; a caller who wants a
// bounded, faster run opts into that explicitly via the two flags.
const (
	DefaultHistoryMaxPoints       = 0
	DefaultHistoryMinIntervalDays = 0
)

// HistoryUnset marks HistoryMinIntervalDays as "caller said nothing", so
// applyDefaults can substitute DefaultHistoryMinIntervalDays. It has to be a
// negative sentinel rather than 0 because 0 is itself a legal request ("no
// spacing rule"), and a JSON config file cannot distinguish an absent integer
// from an explicit 0.
const HistoryUnset = -1

func detectVersion(ctx context.Context, cfg ExtractConfig) (common.Version, error) {
	// Temporary client with version 10 (bearer auth) to fetch the raw
	// version string. Parsing into common.Version preserves all components
	// so 9.9.3 can be compared against 9.9.12 without precision loss.
	tmpClient := sqapi.NewServerClient(cfg.URL, cfg.Token, 10.0, baseSDKOptions(cfg)...)
	raw := NewRawClient(tmpClient.HTTPClient(), tmpClient.BaseURL())
	body, err := raw.GetRaw(ctx, "api/server/version", nil)
	if err != nil {
		return nil, err
	}
	v := common.ParseVersion(string(body))
	if v == nil {
		return nil, fmt.Errorf("could not parse server version %q", string(body))
	}
	return v, nil
}

// baseSDKOptions assembles the SDK option set shared by every extract API
// client: timeout, optional mTLS, optionally skipping TLS verification, and
// (when --debug is set) the HTTP request/response debug logger that surfaces
// every API call as a Debug slog entry.
func baseSDKOptions(cfg ExtractConfig) []sqapi.Option {
	opts := []sqapi.Option{sqapi.WithTimeout(cfg.Timeout)}
	if cfg.PEMFilePath != "" {
		opts = append(opts, sqapi.WithClientCert(cfg.PEMFilePath, cfg.KeyFilePath, cfg.CertPassword))
	}
	if cfg.Insecure {
		opts = append(opts, sqapi.WithInsecureSkipVerify())
	}
	if cfg.Debug {
		opts = append(opts, sqapi.WithDebugLogger(common.NewHTTPDebugLogger(slog.Default())))
	}
	return opts
}

func detectEdition(ctx context.Context, raw *RawClient) (Edition, error) {
	body, err := raw.Get(ctx, "api/system/info", nil)
	if err != nil {
		// /api/system/info requires admin; fall back to /api/navigation/global
		// which returns the same "edition" field without elevated privileges.
		if common.IsHTTPError(err, 403) {
			body, err = raw.Get(ctx, "api/navigation/global", nil)
			if err != nil {
				return EditionCommunity, err
			}
			return ParseEdition(body), nil
		}
		return EditionCommunity, err
	}
	return ParseEdition(body), nil
}

// extractMeta groups the parameters for writeMetadata. Version stays as
// the parsed tuple internally; it is downcast to a float in the on-disk
// JSON for backwards compatibility with reports written before #278.
type extractMeta struct {
	Plan     [][]string
	RunID    string
	Version  common.Version
	Edition  Edition
	URL      string
	Targets  []string
	Registry map[string]*TaskDef
	// Partial is true when the run was limited by --objects or a project
	// filter. ProjectKeys lists the projects it was limited to (#664).
	Partial     bool
	ProjectKeys []string
	// Objects and the portfolio regexps record the rest of the run's scope,
	// so resuming it with --extract_id alone extracts the same slice (#666).
	Objects             []string
	PortfolioKeyRegexp  string
	PortfolioNameRegexp string
	// GroupNameRegexp records the group slice (#669), like the portfolio regexps.
	GroupNameRegexp string
	// PermissionTemplateRegexp records the permission template slice (#665).
	PermissionTemplateRegexp string
}

func writeMetadataFile(dir string, m extractMeta) error {
	configs := make([]string, 0, len(m.Registry))
	for name := range m.Registry {
		configs = append(configs, name)
	}

	meta := map[string]any{
		"plan":              m.Plan,
		"version":           m.Version.LegacyFloat(),
		"version_string":    m.Version.String(),
		"edition":           string(m.Edition),
		"url":               m.URL,
		"target_tasks":      m.Targets,
		"available_configs": configs,
		"run_id":            m.RunID,
		"partial":           m.Partial,
	}
	if len(m.ProjectKeys) > 0 {
		meta["project_keys"] = m.ProjectKeys
	}
	if len(m.Objects) > 0 {
		meta["objects"] = m.Objects
	}
	if m.PortfolioKeyRegexp != "" {
		meta["portfolio_key_regexp"] = m.PortfolioKeyRegexp
	}
	if m.PortfolioNameRegexp != "" {
		meta["portfolio_name_regexp"] = m.PortfolioNameRegexp
	}
	if m.GroupNameRegexp != "" {
		meta["group_name_regexp"] = m.GroupNameRegexp
	}
	if m.PermissionTemplateRegexp != "" {
		meta["permission_template_regexp"] = m.PermissionTemplateRegexp
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "extract.json"), data, 0o644)
}

// prepareResume readies a run in an extract directory an earlier attempt
// may have used: it drops the tasks that attempt finished from plan (see
// filterCompleted) and returns the projects it skipped after a failed
// request, which this run keeps skipping.
func prepareResume(plan [][]string, store *DataStore, extractDir string) ([][]string, []common.FailedProject, error) {
	plan, err := filterCompleted(plan, store, slog.Default())
	if err != nil {
		return nil, nil, err
	}
	failed, err := common.ReadFailedProjects(extractDir)
	if err != nil {
		return nil, nil, err
	}
	return plan, failed, nil
}

// keepFailedProjects writes the projects this run skipped after a failed
// request to the extract directory, on both exits: a resumed run must
// keep skipping the projects this attempt left incomplete. It returns
// phaseErr, or the write error when the phases succeeded.
func keepFailedProjects(extractDir string, e *Executor, phaseErr error) error {
	err := common.WriteFailedProjects(extractDir, e.FailedProjects())
	if err == nil {
		return phaseErr
	}
	e.Logger.Error("writing the failed projects list", "err", err)
	if phaseErr != nil {
		return phaseErr
	}
	return err
}

// filterCompleted drops from plan the tasks an earlier attempt of this
// extract finished, so a resumed run does not repeat them. A task counts
// as finished only when MarkDone recorded it: a task that was cut off
// part-way also left a directory, and treating that as finished used to
// skip the rest of its work without a word. The partial output of such a
// task is deleted and the task runs again from the start. An extract
// written before the marker existed has none, so all of its tasks run
// again: slower, but never silently incomplete.
func filterCompleted(plan [][]string, store *DataStore, logger *slog.Logger) ([][]string, error) {
	var filtered [][]string
	var rerun []string
	for _, phase := range plan {
		fp, discarded, err := tasksToRun(phase, store)
		if err != nil {
			return nil, err
		}
		rerun = append(rerun, discarded...)
		if len(fp) > 0 {
			filtered = append(filtered, fp)
		}
	}
	if len(rerun) > 0 {
		logger.Warn("resuming: these tasks did not finish in the earlier attempt and run again from the start",
			"tasks", strings.Join(rerun, ","))
	}
	return filtered, nil
}

// tasksToRun returns the tasks of phase that are not done, and those of
// them whose partial output it deleted.
func tasksToRun(phase []string, store *DataStore) (run, discarded []string, err error) {
	for _, task := range phase {
		if store.IsDone(task) {
			continue
		}
		gone, err := store.DiscardUnfinished(task)
		if err != nil {
			return nil, nil, err
		}
		if gone {
			discarded = append(discarded, task)
		}
		run = append(run, task)
	}
	return run, discarded, nil
}

// isPartialExtract reports whether cfg limits the run to some objects,
// projects, portfolios, groups or permission templates (#664, #666, #669, #665).
func isPartialExtract(cfg ExtractConfig) bool {
	return cfg.resumedPartial || hasScope(cfg)
}

// hasScope reports whether cfg's own flags limit the run.
func hasScope(cfg ExtractConfig) bool {
	return cfg.Objects != nil || len(cfg.ProjectKeys) > 0 || cfg.ProjectKey != "" ||
		cfg.PortfolioKeyRegexp != "" || cfg.PortfolioNameRegexp != "" ||
		cfg.GroupNameRegexp != "" || cfg.PermissionTemplateRegexp != ""
}
