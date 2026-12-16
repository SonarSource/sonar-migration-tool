// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/scanreport"
	pb "github.com/sonar-solutions/sonar-migration-tool/internal/scanreport/proto"
	"github.com/sonar-solutions/sq-api-go/types"
	"golang.org/x/sync/errgroup"
)

func projectDataTasks() []TaskDef {
	return []TaskDef{
		{
			Name:         "importProjectData",
			Editions:     common.AllEditions,
			Dependencies: []string{"createProjects", "setProjectProfiles"},
			Run:          runImportProjectData,
		},
	}
}

func runImportProjectData(ctx context.Context, e *Executor) error {
	projects, err := e.Store.ReadAll("createProjects")
	if err != nil {
		return fmt.Errorf("importProjectData: reading createProjects: %w", err)
	}

	// Process projects org-by-org, alphabetical within each org (#326),
	// so the per-project log stream reflects predictable progress.
	sortMigrateItems("importProjectData", projects)

	w, err := e.Store.Writer("importProjectData")
	if err != nil {
		return err
	}

	completed := loadCompletedBranches(e.Store)
	counter := TaskCounterFromContext(ctx)

	e.Logger.Info("starting task", "task", "importProjectData", "items", len(projects))
	prog := common.NewProgressLogger(e.Logger, "importProjectData", len(projects))
	e.Progress.Registry().Register("importProjectData", prog)

	// A plain errgroup.SetLimit here would freeze at whatever the limiter's
	// Current() happens to be right now for this task's entire run — which
	// can be tens of minutes for a large instance — silently ignoring every
	// later recalculation (#573). DynamicGate re-reads Current() on each
	// admission instead.
	//
	// Bounded by CEPollConcurrencyLimiter, NOT ConcurrencyLimiter: a
	// project's gate slot here is held across build -> submit -> PollCETask
	// for every one of its branches (and, when enabled, the #554 history
	// replay nested inside that same slot) — minutes of mostly sleeping
	// between cheap polls, not one HTTP call's round-trip time. Sizing that
	// off observed call latency (what ConcurrencyLimiter does) sees only
	// the fast polls and drastically under-provisions concurrency; see
	// pollBoundConcurrency's doc comment in concurrency.go.
	gate := NewDynamicGate(importProjectDataGateLimiter(e))
	g, gCtx := errgroup.WithContext(ctx)

	var admitErr error
	for _, proj := range projects {
		if isFailedMigrateRecord(proj) {
			continue
		}
		cloudKey := extractField(proj, "cloud_project_key")
		orgKey := extractField(proj, "sonarcloud_org_key")
		serverURL := extractField(proj, "server_url")
		serverKey := extractField(proj, "key")

		if cloudKey == "" || orgKey == "" {
			continue
		}

		e.Logger.Debug("importing project data", "project", cloudKey)

		if err := gate.Acquire(gCtx); err != nil {
			admitErr = err
			break
		}
		g.Go(func() error {
			defer gate.Release()
			return importProjectDataOne(gCtx, e, proj, cloudKey, serverURL, serverKey, completed, w, counter, prog)
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	if admitErr != nil {
		return admitErr
	}
	// A cancellation that lands after the loop admitted every project leaves
	// admitErr nil, and g.Wait() nil too, because importProjectDataOne records
	// per-project outcomes rather than returning them. Reporting success there
	// lets migrate.go start the NEXT phase on an already-cancelled context,
	// where syncIssueMetadata and syncHotspotMetadata create their task
	// directories before their first ctx check, fail immediately, and are then
	// dropped by filterCompleted's directory-exists gate on the next --run_id
	// resume. With no sync tasks in the plan at all, the run instead prints
	// "Migration Complete" and exits 0 on an interrupted migration.
	//
	// Note this task itself is never skipped by resume: filterCompleted
	// exempts importProjectData (#393), and it redoes its own work per
	// (project, branch) via loadCompletedBranches.
	return ctx.Err()
}

// importProjectDataGateLimiter picks the limiter that bounds
// runImportProjectData's outer per-project gate: CEPollConcurrencyLimiter
// when set, falling back to ConcurrencyLimiter otherwise (test fixtures,
// and any other caller that never wires the former).
func importProjectDataGateLimiter(e *Executor) *ConcurrencyLimiter {
	if e.CEPollConcurrencyLimiter != nil {
		return e.CEPollConcurrencyLimiter
	}
	return e.ConcurrencyLimiter
}

// resolveProjectBranches builds the final list of branches to import for
// one project: collect from the source (defaulting to a synthetic main
// branch when extract has no branch data), sort main first, apply the
// glob exclude filter, the --branch_regexp include filter (#582), and
// --branch_analyzed_after (#583) — logging a warning when the date filter
// force-includes main — then enforce the hard per-project branch cap
// (#584) on whatever survives those filters, recording any branches the
// cap drops so the migration report can name them. Each stage
// independently guarantees main survives it, so chaining them this way
// still always leaves main in.
func resolveProjectBranches(e *Executor, w *common.ChunkWriter, cloudKey, serverURL, serverKey string) []branchInfo {
	sqBranches := collectBranchInfo(e, serverURL, serverKey)
	if len(sqBranches) == 0 {
		sqBranches = []branchInfo{{Name: "main", IsMain: true}}
	}
	sortBranchesMainFirst(sqBranches)
	sqBranches = filterBranches(sqBranches, e.ExcludeBranches)
	sqBranches = filterBranchesByRegexp(sqBranches, e.BranchRe)

	var forcedMain string
	var forcedMainDate time.Time
	sqBranches, forcedMain, forcedMainDate = filterBranchesByAnalyzedAfter(sqBranches, e.BranchAnalyzedAfter)
	if forcedMain != "" {
		e.Logger.Warn(common.ForcedMainBranchLogMessage,
			"project", cloudKey, "branch", forcedMain,
			"analysisDate", forcedMainDate, "cutoff", e.BranchAnalyzedAfter)
	}

	var dropped []branchInfo
	sqBranches, dropped = capBranches(sqBranches, MaxBranchesPerProject)
	for _, d := range dropped {
		recordBranchLimitSkip(w, cloudKey, d.Name)
	}
	if e.UseSLBForReferenceBranchNewCode {
		// #655 — decided on the final branch list, after every filter and cap.
		markShortLivedBranches(sqBranches, referenceBranchNCDBranches(e, serverURL, serverKey, sqBranches))
	}
	return sqBranches
}

// importProjectDataOne imports project data for a single project's branches.
// Split out of runImportProjectData so the per-project work (branch
// discovery, the #583 analyzed-after filter, and outcome recording) isn't
// nested inside the fan-out loop and goroutine.
func importProjectDataOne(ctx context.Context, e *Executor, proj json.RawMessage, cloudKey, serverURL, serverKey string,
	completed map[string]bool, w *common.ChunkWriter, counter *TaskCounter, prog *common.ProgressLogger) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}

	sqBranches := resolveProjectBranches(e, w, cloudKey, serverURL, serverKey)

	// One list call per project: it yields both the target's main
	// branch name and, for #588, the analysis date the target
	// already holds for each branch.
	scBranches := fetchTargetBranches(ctx, e, cloudKey)

	// #474 — a rejected report used to be a Warn that left the task
	// summary reporting nothing at all, so a transfer that migrated
	// zero issues and zero branches still looked clean.
	recordImportOutcome(e, counter, cloudKey,
		importProjectBranches(ctx, e, proj, sqBranches, scBranches, completed, w))
	prog.Increment()
	return nil
}

// fetchTargetBranches lists the project's branches on SonarCloud. Returns nil
// when the Cloud client is unavailable or the call fails; both callers treat an
// unknown target as "nothing is there yet", which is the safe default for the
// main-branch-name lookup and for the up-to-date check in importAndRecordBranch.
func fetchTargetBranches(ctx context.Context, e *Executor, cloudKey string) []types.Branch {
	if e.Cloud == nil || e.Cloud.Branches == nil {
		return nil
	}
	scBranches, err := e.Cloud.Branches.List(ctx, cloudKey)
	if err != nil {
		e.Logger.Warn("failed to fetch SC branches, using SQ branch names", "project", cloudKey, "err", err)
		return nil
	}
	return scBranches
}

// mainBranchName returns the main branch's name in a SonarCloud branch list,
// or "" when the list carries no main branch.
func mainBranchName(branches []types.Branch) string {
	for _, b := range branches {
		if b.IsMain {
			return b.Name
		}
	}
	return ""
}

// targetAnalysisDates maps each SonarCloud branch name to the date of the
// analysis the target already holds for it. Branches with no analysis yet, or
// with a date in a layout parseISODate does not recognise, are left out — an
// absent entry reads as "never analyzed on the target".
func targetAnalysisDates(branches []types.Branch) map[string]time.Time {
	if len(branches) == 0 {
		return nil
	}
	dates := make(map[string]time.Time, len(branches))
	for _, b := range branches {
		if d := parseISODate(b.AnalysisDate); !d.IsZero() {
			dates[b.Name] = d
		}
	}
	return dates
}

// fetchSCMainBranch queries SonarCloud for the main branch name of a project.
// Returns empty string if unavailable.
func fetchSCMainBranch(ctx context.Context, e *Executor, cloudKey string) string {
	return mainBranchName(fetchTargetBranches(ctx, e, cloudKey))
}

// renameSCMainBranchToSource renames the project's SonarCloud main branch to
// the source project's main branch name (#428). SonarCloud always creates the
// first/main branch under its own default name (typically "master"), so unless
// the source main branch already carries that name its name would be lost.
// No-op when the Cloud client is unavailable, the source name is empty, the
// current main name can't be determined, or it already matches. A rename
// failure is logged but not fatal — the branch content has already migrated.
func renameSCMainBranchToSource(ctx context.Context, e *Executor, cloudKey, sourceMainName string) {
	if e.Cloud == nil || e.Cloud.Branches == nil || sourceMainName == "" {
		return
	}
	current := fetchSCMainBranch(ctx, e, cloudKey)
	if current == "" || current == sourceMainName {
		return
	}
	if err := e.Cloud.Branches.Rename(ctx, cloudKey, sourceMainName); err != nil {
		logAPIWarn(e.Logger, "failed to rename SonarCloud main branch to match source", err,
			"project", cloudKey, "from", current, "to", sourceMainName)
		return
	}
	e.Logger.Info("renamed SonarCloud main branch to match source",
		"project", cloudKey, "from", current, "to", sourceMainName)
}

// importProjectBranches imports project data for every branch of one project.
// Main branch is imported first; if it fails, remaining branches are skipped.
func importProjectBranches(ctx context.Context, e *Executor, proj json.RawMessage,
	sqBranches []branchInfo, scBranches []types.Branch, completed map[string]bool, w *common.ChunkWriter) error {

	cloudKey := extractField(proj, "cloud_project_key")
	orgKey := extractField(proj, "sonarcloud_org_key")
	serverURL := extractField(proj, "server_url")
	serverKey := extractField(proj, "key")

	scMainBranch := mainBranchName(scBranches)

	bctx := branchImportContext{
		CloudKey:            cloudKey,
		OrgKey:              orgKey,
		ServerURL:           serverURL,
		ServerKey:           serverKey,
		SCMainBranch:        scMainBranch,
		TargetAnalysisDates: targetAnalysisDates(scBranches),
		Completed:           completed,
		Writer:              w,
	}

	var mainBranch *branchInfo
	var nonMainBranches []branchInfo
	for i := range sqBranches {
		if sqBranches[i].IsMain {
			mainBranch = &sqBranches[i]
		} else {
			nonMainBranches = append(nonMainBranches, sqBranches[i])
		}
	}

	// Non-main (long-lived) branches must point their reference/merge branch
	// (scanner-report metadata field 11) at the project's MAIN branch — not at
	// themselves. On a branch's first analysis the SonarCloud CE copies issues
	// from the reference branch; a self-reference (the previous default) makes
	// that issue-sync step abort with the opaque "issue whilst processing the
	// report" error. This mirrors the real scanner, which sets
	// merge_branch_name = the reference branch. The main branch is unaffected:
	// it sends no branch characteristic, so the CE ignores its reference field.
	bctx.MainTargetName = resolveMainTargetName(scMainBranch, mainBranch)

	// Phase 1: import main branch (blocking gate).
	if mainBranch != nil {
		if err := gatedImportAndRecordBranch(ctx, e, bctx, *mainBranch); err != nil {
			e.Logger.Warn("main branch not imported, skipping remaining branches",
				"project", cloudKey, "err", err)
			return recordPhase1Skips(w, cloudKey, nonMainBranches, ctx.Err() != nil, err)
		}
		// #428 — SonarCloud creates the project's main branch under its own
		// default name (typically "master"), discarding the source main branch
		// name. Rename it to match the source now — BEFORE the non-main branches
		// are imported, because they reference the main branch as their merge
		// branch (bctx.MainTargetName == the source main name) and because the
		// rename frees the old default name in case a non-main branch uses it
		// (e.g. a source "master" branch when "develop" is the main branch).
		renameSCMainBranchToSource(ctx, e, cloudKey, mainBranch.Name)
	}

	// #655 — keep the project's long-lived branch pattern from matching the
	// branches that must migrate as short-lived, for the whole of Phase 2
	// (importBranch waits for each branch's CE task), then put it back.
	var slbNames []string
	for _, b := range nonMainBranches {
		if b.ShortLived {
			slbNames = append(slbNames, b.Name)
		}
	}
	defer shortLivedPatternGuard(ctx, e, cloudKey, slbNames)()
	for _, name := range dropLongLivedBeforeShort(ctx, e, cloudKey, scBranches, nonMainBranches, bctx.Completed) {
		// Gone from the target: it must not look "up to date" any more.
		delete(bctx.TargetAnalysisDates, name)
	}

	// Phase 2: import non-main branches in parallel.
	//
	// Safe to fan out only because Phase 1 above is a hard barrier. Main
	// must be fully imported and renamed (#428) before any non-main branch
	// is submitted: a non-main report carries branch characteristics that
	// the CE rejects until a main analysis anchors the project, and
	// PreCreateAnalysis points targetBranchName at bctx.MainTargetName,
	// which only resolves on the target after renameSCMainBranchToSource.
	//
	// Nothing else is shared-mutable across branches: bctx is passed BY
	// VALUE, both of its maps are read-only once built (Completed after
	// loadCompletedBranches, TargetAnalysisDates after the
	// targetAnalysisDates call above), and ChunkWriter is documented
	// thread-safe (it hands each writer its own results.N.jsonl via atomic
	// indexing). Per-branch outcomes are
	// recorded independently inside importAndRecordBranch, so — exactly as
	// when this loop was sequential — a non-main failure is logged against
	// that branch and never fails the project.
	//
	// Bounded by the run-wide e.BranchGate, not a per-project limit: see
	// Executor.BranchGate for why the bound has to be global.
	// Both bail-outs below record a row rather than dropping the branch. The
	// migration report is assembled purely by enumerating this store, with no
	// pass that reconciles it against the branch list, so an unattempted
	// branch that writes nothing simply vanishes from the report — and a
	// project whose rows ALL vanish has no project-data rows at all, which
	// attachProjectData reads as nothing-to-flag and renders as Succeeded.
	g, gCtx := errgroup.WithContext(ctx)
	for _, branch := range nonMainBranches {
		if err := e.BranchGate.Acquire(gCtx); err != nil {
			recordBranchCancelled(w, cloudKey, branch.Name)
			continue
		}
		g.Go(func() error {
			defer e.BranchGate.Release()
			if gCtx.Err() != nil {
				recordBranchCancelled(w, cloudKey, branch.Name)
				return nil
			}
			_ = importAndRecordBranch(gCtx, e, bctx, branch)
			return nil
		})
	}
	_ = g.Wait()
	return nil
}

// recordBranchCancelled marks a branch the run never got to because the
// context was cancelled. Acquire only ever fails on a done context, so the
// caller's loop keeps walking the remaining branches to account for each of
// them rather than stopping at the first.
func recordBranchCancelled(w *common.ChunkWriter, cloudKey, branchName string) {
	recordBranchResult(w, cloudKey, branchName, &importResult{
		Status: "skipped", Error: "skipped: migration cancelled",
	})
}

// recordPhase1Skips accounts for the non-main branches a project will not
// attempt because its main branch did not import, and returns the error to
// report for the project. A cancelled run is deliberately not labelled a main
// branch rejection: reporting "main branch CE failed" for it sends the reader
// hunting for a Compute Engine failure that never happened.
func recordPhase1Skips(w *common.ChunkWriter, cloudKey string, nonMain []branchInfo, cancelled bool, err error) error {
	if cancelled {
		for _, nb := range nonMain {
			recordBranchCancelled(w, cloudKey, nb.Name)
		}
		return fmt.Errorf("migration cancelled for %s: %w", cloudKey, err)
	}
	for _, nb := range nonMain {
		recordBranchResult(w, cloudKey, nb.Name, &importResult{
			Status: "skipped", Error: "skipped: main branch CE failed",
		})
	}
	return fmt.Errorf("main branch CE failed for %s: %w", cloudKey, err)
}

// gatedImportAndRecordBranch runs one branch import while holding a slot in
// the run-wide branch gate. Phase 2's fan-out below acquires the gate
// itself so it can admit the next branch while earlier ones are still in
// flight; this wrapper is for the sequential Phase 1 call.
func gatedImportAndRecordBranch(ctx context.Context, e *Executor, bctx branchImportContext, branch branchInfo) error {
	if err := e.BranchGate.Acquire(ctx); err != nil {
		// Acquire fails only on a done context, and it fails BEFORE
		// importAndRecordBranch, which is what would otherwise write this
		// branch's row. Recording here is what keeps MAIN in the report: a
		// main-only project that writes nothing at all has no project data
		// rows, which attachProjectData reads as nothing to flag and renders
		// as Succeeded.
		recordBranchCancelled(bctx.Writer, bctx.CloudKey, branch.Name)
		return err
	}
	defer e.BranchGate.Release()
	return importAndRecordBranch(ctx, e, bctx, branch)
}

// resolveMainTargetName returns the project's main branch name on the target,
// used as the reference/merge branch for non-main branch imports. It prefers
// the SOURCE main branch name: #428 renames the SonarCloud main branch to match
// the source right after the main branch is migrated, so by the time non-main
// branches are imported the main branch carries the source name. It falls back
// to the SonarCloud main branch name only when the source main branch is
// unknown (no branch data was extracted for the project).
func resolveMainTargetName(scMainBranch string, mainBranch *branchInfo) string {
	if mainBranch != nil && mainBranch.Name != "" {
		return mainBranch.Name
	}
	return scMainBranch
}

type branchImportContext struct {
	CloudKey     string
	OrgKey       string
	ServerURL    string
	ServerKey    string
	SCMainBranch string
	// MainTargetName is the project's main branch name on the SonarCloud target
	// (the source main branch name, which the SC main branch is renamed to per
	// #428; the SC main branch name only when no source main is known). Non-main
	// branches use it as their reference/merge branch on submit.
	MainTargetName string
	// TargetAnalysisDates holds, per SonarCloud branch name, the date of the
	// analysis the target already carries. Read by targetBranchUpToDate to
	// decide whether this run has anything left to submit for a branch (#588).
	// Nil when the target project is new or its branch list could not be read,
	// which reads as "nothing migrated yet" and imports everything.
	TargetAnalysisDates map[string]time.Time
	Completed           map[string]bool
	Writer              *common.ChunkWriter
}

// BranchStatusUpToDate is the importProjectData record status for a branch the
// target already holds at the date this run would have submitted (#588). It is
// deliberately neither "success" nor "skipped": the branch IS migrated, so the
// migration report must not degrade the project to Skipped, yet this run did
// not import it. report/summary's collectProjectData treats it as a success.
const BranchStatusUpToDate = "up_to_date"

// BranchStatusCapped is the importProjectData record status for a branch
// the per-project branch cap dropped before any import was attempted
// (#584). Like BranchStatusUpToDate it is deliberately neither "success"
// nor "skipped" so it cannot degrade the project's reported outcome; see
// recordBranchLimitSkip.
//
// This was a bare string literal at its single write site and had no
// matching case on the read side, so report/summary classified it as an
// unrecognised status and rendered a capped-only project as "provisioned
// but never analyzed". Both constants are exported for that reader
// (report/summary already imports this package) so the two sides cannot
// drift again (#604).
const BranchStatusCapped = "capped"

// BranchStatusNoData is the importProjectData record status for a non-main
// branch with no extracted component, which is therefore not migrated: its
// data was purged on the source because it was not analyzed for too long
// (#565). Like BranchStatusCapped it is neither "success" nor "skipped": the
// project itself migrated, so the report notes the branch (and rates the
// project Near Full Migration) instead of reporting the project as skipped.
const BranchStatusNoData = "no_data"

// targetBranchUpToDate reports whether SonarCloud already holds an analysis for
// targetBranch that is at least as recent as the one this run would submit, and
// returns that existing date.
//
// #588 — the current-snapshot import backdates its report to the source
// branch's real last-analysis date (#557). Re-running transfer against an
// unchanged source therefore rebuilds a report carrying the SAME date, and the
// Compute Engine refuses it: "a newer report has already been processed, and
// processing older reports is not supported". The report would have been
// identical anyway, so skip it. Nudging the date forward instead would push a
// duplicate analysis onto the branch's Activity on every re-run and lose the
// true source date that #557 deliberately preserves.
//
// A source branch that was never analyzed (zero lastAnalysis) is never up to
// date: buildBranchReport stamps such a report with "now", which always beats
// whatever the target holds. A target date equal to the source's also counts as
// up to date — the CE rejects an equal date as firmly as an older one.
func targetBranchUpToDate(dates map[string]time.Time, targetBranch string, lastAnalysis time.Time) (time.Time, bool) {
	if lastAnalysis.IsZero() {
		return time.Time{}, false
	}
	existing, ok := dates[targetBranch]
	if !ok {
		return time.Time{}, false
	}
	return existing, !existing.Before(lastAnalysis)
}

func importAndRecordBranch(ctx context.Context, e *Executor, bctx branchImportContext, branch branchInfo) error {
	// #718: every outcome below, a skip included, retires this branch's
	// regular analysis from the work the ETA counts.
	defer e.countAnalysisPushed()
	if shouldSkipBranch(bctx.Completed, bctx.CloudKey, branch.Name) {
		e.Logger.Debug("skipping already-completed branch", "project", bctx.CloudKey, "branch", branch.Name)
		return nil
	}

	targetBranch := branch.Name
	if branch.IsMain && bctx.SCMainBranch != "" {
		targetBranch = bctx.SCMainBranch
	}

	// #588 — nothing new to submit for this branch. Must sit ahead of
	// migrateBranchHistory: every history point is older still, so replaying
	// them onto an already-populated branch would be rejected the same way.
	if existing, ok := targetBranchUpToDate(bctx.TargetAnalysisDates, targetBranch, branch.LastAnalysisDate); ok {
		e.Logger.Info("branch already up to date on the target, nothing to re-import",
			"project", bctx.CloudKey, "branch", branch.Name, "target_branch", targetBranch,
			"target_analysis_date", existing.Format(time.RFC3339),
			"source_last_analysis_date", branch.LastAnalysisDate.Format(time.RFC3339))
		recordBranchResult(bctx.Writer, bctx.CloudKey, branch.Name, &importResult{Status: BranchStatusUpToDate})
		return nil
	}

	// #554 (PoC) — replay bounded project history before the regular
	// current-snapshot import below. See migrateBranchHistory for why this
	// must run first and why its errors are non-fatal.
	// #655 — never for a short-lived branch: it carries a single analysis.
	if !branch.ShortLived {
		migrateBranchHistory(ctx, e, bctx, branch, targetBranch)
	}

	// Non-main branches reference the main branch; the main branch references
	// nothing (BuildMetadata falls back to its own name, preserving the working
	// main-branch behavior).
	referenceBranch := ""
	if !branch.IsMain {
		referenceBranch = bctx.MainTargetName
	}
	// #655 — a short-lived branch is not backdated: Cloud purges inactive
	// short-lived branches, so an old analysis date would delete it at once.
	lastAnalysisDate := branch.LastAnalysisDate
	if branch.ShortLived {
		lastAnalysisDate = time.Time{}
	}
	result, err := importBranch(ctx, e, importBranchInput{
		CloudKey:         bctx.CloudKey,
		OrgKey:           bctx.OrgKey,
		ServerURL:        bctx.ServerURL,
		ServerKey:        bctx.ServerKey,
		Branch:           branch.Name,
		TargetBranch:     targetBranch,
		ReferenceBranch:  referenceBranch,
		IsMain:           branch.IsMain,
		ShortLived:       branch.ShortLived,
		LastAnalysisDate: lastAnalysisDate,
	})
	if err != nil {
		logAPIWarn(e.Logger, "project data import failed", err, "project", bctx.CloudKey, "branch", branch.Name)
		result = &importResult{Status: "failed", Error: err.Error()}
	}
	recordBranchResult(bctx.Writer, bctx.CloudKey, branch.Name, result)
	return err
}

func recordBranchResult(w *common.ChunkWriter, cloudKey, branchName string, result *importResult) {
	record, _ := json.Marshal(map[string]any{
		"cloud_project_key": cloudKey,
		"branch":            branchName,
		"status":            result.Status,
		"task_id":           result.TaskID,
		"error":             result.Error,
		"source_purged":     result.SourcePurged,
		// #474 — languages with no target quality profile, and how many files
		// were dropped from the report because of them.
		"unsupported_languages": result.UnsupportedLanguages,
		"excluded_files":        result.ExcludedFiles,
		// #597 — read back by loadSubmittedIssueIndex.
		"submitted_issues": result.SubmittedIssueCount,
	})
	w.WriteOne(record) //nolint:errcheck
}

type importBranchInput struct {
	CloudKey        string
	OrgKey          string
	ServerURL       string
	ServerKey       string
	Branch          string // SQ branch name — used to filter extracted data
	TargetBranch    string // SC branch name — used in protobuf metadata and CE submit
	ReferenceBranch string // reference/merge branch (metadata field 11); empty for main
	IsMain          bool   // main/default branch — suppresses branch characteristics on submit
	ShortLived      bool   // migrate as a short-lived branch (#655): registered and submitted with the explicit short type
	// LastAnalysisDate backdates the current-snapshot report to the source
	// branch's real last analysis date instead of the migration run's own
	// timestamp. Zero when the source branch was never analyzed, in which
	// case buildBranchReport falls back to "now".
	LastAnalysisDate time.Time
}

type importResult struct {
	Status string
	TaskID string
	Error  string
	// SourcePurged is true when the branch was migrated without its source
	// text because SonarQube housekeeping purged it (issue #425). The branch
	// still imports its measures and issues (status stays "success"); this
	// flag drives the per-project "source code of branch X is missing" note
	// in the migration report.
	SourcePurged bool
	// UnsupportedLanguages lists the languages found in this branch that have
	// no quality profile on the target organization (#474). Set whether the
	// branch was skipped, excluded-and-migrated, or submitted as-is, so the
	// migration report can always explain what happened.
	UnsupportedLanguages []string
	// ExcludedFiles is the number of file components dropped from the scanner
	// report because their language has no target quality profile (#474,
	// --unsupported_languages=exclude).
	ExcludedFiles int
	// SubmittedIssueCount is the number of findings actually packaged into
	// this branch's report — native issues, hotspots converted to issues and
	// external issues, after dropIssuesWithInactiveRules — regardless of
	// import status. Read by loadSubmittedIssueIndex (#597) so
	// syncIssueMetadata/syncHotspotMetadata can tell "this project
	// genuinely has nothing on the target" apart from "indexing hasn't
	// caught up yet" before waiting on the latter.
	SubmittedIssueCount int
}

func importBranch(ctx context.Context, e *Executor, input importBranchInput) (*importResult, error) {
	targetBranch := input.TargetBranch
	if targetBranch == "" {
		targetBranch = input.Branch
	}

	// Bound concurrent report construction. Held across build + submit and
	// released before the CE poll below, so the expensive window is short
	// even though the branch stays in flight for minutes afterwards.
	//
	// The release flag is a local, not a field: e is shared by every
	// concurrent branch import, so clearing e.BuildSem to mark "released"
	// would switch the semaphore off for the whole run.
	buildSem := e.BuildSem
	if buildSem != nil {
		if err := common.AcquireSem(ctx, buildSem); err != nil {
			return nil, err
		}
	}
	buildReleased := false
	buildDone := func() {
		if buildSem != nil && !buildReleased {
			buildReleased = true
			<-buildSem
		}
	}

	zipBytes, meta, skip, err := buildBranchReport(ctx, e, input, targetBranch)
	if err != nil {
		buildDone()
		return nil, err
	}
	if skip != nil {
		buildDone()
		return skip, nil
	}

	cfg := scanreport.SubmitConfig{
		CloudURL:       e.CloudURL,
		ProjectKey:     input.CloudKey,
		OrgKey:         input.OrgKey,
		BranchName:     targetBranch,
		ProjectVersion: meta.ProjectVersion,
		IsMain:         input.IsMain,
		ShortLived:     input.ShortLived,
	}

	result, err := scanreport.SubmitReport(ctx, e.Raw.HTTPClient(), cfg, zipBytes)
	if err != nil {
		buildDone()
		return nil, fmt.Errorf("submitting report: %w", err)
	}

	// The report is on the wire; let the next branch start building while
	// this one waits on the CE.
	buildDone()

	// zipBytes is dead from here on, so the GC can reclaim it during the
	// poll below. That is the point of returning meta separately: PollCETask
	// blocks for minutes, and when these fields lived on a struct alongside
	// the ZIP, reading one of them after the poll kept the whole allocation
	// -- ZIP included -- reachable in every concurrent branch import.
	e.Logger.Info("CE task submitted", "project", input.CloudKey, "targetBranch", targetBranch, "taskId", result.TaskID)

	if err := scanreport.PollCETask(ctx, e.Raw.HTTPClient(), e.CloudURL, result.TaskID, e.Logger); err != nil {
		return nil, fmt.Errorf("CE task failed: %w", err)
	}

	return &importResult{
		Status: "success", TaskID: result.TaskID, SourcePurged: meta.SourcePurged,
		UnsupportedLanguages: meta.UnsupportedLanguages, ExcludedFiles: meta.ExcludedFiles,
		SubmittedIssueCount: meta.SubmittedIssueCount,
	}, nil
}

// branchReportMeta is everything about a packaged report that outlives the
// ZIP bytes.
//
// It is returned separately from the ZIP so importBranch can drop the ZIP
// the moment SubmitReport returns. The CE poll that follows runs for
// minutes, and with 25 projects in flight, holding 25 report ZIPs across it
// was a large share of peak RSS. Keeping these fields on a struct alongside
// the ZIP is what pinned it: reading any field after the poll keeps the
// whole allocation, ZIP included, reachable.
type branchReportMeta struct {
	ProjectVersion string
	// SourcePurged is true when this branch's source text was unavailable
	// (purged by housekeeping) so the report carries measures + issues but no
	// source. Propagated to the importResult for #425 reporting.
	SourcePurged bool
	// UnsupportedLanguages / ExcludedFiles carry the #474 finding through to
	// the importResult so the migration report can explain the outcome even
	// when the branch itself migrated successfully.
	UnsupportedLanguages []string
	ExcludedFiles        int
	// SubmittedIssueCount carries every finding the report submits —
	// native, hotspot-converted and external, post-drop — through to the
	// importResult for #597. External issues count: syncIssueMetadata syncs
	// them too, so a project with only external findings still needs the
	// indexing wait.
	SubmittedIssueCount int
}

// buildProtoSources maps each file component's source text onto its
// protobuf component ref, skipping files with no source.
//
// Source text is sanitized on the way in. Files like RCE-demo PHP scripts
// may contain null bytes (U+0000) used in null-byte injection exploits.
// The SonarCloud CE's Java component visitor and the underlying database
// both reject null bytes in text, producing "Visit of Component failed" /
// "Fail to process issues of component" CE task failures. Stripping them
// here lets the file still migrate with its issues and measures intact.
func buildProtoSources(sources []sourceRecord, cr *scanreport.ComponentRef) map[int32]string {
	pbSources := make(map[int32]string, len(sources))
	for _, s := range sources {
		if ref, ok := cr.Refs()[s.Component]; ok && s.Source != "" {
			pbSources[ref] = stripNullBytes(s.Source)
		}
	}
	return pbSources
}

// changesetsByComponentKey re-keys changesets from protobuf component ref to
// component key, sharing the same pointers. BackdateChangesets works in
// component-key space, so it needs this alias view.
func changesetsByComponentKey(changesets map[int32]*pb.Changesets, cr *scanreport.ComponentRef) map[string]*pb.Changesets {
	byKey := make(map[string]*pb.Changesets, len(changesets))
	for compKey, ref := range cr.Refs() {
		if cs, ok := changesets[ref]; ok {
			byKey[compKey] = cs
		}
	}
	return byKey
}

// preCreateBranchAnalysis performs the SonarCloud "Create analysis"
// handshake, returning the analysis UUID to stamp into the report metadata
// (analysis_uuid, field 19). For a non-main branch it binds the report to the
// pre-created branch: without it the CE accepts the report (task SUCCESS) but
// never creates the branch.
//
// The main branch needs it too, from its second analysis on. Without a
// handshake the CE accepts a project's FIRST main-branch report but rejects
// every later one with the opaque "There was an issue whilst processing the
// report" — live-verified on SonarQube Cloud: two plain reports in a row, the
// second failed; the same two with the handshake both succeeded. That broke
// --migrate_history (the first history point landed, every later point and
// the current snapshot failed, so the main branch was never imported or
// renamed) and any re-run into an existing project. See preCreateMainAnalysis.
func preCreateBranchAnalysis(ctx context.Context, e *Executor, input importBranchInput,
	targetBranch, projectVersion string,
) (string, error) {
	if input.IsMain {
		return preCreateMainAnalysis(ctx, e, input, projectVersion), nil
	}
	branchType := "long"
	if input.ShortLived {
		// #655 — registered explicitly, so the type does not depend on how the
		// CE reads the project's long-lived branch pattern.
		branchType = "short"
	}
	res, err := scanreport.PreCreateAnalysis(ctx, e.RawAPI.HTTPClient(), scanreport.AnalysisConfig{
		APIURL:         e.APIURL,
		OrgKey:         input.OrgKey,
		ProjectKey:     input.CloudKey,
		ProjectVersion: projectVersion,
		BranchName:     targetBranch,
		TargetBranch:   input.ReferenceBranch,
		// Migrate every non-main branch as a long-lived branch so it keeps
		// its full issue history (matches SonarQube Server, where all
		// branches are long-lived). Without this, branches whose names don't
		// match the target's long-lived-branch regex would be created as
		// short-lived (PR-like, auto-deleted, no overall-code history).
		BranchType: branchType,
	})
	if err != nil {
		return "", fmt.Errorf("create-analysis handshake (branch %s): %w", input.Branch, err)
	}
	e.Logger.Info("analysis pre-created (branch anchored on target)",
		"project", input.CloudKey, "branch", targetBranch,
		"analysisUuid", res.AnalysisUUID, "branchType", res.BranchType,
		"referenceBranch", res.ReferenceBranchName)
	return res.AnalysisUUID, nil
}

// preCreateMainAnalysis runs the handshake for the main branch the way a
// scanner with no sonar.branch.name does: no branch name, type or target, so
// it anchors on whatever the main branch is called on the target (SonarCloud's
// default name before the #428 rename) and never changes the branch.
//
// A failure is not fatal and yields an empty UUID, which submits exactly as
// this tool did before: still accepted for a project's first analysis, so a
// handshake outage cannot break the plain one-report migration.
func preCreateMainAnalysis(ctx context.Context, e *Executor, input importBranchInput, projectVersion string) string {
	if e.RawAPI == nil || e.APIURL == "" {
		return ""
	}
	res, err := scanreport.PreCreateAnalysis(ctx, e.RawAPI.HTTPClient(), scanreport.AnalysisConfig{
		APIURL:         e.APIURL,
		OrgKey:         input.OrgKey,
		ProjectKey:     input.CloudKey,
		ProjectVersion: projectVersion,
	})
	if err != nil {
		logAPIWarn(e.Logger, "create-analysis handshake failed for the main branch; submitting without it", err,
			"project", input.CloudKey)
		return ""
	}
	e.Logger.Debug("analysis pre-created (main branch)",
		"project", input.CloudKey, "analysisUuid", res.AnalysisUUID)
	return res.AnalysisUUID
}

// buildBranchReport loads the extracted data for one branch, applies the
// CE-compatibility fixes, and returns the packaged report. A non-nil skip
// result means the branch must not be submitted (no components, or no source
// to anchor its issues).
func buildBranchReport(ctx context.Context, e *Executor, input importBranchInput, targetBranch string) ([]byte, branchReportMeta, *importResult, error) {
	issues := loadExtractedIssues(e, input.ServerURL, input.ServerKey, input.Branch)
	hotspots := loadExtractedHotspots(e, input.ServerURL, input.ServerKey, input.Branch)
	hotspotIssues := convertHotspotsForReport(e, input, hotspots)
	extIssues, adHocRules := loadExtractedExternalIssues(e, input.ServerURL, input.ServerKey, input.Branch)
	// Include ALL FIL components, not just those with source code; external
	// issues can reference files without source. CloudVoyager does the same.
	components := loadExtractedComponents(e, input.ServerURL, input.ServerKey, input.Branch)
	// Source text and per-line syntax highlighting come from the same
	// extract task, so one pass yields both. Without the highlighting the
	// migrated source renders as raw, uncolored text (issue #420).
	sources, syntaxHighlighting := loadBranchSourceData(e, input.ServerURL, input.ServerKey, input.Branch)
	activeRules := loadExtractedActiveRules(e, input.ServerURL, input.ServerKey)
	// Per-file measures (ncloc et al.) — without these the branch renders as
	// "main branch is empty". Real per-line SCM blame — without it the Code
	// view shows no author/date per line.
	componentMeasures := loadComponentMeasures(e, input.ServerURL, input.ServerKey, input.Branch)
	scmByComponent := loadExtractedSCM(e, input.ServerURL, input.ServerKey, input.Branch)

	if len(components) == 0 {
		// A main branch with no data is a project that was never analyzed
		// (#432). Any other branch lost its data to the source's housekeeping.
		if input.IsMain {
			return nil, branchReportMeta{}, &importResult{Status: "skipped"}, nil
		}
		const reason = "not migrated: no components in the extracted data (not analyzed for too long, so the source code was purged on the source server)"
		e.Logger.Warn("branch "+reason, "project", input.CloudKey, "branch", input.Branch)
		return nil, branchReportMeta{}, &importResult{Status: BranchStatusNoData, Error: reason}, nil
	}

	// The source server returns no source TEXT for this branch even though line
	// measures may still exist (SonarQube housekeeping purges source/SCM data
	// for old or inactive branches while keeping aggregate measures and issues;
	// /api/sources/{raw,lines} then return empty). Rather than skip the branch
	// (which dropped it from the target and downgraded the whole project to
	// "Partial"), migrate it without real source: the measures and issues
	// still land, matching the source server's own post-purge state (issue
	// #425). The SonarCloud CE rejects any report containing a FILE component
	// with no source text — whether or not the file carries issues — so
	// ensureFileSourcesPresent (below, after the components are built) attaches
	// blank placeholder source for every source-less file. The purge is
	// surfaced per-project in the report via the SourcePurged flag. (The main
	// branch is actively analyzed and always carries source, so it is
	// unaffected.)
	//
	// len(sources)>0 means source extraction ran for this branch (it writes one
	// record per file, empty when purged); totalSourceLen==0 means every record
	// came back empty — the whole branch's source is gone.
	sourcePurged := len(sources) > 0 && totalSourceLen(sources) == 0
	if sourcePurged {
		e.Logger.Warn("migrating branch without source: source code not retrievable (line measures may remain, but source text is gone — likely purged by housekeeping for an inactive branch; re-analyze the branch on the source server to restore it)",
			"project", input.CloudKey, "branch", input.Branch,
			"findings", len(issues)+len(hotspotIssues)+len(extIssues))
	}

	// Fix component line counts (see fixComponentLineCounts).
	fixComponentLineCounts(components, buildSourceLineCountMap(sources),
		maxIssueEndLineByComponent(issues, hotspotIssues, extIssues))

	// Fetch SC quality profiles (CloudVoyager uses SC profile keys, not SQ keys).
	// The CE validates that qprofile keys in the metadata exist in the SC instance.
	scProfileByLang := buildProjectSCProfileMap(ctx, e, input.OrgKey, input.CloudKey)

	// #474 — a file whose language has no target quality profile makes the
	// SonarQube Cloud CE reject the WHOLE report ("Report contains a file with
	// language 'X' but no matching quality profile"), which silently costs the
	// project every issue and every branch. Detect that before submitting,
	// explain it, and apply the configured handling mode.
	componentsBeforePolicy := len(components)
	components, unsupportedLangKeys, unsupportedSkip := applyUnsupportedLanguagePolicy(
		e, input.CloudKey, input.Branch, components, scProfileByLang)
	if unsupportedSkip != nil {
		return nil, branchReportMeta{}, unsupportedSkip, nil
	}
	// Zero unless mode "exclude" actually dropped components.
	excludedFiles := componentsBeforePolicy - len(components)

	// Filter profiles and rules to languages present in the project (matches cloudvoyager).
	projectLangs := collectProjectLanguages(components)
	// Cross-language analyzers raise findings on files whose own language
	// differs from the analyzer's — secret detection is the canonical case: a
	// `secrets:S6292` issue lives in a shell script, an XML file, or a file
	// SonarQube assigns no language to at all. The component-derived language
	// set therefore never contains "secrets", filterRulesByLanguage stripped
	// every secrets active rule, and dropIssuesWithInactiveRules then discarded
	// every secrets finding — silently losing the issues, and with them their
	// custom tags (#456). Widen the set with the languages of the active rules
	// the findings actually reference before filtering.
	logWidenedLangs(e, input, widenLangsForFindingRules(projectLangs, scProfileByLang, activeRules, issues, hotspotIssues))
	activeRules = filterRulesByLanguage(activeRules, projectLangs)

	qprofiles := buildProjectQProfiles(projectLangs, scProfileByLang)
	remapActiveRuleProfiles(activeRules, scProfileByLang)
	// Remapping collapses every source profile for a language onto a single
	// SonarCloud profile key, so a rule activated in more than one source
	// profile (e.g. "Sonar way" + "Olivier Way" for py) becomes a duplicate
	// (repo, ruleKey, qProfileKey). SonarCloud's CE rejects a report whose
	// activerules.pb activates the same rule twice in a profile, so dedup
	// here — exactly once per rule, mirroring CloudVoyager's output.
	activeRules = dedupActiveRules(activeRules)

	// Drop native issues whose rule is not among the active rules. The CE
	// requires every native issue's rule to be activated in the analysis; an
	// orphan rule (e.g. a "secrets" finding when secrets rules were never
	// extracted as active rules) aborts the entire report. Such issues cannot
	// be recreated on the target regardless.
	issues, droppedOrphanIssues := dropIssuesWithInactiveRules(issues, activeRules)
	if droppedOrphanIssues > 0 {
		e.Logger.Warn("dropped native issues referencing inactive rules",
			"project", input.CloudKey, "branch", input.Branch, "dropped", droppedOrphanIssues)
	}
	hotspotIssues = dropHotspotsWithInactiveRules(e, input, len(hotspots), hotspotIssues, activeRules)
	issues = append(issues, hotspotIssues...)

	now := time.Now()
	// Backdate the analysis itself to the source branch's real last-analysis
	// date instead of stamping it with the migration run's own timestamp
	// (review feedback on #557/#554: the current snapshot showed "today" in
	// the target's Activity even though every other timestamp on the branch
	// was historical). Unconditional — unlike history replay this is not
	// gated behind --migrate_history. Falls back to "now" when the source
	// branch was never analyzed (LastAnalysisDate zero). Everything else
	// below (changeset fallback dates, active-rule createdAt/updatedAt)
	// intentionally keeps using the real wall-clock "now" — only the
	// analysis's own date changes.
	analysisDate := now
	if !input.LastAnalysisDate.IsZero() {
		analysisDate = input.LastAnalysisDate
	}

	root, fileComps, cr := scanreport.BuildComponents(input.CloudKey, components)
	pbSources := buildProtoSources(sources, cr)
	// #425 — the SonarCloud CE rejects any report containing a FILE component
	// with no source text (it fails with "There was an issue whilst processing
	// the report"), regardless of whether the file carries issues — every
	// successful report has source for all of its files. When source was purged
	// the loop above leaves some (or all) files without a source entry, so fill
	// them with blank placeholder source. The branch then lands with its
	// measures and issues, matching the source server's own post-purge state;
	// the purged files simply render as empty.
	//
	// purgedRefs is the set of file component refs that received placeholder
	// source (i.e. source was unavailable). These refs need special treatment
	// for issues: their placeholder source consists of empty lines (just "\n"
	// characters), so any issue whose text range carries a non-zero column
	// offset would be rejected by the CE with "offset out of range". We zero
	// out the offsets for those issues below while preserving their line numbers.
	purgedRefs := ensureFileSourcesPresent(fileComps, pbSources)
	// Covers the hotspot-derived issues too — they were merged into `issues`
	// above, so a second pass over `hotspotIssues` would be a no-op.
	issues = zeroOffsetsForPurgedComponents(issues, purgedRefs, cr)

	changesets := buildChangesetMap(cr, components, pbSources, scmByComponent, now)

	// Backdate changesets so each issue gets its original SonarQube creation date.
	// Build a component-key-keyed alias map (same pointers) for BackdateChangesets.
	changesetsByKey := changesetsByComponentKey(changesets, cr)
	extracted := toExtractedIssues(issues)
	extracted = append(extracted, extIssuesToExtracted(extIssues)...)
	scanreport.BackdateChangesets(extracted, changesetsByKey, now)

	projectVersion := resolveProjectVersion(e, input.ServerURL, input.ServerKey, input.Branch)

	// Perform the SonarCloud "Create analysis" handshake. It returns an analysis
	// id that we stamp into the report metadata (analysis_uuid, field 19). For a
	// non-main branch it anchors the branch row server-side, so the CE binds
	// this report to the pre-created branch; without it, the CE accepts the
	// report (task SUCCESS) but never creates the branch. The main branch needs
	// it too, from its second analysis on; its handshake is best-effort and
	// yields an empty id on failure (see preCreateMainAnalysis).
	analysisUUID, err := preCreateBranchAnalysis(ctx, e, input, targetBranch, projectVersion)
	if err != nil {
		return nil, branchReportMeta{}, nil, err
	}

	// #655 — a real scanner's report for a short-lived branch carries
	// branch_type PULL_REQUEST (with the branch name and its reference branch,
	// no pull_request_key); BRANCH makes the CE treat the branch as long-lived.
	reportBranchType := reportBranchTypeFor(input.ShortLived)

	reportData := &scanreport.ReportData{
		Metadata: scanreport.BuildMetadata(scanreport.MetadataInput{
			AnalysisDate:        analysisDate,
			OrgKey:              input.OrgKey,
			ProjectKey:          input.CloudKey,
			BranchName:          targetBranch,
			BranchType:          reportBranchType,
			ReferenceBranchName: input.ReferenceBranch,
			ProjectVersion:      projectVersion,
			QProfiles:           qprofiles,
			FileCountByExt:      countFilesByExt(components),
			AnalysisUUID:        analysisUUID,
		}, root.Ref),
		RootComponent:      root,
		FileComponents:     fileComps,
		Issues:             scanreport.BuildIssues(issues, cr),
		ExternalIssues:     scanreport.BuildExternalIssues(extIssues, cr),
		Measures:           scanreport.BuildMeasures(componentMeasures, cr),
		Changesets:         changesets,
		ActiveRules:        scanreport.BuildActiveRules(activeRules, now.UnixMilli()),
		AdHocRules:         scanreport.BuildAdHocRules(adHocRules),
		Sources:            pbSources,
		SyntaxHighlighting: scanreport.BuildSyntaxHighlighting(syntaxHighlighting, pbSources, cr),
	}

	zipBytes, err := scanreport.PackageReport(reportData)
	if err != nil {
		return nil, branchReportMeta{}, nil, fmt.Errorf("packaging report: %w", err)
	}

	if dumpDir := os.Getenv("SMT_DUMP_REPORT_DIR"); dumpDir != "" {
		safe := strings.NewReplacer("/", "_", ":", "_", ",", "_").Replace(input.CloudKey + "-" + input.Branch)
		dumpPath := filepath.Join(dumpDir, safe+".zip")
		if werr := os.WriteFile(dumpPath, zipBytes, 0o644); werr != nil {
			e.Logger.Warn("failed to dump report zip", "path", dumpPath, "err", werr)
		} else {
			e.Logger.Info("dumped report zip", "path", dumpPath)
		}
	}

	e.Logger.Info("report packaged",
		"project", input.CloudKey, "sourceBranch", input.Branch, "targetBranch", targetBranch,
		"projectVersion", projectVersion,
		"zipSizeBytes", len(zipBytes),
		"zipSizeMB", fmt.Sprintf("%.1f", float64(len(zipBytes))/(1024*1024)),
		"components", len(fileComps),
		"issues", len(issues),
		"externalIssues", len(extIssues),
		"sources", len(pbSources),
		"activeRules", len(activeRules),
	)

	return zipBytes, branchReportMeta{
		ProjectVersion: projectVersion, SourcePurged: sourcePurged,
		UnsupportedLanguages: unsupportedLangKeys, ExcludedFiles: excludedFiles,
		SubmittedIssueCount: len(issues) + len(extIssues),
	}, nil, nil
}

// ensureFileSourcesPresent guarantees every FILE component has a source
// entry, supplying blank placeholder source — one empty line per declared
// line — for any file missing real source. Used for #425 purged-source
// branches: the SonarCloud CE rejects a report containing a file with no
// source text, so each source-less file is given just enough (empty) lines
// for the report to be accepted and any issue line anchors to fall in range.
// Files that already have real source are left untouched; the declared line
// count of a filled file is clamped to at least 1 so the placeholder source
// and the component agree. No-op for branches whose files all carry source.
//
// Returns the set of component refs that received placeholder source. Callers
// use this to zero out column offsets on issues for those components — the CE
// validates offsets against the actual source line width and rejects any offset
// that exceeds the (empty) placeholder line length.
func ensureFileSourcesPresent(fileComps []*pb.Component, sources map[int32]string) map[int32]struct{} {
	purged := make(map[int32]struct{})
	for _, fc := range fileComps {
		if _, has := sources[fc.GetRef()]; has {
			continue
		}
		if fc.Lines < 1 {
			fc.Lines = 1
		}
		sources[fc.GetRef()] = strings.Repeat("\n", int(fc.Lines)-1)
		purged[fc.GetRef()] = struct{}{}
	}
	return purged
}

// zeroOffsetsForPurgedComponents returns a copy of issues with StartOff and
// EndOff set to 0 for any issue whose component has purged (placeholder) source.
// The CE validates column offsets against the actual source line content; when
// placeholder source is used every line is empty, so any non-zero offset would
// cause "Visit of Component failed". Zeroing the offsets preserves line-level
// positioning while avoiding the out-of-range rejection.
func zeroOffsetsForPurgedComponents(issues []scanreport.IssueInput, purgedRefs map[int32]struct{}, cr *scanreport.ComponentRef) []scanreport.IssueInput {
	if len(purgedRefs) == 0 {
		return issues
	}
	out := make([]scanreport.IssueInput, len(issues))
	copy(out, issues)
	for i := range out {
		ref, ok := cr.Refs()[out[i].Component]
		if !ok {
			continue
		}
		if _, isPurged := purgedRefs[ref]; isPurged {
			out[i].StartOff = 0
			out[i].EndOff = 0
		}
	}
	return out
}

// fixComponentLineCounts sets each component's line count to the best available
// value: the real source line count when known, otherwise the extracted ncloc —
// but never below the largest line any issue points at. The extract provides
// ncloc (code lines only) while the CE expects total source lines; when source
// is unavailable for a branch the count would fall back to ncloc and the CE
// would reject out-of-range issue lines.
func fixComponentLineCounts(components []scanreport.ComponentInput, sourceLinesByKey map[string]int, maxEndLineByKey map[string]int32) {
	for i := range components {
		lines := components[i].Lines
		if sl, ok := sourceLinesByKey[components[i].Key]; ok && sl > 0 {
			lines = int32(sl)
		}
		if me := maxEndLineByKey[components[i].Key]; me > lines {
			lines = me
		}
		components[i].Lines = lines
	}
}

type branchInfo struct {
	Name   string
	IsMain bool
	// LastAnalysisDate is the source branch's real last-analysis date (the
	// api/project_branches/list "analysisDate" field), used to backdate the
	// current-snapshot import instead of stamping it with the migration
	// run's own timestamp. Zero when the source branch was never analyzed.
	LastAnalysisDate time.Time
	// ShortLived marks a branch to migrate as a SonarQube Cloud short-lived
	// branch (#655): its source new code definition is a reference branch.
	ShortLived bool
}

// collectBranchInfo reads extracted branch data for a project, returning
// each LONG branch's name and whether it is the main branch.
func collectBranchInfo(e *Executor, serverURL, serverKey string) []branchInfo {
	// No Branch in the scope: this collects every branch of the project.
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey}
	var branches []branchInfo
	for item := range scopedExtractItems(e, "getBranches", scope) {
		branchType := strings.ToUpper(extractField(item.Data, "type"))
		if branchType == "SHORT" {
			continue
		}
		name := extractField(item.Data, "name")
		if name != "" {
			isMain := common.ExtractBool(item.Data, "isMain")
			lastAnalysisDate := parseISODate(extractField(item.Data, "analysisDate"))
			branches = append(branches, branchInfo{Name: name, IsMain: isMain, LastAnalysisDate: lastAnalysisDate})
		}
	}
	return branches
}

func sortBranchesMainFirst(branches []branchInfo) {
	slices.SortStableFunc(branches, func(a, b branchInfo) int {
		if a.IsMain && !b.IsMain {
			return -1
		}
		if !a.IsMain && b.IsMain {
			return 1
		}
		return 0
	})
}

func filterBranches(branches []branchInfo, excludePatterns []string) []branchInfo {
	if len(excludePatterns) == 0 {
		return branches
	}
	var filtered []branchInfo
	for _, b := range branches {
		if b.IsMain {
			filtered = append(filtered, b)
			continue
		}
		if matchesAnyGlob(b.Name, excludePatterns) {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered
}

// filterBranchesByRegexp keeps only branches whose name matches re,
// except the main branch which is always kept regardless of match (same
// bypass as filterBranches). re == nil means "no filter, keep everything".
// #582.
func filterBranchesByRegexp(branches []branchInfo, re *regexp.Regexp) []branchInfo {
	if re == nil {
		return branches
	}
	var filtered []branchInfo
	for _, b := range branches {
		if b.IsMain {
			filtered = append(filtered, b)
			continue
		}
		if !re.MatchString(b.Name) {
			continue
		}
		filtered = append(filtered, b)
	}
	return filtered
}

func matchesAnyGlob(name string, patterns []string) bool {
	for _, p := range patterns {
		if matched, _ := filepath.Match(p, name); matched {
			return true
		}
	}
	return false
}

// releaseBranchPattern identifies long-lived release branches (#584):
// "Release" or "release" followed by anything, e.g. "release/2.0",
// "Release-1.0".
var releaseBranchPattern = regexp.MustCompile(`^[Rr]elease`)

// isPriorityBranchName reports whether name is one of the branch names
// always prioritized ahead of release branches and everything else
// (#584). Exact-case match: the main branch itself is already covered by
// branchInfo.IsMain regardless of its name, so this only needs to catch
// additional long-lived branches literally named "master" or "develop".
func isPriorityBranchName(name string) bool {
	switch name {
	case "main", "master", "develop":
		return true
	}
	return false
}

// capBranches enforces MaxBranchesPerProject (#584): a hard safeguard on
// how many long-lived branches one project migrates, regardless of how
// many survive main-first sorting and glob/regexp/date filtering upstream.
//
// Branches are kept in priority order: the main branch and any branch
// literally named "master" or "develop" first, then branches matching
// releaseBranchPattern most-recently-analyzed first, then everything else
// most-recently-analyzed first. Returns the branches to keep (at most
// maxBranches) and the branches the cap dropped, so the caller can report
// them.
func capBranches(branches []branchInfo, maxBranches int) (kept, dropped []branchInfo) {
	if len(branches) <= maxBranches {
		return branches, nil
	}

	var primary, release, rest []branchInfo
	for _, b := range branches {
		switch {
		case b.IsMain || isPriorityBranchName(b.Name):
			primary = append(primary, b)
		case releaseBranchPattern.MatchString(b.Name):
			release = append(release, b)
		default:
			rest = append(rest, b)
		}
	}
	sortBranchesByRecency(release)
	sortBranchesByRecency(rest)

	ordered := append(append(primary, release...), rest...)
	return ordered[:maxBranches], ordered[maxBranches:]
}

// sortBranchesByRecency orders branches most-recently-analyzed first
// (#584's tie-break within the release and catch-all tiers). A branch
// that was never analyzed (zero LastAnalysisDate) sorts last.
func sortBranchesByRecency(branches []branchInfo) {
	slices.SortStableFunc(branches, func(a, b branchInfo) int {
		switch {
		case a.LastAnalysisDate.After(b.LastAnalysisDate):
			return -1
		case a.LastAnalysisDate.Before(b.LastAnalysisDate):
			return 1
		default:
			return 0
		}
	})
}

// recordBranchLimitSkip records that a branch was dropped by the
// per-project branch cap (#584) before any import was attempted. Written
// as its own record — deliberately NOT through recordBranchResult's
// status field — so the cap never contributes a "skipped"/"failed" status
// to collectProjectData's worst-outcome-wins per-project result
// (go/internal/report/summary/collect.go): trimming a long tail of
// branches must not make an otherwise fully-successful project report as
// Skipped or Failed.
func recordBranchLimitSkip(w *common.ChunkWriter, cloudKey, branchName string) {
	record, _ := json.Marshal(map[string]any{
		"cloud_project_key":     cloudKey,
		"branch":                branchName,
		"status":                BranchStatusCapped,
		"branch_limit_exceeded": true,
	})
	w.WriteOne(record) //nolint:errcheck
}

// filterBranchesByAnalyzedAfter applies --branch_analyzed_after (#583) to
// branches already resolved for one project. Kept as an independent stage
// from filterBranches (the --exclude_branches glob filter) so the two
// compose by simple chaining, and so a future #582 (--branches) filter can
// chain the same way. A nil cutoff is a no-op. Returns the kept branches
// and, when non-empty, the name/date of a main branch that was
// force-included despite not meeting the cutoff, for the caller to log and
// surface in the report.
func filterBranchesByAnalyzedAfter(branches []branchInfo, cutoff *time.Time) (kept []branchInfo, forcedMain string, forcedMainDate time.Time) {
	if cutoff == nil {
		return branches, "", time.Time{}
	}
	infos := make([]common.BranchDateInfo, len(branches))
	for i, b := range branches {
		infos[i] = common.BranchDateInfo{Name: b.Name, IsMain: b.IsMain, AnalysisDate: b.LastAnalysisDate}
	}
	res := common.SelectBranchesAnalyzedAfter(infos, cutoff)
	keptNames := make(map[string]bool, len(res.Kept))
	for _, k := range res.Kept {
		keptNames[k.Name] = true
	}
	for _, b := range branches {
		if keptNames[b.Name] {
			kept = append(kept, b)
		}
	}
	return kept, res.ForcedMainBranch, res.ForcedMainDate
}

// loadCompletedBranches reads the importProjectData rows a previous
// attempt on this run directory left behind and returns the set of
// (project, branch) pairs a resume has no work left to do for.
//
// Terminal statuses and why each is, or is not, "complete" (#605):
//
//   - "success" — imported by an earlier attempt. Complete.
//   - BranchStatusUpToDate — #588 found the target already holding an
//     analysis at or after the date this run would submit. The branch IS
//     migrated, and re-attempting it only rebuilds the report and re-reads
//     the target's branch list to reach the same conclusion. Complete.
//   - BranchStatusCapped — the #584 per-project cap dropped the branch.
//     Deliberately NOT complete. A branch dropped by the per-project branch
//     limit is the exception — it is re-evaluated on every run, so raising
//     `--max_branches_per_project` (or narrowing `--exclude_branches`,
//     `--branch_regexp` or `--branch_analyzed_after` so fewer other branches
//     compete for the limit) and resuming will migrate it. Treating it as
//     complete would pin it as skipped for the life of the run directory.
//     Re-evaluating costs nothing: selection is list arithmetic, with no
//     report build and no target lookup.
//   - "failed", "skipped" (including "skipped: migration cancelled") —
//     not complete, which is the whole point of resuming.
//
// Duplicate rows for one branch need no resolution here: a later attempt
// never downgrades a branch it skipped, so it writes no row at all for an
// already-complete branch, and the union of successes cannot regress.
func loadCompletedBranches(store *common.DataStore) map[string]bool {
	items, err := store.ReadAll("importProjectData")
	if err != nil || len(items) == 0 {
		return nil
	}
	done := make(map[string]bool)
	for _, item := range items {
		switch extractField(item, "status") {
		case "success", BranchStatusUpToDate:
			key := extractField(item, "cloud_project_key") + ":" + extractField(item, "branch")
			done[key] = true
		}
	}
	return done
}

func shouldSkipBranch(completed map[string]bool, cloudKey, branchName string) bool {
	if completed == nil {
		return false
	}
	return completed[cloudKey+":"+branchName]
}

type sourceRecord struct {
	Component string
	Source    string
}

// loadBranchSourceData reads getProjectSourceCode once for a branch and
// returns both the source text and the per-line highlighted HTML. The
// highlighting is parsed into protobuf rules later by
// scanreport.BuildSyntaxHighlighting so the migrated Code view renders with
// colors (issue #420).
//
// This was two functions each doing a full pass over the whole instance's
// source corpus. Reading once halves the I/O, and streaming with a
// two-stage decode means a record belonging to another project costs a
// three-field header rather than a copy of its full text and highlighting.
func loadBranchSourceData(e *Executor, serverURL, serverKey, branch string) ([]sourceRecord, []scanreport.HighlightInput) {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}

	var sources []sourceRecord
	var inputs []scanreport.HighlightInput

	for item, hdr := range scopedExtractItems(e, "getProjectSourceCode", scope) {
		var rec struct {
			Source           string   `json:"source"`
			HighlightedLines []string `json:"highlightedLines"`
		}
		if err := json.Unmarshal(item.Data, &rec); err != nil {
			continue
		}

		// Note the asymmetry, which is load-bearing: a record with an
		// empty key still contributes a sourceRecord because its length
		// feeds the #425 purged-source decision, but it cannot produce a
		// HighlightInput because highlighting is keyed by component.
		sources = append(sources, sourceRecord{Component: hdr.Key, Source: rec.Source})

		if hdr.Key != "" && len(rec.HighlightedLines) > 0 {
			inputs = append(inputs, scanreport.HighlightInput{
				Component: hdr.Key,
				Lines:     rec.HighlightedLines,
			})
		}
	}
	return sources, inputs
}

// loadExtractedSources returns just the source text for a branch.
// Retained so the existing per-loader tests keep exercising the same
// contract; production goes through loadBranchSourceData.
func loadExtractedSources(e *Executor, serverURL, serverKey, branch string) []sourceRecord {
	sources, _ := loadBranchSourceData(e, serverURL, serverKey, branch)
	return sources
}

// loadExtractedSyntaxHighlighting returns just the per-line highlighted
// HTML for a branch. See loadExtractedSources on why this remains.
func loadExtractedSyntaxHighlighting(e *Executor, serverURL, serverKey, branch string) []scanreport.HighlightInput {
	_, inputs := loadBranchSourceData(e, serverURL, serverKey, branch)
	return inputs
}

func loadExtractedIssues(e *Executor, serverURL, serverKey, branch string) []scanreport.IssueInput {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	var issues []scanreport.IssueInput
	for item := range scopedExtractItems(e, "getProjectIssuesFull", scope) {
		// Exclude CLOSED issues and issues resolved by code fix (FIXED).
		// These have no Cloud counterpart — the scanner report only creates
		// them as OPEN, so recreating CLOSED/FIXED would create phantom issues.
		status := strings.ToUpper(extractField(item.Data, "status"))
		resolution := strings.ToUpper(extractField(item.Data, "resolution"))
		if status == "CLOSED" {
			continue
		}
		if resolution == "FIXED" {
			continue
		}
		rule := extractField(item.Data, "rule")
		repo, key := splitRule(rule)
		// Skip external issues — they use a different protobuf message type.
		if !sonarCloudRuleRepos[repo] || strings.HasPrefix(repo, "external_") {
			continue
		}
		issues = append(issues, scanreport.IssueInput{
			Key:          extractField(item.Data, "key"),
			CreationDate: parseISODate(extractField(item.Data, "creationDate")),
			RuleRepo:     repo,
			RuleKey:      key,
			Message:      extractField(item.Data, "message"),
			Severity:     extractField(item.Data, "severity"),
			StartLine:    issueStartLine(item.Data),
			EndLine:      issueEndLine(item.Data),
			StartOff:     extractInt32(item.Data, "textRange", "startOffset"),
			EndOff:       extractInt32(item.Data, "textRange", "endOffset"),
			Component:    extractField(item.Data, "component"),
		})
	}
	return issues
}

// loadExtractedExternalIssues loads external issues (from third-party linters)
// that require the ExternalIssue protobuf message. Classification follows
// CloudVoyager's is-external-issue.js: issues from repos NOT in
// sonarCloudRuleRepos or prefixed with "external_" are external.
func loadExtractedExternalIssues(e *Executor, serverURL, serverKey, branch string) ([]scanreport.ExternalIssueInput, []scanreport.AdHocRuleInput) {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	seenRules := make(map[string]bool)
	var extIssues []scanreport.ExternalIssueInput
	var adHocRules []scanreport.AdHocRuleInput

	for item := range scopedExtractItems(e, "getProjectIssuesFull", scope) {
		issue, rule, ok := classifyExternalIssue(item.Data)
		if !ok {
			continue
		}
		extIssues = append(extIssues, issue)
		if !seenRules[rule.EngineID+":"+rule.RuleID] {
			seenRules[rule.EngineID+":"+rule.RuleID] = true
			adHocRules = append(adHocRules, rule)
		}
	}
	return extIssues, adHocRules
}

// classifyExternalIssue checks whether a single extracted issue record is an
// external issue (third-party linter). If so, it returns the ExternalIssueInput
// and a corresponding AdHocRuleInput. Returns ok=false for native or excluded issues.
func classifyExternalIssue(data json.RawMessage) (scanreport.ExternalIssueInput, scanreport.AdHocRuleInput, bool) {
	status := strings.ToUpper(extractField(data, "status"))
	resolution := strings.ToUpper(extractField(data, "resolution"))
	if status == "CLOSED" || resolution == "FIXED" {
		return scanreport.ExternalIssueInput{}, scanreport.AdHocRuleInput{}, false
	}
	rule := extractField(data, "rule")
	repo, key := splitRule(rule)
	if repo == "" {
		return scanreport.ExternalIssueInput{}, scanreport.AdHocRuleInput{}, false
	}
	if !strings.HasPrefix(repo, "external_") && sonarCloudRuleRepos[repo] {
		return scanreport.ExternalIssueInput{}, scanreport.AdHocRuleInput{}, false
	}
	engineID := strings.TrimPrefix(repo, "external_")
	issueType := extractField(data, "type")
	severity := extractField(data, "severity")
	cleanCode := extractField(data, "cleanCodeAttribute")
	effort := extractField(data, "effort")
	if effort == "" {
		effort = extractField(data, "debt")
	}
	impacts := extractImpactInputs(data, "impacts")
	return scanreport.ExternalIssueInput{
		EngineID:           engineID,
		RuleID:             key,
		Message:            extractField(data, "message"),
		Severity:           severity,
		Type:               issueType,
		StartLine:          issueStartLine(data),
		EndLine:            issueEndLine(data),
		StartOff:           extractInt32(data, "textRange", "startOffset"),
		EndOff:             extractInt32(data, "textRange", "endOffset"),
		Component:          extractField(data, "component"),
		CreationDate:       parseISODate(extractField(data, "creationDate")),
		Effort:             effort,
		CleanCodeAttribute: cleanCode,
		Impacts:            impacts,
	}, scanreport.AdHocRuleInput{
		EngineID:           engineID,
		RuleID:             key,
		Name:               key,
		Description:        fmt.Sprintf("Rule from %s plugin", engineID),
		Severity:           severity,
		Type:               issueType,
		CleanCodeAttribute: cleanCode,
		Impacts:            impacts,
	}, true
}

// issueStartLine and issueEndLine return an issue's lines, preferring its
// textRange and falling back to the bare "line" field when it has none, as
// loadExtractedHotspots does. Issues raised with a line but no range (for
// example by AI-reported rules such as hunter-agent) would otherwise be
// replayed with no location at all, and the metadata sync, which matches
// issues by line, could never find their counterpart.
func issueStartLine(data json.RawMessage) int32 {
	if l := extractInt32(data, "textRange", "startLine"); l > 0 {
		return l
	}
	return extractInt32Field(data, "line")
}

func issueEndLine(data json.RawMessage) int32 {
	if extractInt32(data, "textRange", "startLine") > 0 {
		return extractInt32(data, "textRange", "endLine")
	}
	return extractInt32Field(data, "line")
}

// extractImpactInputs parses an MQR "impacts" array (e.g. from
// api/issues/search) into ImpactInput pairs. Returns nil when absent.
func extractImpactInputs(data json.RawMessage, field string) []scanreport.ImpactInput {
	var obj map[string]json.RawMessage
	if json.Unmarshal(data, &obj) != nil {
		return nil
	}
	raw, ok := obj[field]
	if !ok {
		return nil
	}
	var arr []struct {
		SoftwareQuality string `json:"softwareQuality"`
		Severity        string `json:"severity"`
	}
	if json.Unmarshal(raw, &arr) != nil {
		return nil
	}
	out := make([]scanreport.ImpactInput, 0, len(arr))
	for _, im := range arr {
		out = append(out, scanreport.ImpactInput{SoftwareQuality: im.SoftwareQuality, Severity: im.Severity})
	}
	return out
}

// loadExtractedHotspots loads the Security Hotspots extracted from the source
// SonarQube Server for one branch.
//
// The returned HotspotInputs are converted into native issues by
// scanreport.ConvertHotspotsToIssues before they enter the report: SonarQube
// Cloud dropped hotspots on 2026-07-01 and turned the former hotspot rules
// into ordinary issue rules, so a hotspot has to migrate as an issue (#423).
// The review state is carried through here so the metadata-sync phase can
// reproduce it as issue triage.
func loadExtractedHotspots(e *Executor, serverURL, serverKey, branch string) []scanreport.HotspotInput {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	var hotspots []scanreport.HotspotInput
	for item := range scopedHotspotItems(e, scope) {
		ruleKey := extractField(item.Data, "ruleKey")
		if ruleKey == "" {
			// Try nested rule.key
			ruleKey = extractNestedRuleKey(item.Data)
		}
		repo, key := splitRule(ruleKey)
		// Prefer the full textRange (with column offsets) so the report
		// matches CloudVoyager / the real scanner; fall back to the bare
		// line when no textRange is present.
		startLine := extractInt32(item.Data, "textRange", "startLine")
		endLine := extractInt32(item.Data, "textRange", "endLine")
		startOff := extractInt32(item.Data, "textRange", "startOffset")
		endOff := extractInt32(item.Data, "textRange", "endOffset")
		if startLine == 0 {
			line := extractInt32Field(item.Data, "line")
			startLine = line
			endLine = line
		}
		hotspots = append(hotspots, scanreport.HotspotInput{
			Key:                      extractField(item.Data, "key"),
			CreationDate:             parseISODate(extractField(item.Data, "creationDate")),
			RuleRepo:                 repo,
			RuleKey:                  key,
			Message:                  extractField(item.Data, "message"),
			VulnerabilityProbability: extractField(item.Data, "vulnerabilityProbability"),
			Status:                   extractField(item.Data, "status"),
			Resolution:               extractField(item.Data, "resolution"),
			StartLine:                startLine,
			EndLine:                  endLine,
			StartOff:                 startOff,
			EndOff:                   endOff,
			Component:                extractField(item.Data, "component"),
		})
	}
	return hotspots
}

// convertHotspotsForReport turns extracted Security Hotspots into the native
// issues the scanner would have reported for the same rules.
//
// SonarQube Cloud has had no Security Hotspots since 2026-07-01 — the former
// hotspot rules are ordinary issue rules there — so every hotspot migrates as a
// native issue (#423). See scanreport.ConvertHotspotsToIssues for why no type
// and no impacts are stamped.
func convertHotspotsForReport(e *Executor, input importBranchInput, hotspots []scanreport.HotspotInput) []scanreport.IssueInput {
	hotspotIssues, ruleless := scanreport.ConvertHotspotsToIssues(hotspots)
	if ruleless > 0 {
		e.Logger.Warn("skipped hotspots with no resolvable rule key",
			"project", input.CloudKey, "branch", input.Branch, "skipped", ruleless)
	}
	return hotspotIssues
}

// dropHotspotsWithInactiveRules holds hotspot-derived issues to the same
// active-rule contract as native issues.
//
// They used to bypass it, on the reasoning that hotspots were "validated
// against hotspot rules, not the active-rule set" — true while the target had
// hotspots, false since 2026-07-01. Now that they are ordinary issues, an
// orphan hotspot rule aborts the whole report in the CE and takes every other
// finding on the branch down with it. Rules that Cloud retired outright rather
// than converting (e.g. python:S4823 and python:S4784, status REMOVED) land
// here: they are unmigratable, and dropping them is the only way the rest of
// the branch survives.
func dropHotspotsWithInactiveRules(e *Executor, input importBranchInput, sourceCount int, hotspotIssues []scanreport.IssueInput, activeRules []scanreport.ActiveRuleInput) []scanreport.IssueInput {
	kept, dropped := dropIssuesWithInactiveRules(hotspotIssues, activeRules)
	if dropped > 0 {
		e.Logger.Warn("dropped hotspots referencing inactive rules — these rules are not activatable on the target",
			"project", input.CloudKey, "branch", input.Branch, "dropped", dropped)
	}
	e.Logger.Info("converted security hotspots to issues",
		"project", input.CloudKey, "branch", input.Branch,
		"hotspots", sourceCount, "converted", len(kept), "droppedInactiveRule", dropped)
	return kept
}

func extractNestedRuleKey(data json.RawMessage) string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return ""
	}
	ruleRaw, ok := obj["rule"]
	if !ok {
		return ""
	}
	var rule map[string]json.RawMessage
	if err := json.Unmarshal(ruleRaw, &rule); err != nil {
		return ""
	}
	keyRaw, ok := rule["key"]
	if !ok {
		return ""
	}
	var key string
	json.Unmarshal(keyRaw, &key)
	return key
}

func loadExtractedComponents(e *Executor, serverURL, serverKey, branch string) []scanreport.ComponentInput {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	var components []scanreport.ComponentInput
	for item := range scopedExtractItems(e, "getProjectComponentTree", scope) {
		lines := extractInt32Field(item.Data, "lines")
		if lines == 0 {
			lines = extractMeasureInt32(item.Data, "ncloc")
		}
		components = append(components, scanreport.ComponentInput{
			Key:      extractField(item.Data, "key"),
			Name:     extractField(item.Data, "name"),
			Path:     extractField(item.Data, "path"),
			Language: extractField(item.Data, "language"),
			Lines:    lines,
		})
	}
	return components
}

// loadComponentMeasures reads the per-file measures extracted from
// /api/measures/component_tree (ncloc, comment_lines, complexity, ...) and
// returns them as MeasureInputs keyed by component. Without these, the
// packaged report carries no measures-*.pb, SonarCloud's CE computes a null
// project ncloc, and the migrated branch renders as "main branch is empty".
func loadComponentMeasures(e *Executor, serverURL, serverKey, branch string) []scanreport.MeasureInput {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	var measures []scanreport.MeasureInput
	for item, hdr := range scopedExtractItems(e, "getProjectComponentTree", scope) {
		key := hdr.Key
		if key == "" {
			continue
		}
		for _, m := range extractMeasurePairs(item.Data) {
			measures = append(measures, scanreport.MeasureInput{
				Component: key,
				MetricKey: m.metric,
				Value:     m.value,
			})
		}
	}
	return measures
}

type measurePair struct {
	metric string
	value  string
}

// extractMeasurePairs reads the "measures":[{"metric":..,"value":..}] array
// from a component-tree record. Measures with an empty value are skipped.
func extractMeasurePairs(data json.RawMessage) []measurePair {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	raw, ok := obj["measures"]
	if !ok {
		return nil
	}
	var arr []struct {
		Metric string `json:"metric"`
		Value  string `json:"value"`
	}
	if err := json.Unmarshal(raw, &arr); err != nil {
		return nil
	}
	out := make([]measurePair, 0, len(arr))
	for _, m := range arr {
		if m.Metric == "" || m.Value == "" {
			continue
		}
		out = append(out, measurePair{metric: m.Metric, value: m.Value})
	}
	return out
}

// blameLine is one run-length SCM entry: the source line where a commit run
// begins, plus its author/date/revision. /api/sources/scm omits lines whose
// blame matches the previous line, so each entry starts a run that continues
// until the next listed line (handled by scanreport.BuildChangesetsFromBlame).
type blameLine struct {
	Line     int32
	Author   string
	Date     time.Time
	Revision string
}

// loadExtractedSCM reads getProjectSCMData and returns per-component blame runs
// (sorted by line) for the given branch. The migrate side previously ignored
// this data and shipped synthetic changesets; loading it lets the report carry
// real per-line author/date/revision for the SonarCloud Code view.
func loadExtractedSCM(e *Executor, serverURL, serverKey, branch string) map[string][]blameLine {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	result := make(map[string][]blameLine)
	for item, hdr := range scopedExtractItems(e, "getProjectSCMData", scope) {
		key := hdr.Key
		if key == "" {
			continue
		}
		if lines := parseBlameLines(item.Data); len(lines) > 0 {
			result[key] = lines
		}
	}
	return result
}

// parseBlameLines parses the "scm":[[line,author,datetime,revision],...] array
// from a getProjectSCMData record into blameLines sorted by line.
func parseBlameLines(data json.RawMessage) []blameLine {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	raw, ok := obj["scm"]
	if !ok {
		return nil
	}
	var rows [][]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil
	}
	out := make([]blameLine, 0, len(rows))
	for _, r := range rows {
		if len(r) < 3 {
			continue
		}
		var line int32
		json.Unmarshal(r[0], &line) //nolint:errcheck
		var author, dateStr, rev string
		json.Unmarshal(r[1], &author)  //nolint:errcheck
		json.Unmarshal(r[2], &dateStr) //nolint:errcheck
		if len(r) >= 4 {
			json.Unmarshal(r[3], &rev) //nolint:errcheck
		}
		out = append(out, blameLine{
			Line:     line,
			Author:   author,
			Date:     parseISODate(dateStr),
			Revision: rev,
		})
	}
	slices.SortFunc(out, func(a, b blameLine) int {
		switch {
		case a.Line < b.Line:
			return -1
		case a.Line > b.Line:
			return 1
		default:
			return 0
		}
	})
	return out
}

// blameRunsFor converts extracted blame lines into BlameRuns, but only when the
// blame is meaningful — at least one line must carry a real author or revision.
// Projects analyzed without git history return blame with empty author AND
// revision for every line (only a date); for those we return nil so the caller
// falls back to a synthetic changeset rather than shipping empty blame.
func blameRunsFor(lines []blameLine) []scanreport.BlameRun {
	if len(lines) == 0 {
		return nil
	}
	meaningful := false
	runs := make([]scanreport.BlameRun, 0, len(lines))
	for _, l := range lines {
		if l.Line <= 0 {
			continue
		}
		if l.Author != "" || l.Revision != "" {
			meaningful = true
		}
		runs = append(runs, scanreport.BlameRun{
			StartLine: l.Line,
			Author:    l.Author,
			Date:      l.Date,
			Revision:  l.Revision,
		})
	}
	if !meaningful {
		return nil
	}
	return runs
}

// sonarCloudRuleRepos lists rule repositories known to exist in SonarCloud.
// Rules from external/third-party repos are excluded from the report to
// prevent CE processing errors.
var sonarCloudRuleRepos = map[string]bool{
	"common-java": true, "java": true, "squid": true, "javabugs": true,
	"javasecurity": true, "javaarchitecture": true,
	"common-js": true, "javascript": true, "typescript": true,
	"common-ts": true, "css": true, "web": true, "Web": true,
	"jssecurity": true, "tssecurity": true,
	"jsarchitecture": true, "tsarchitecture": true,
	"common-py": true, "python": true, "pythonbugs": true,
	"pythonenterprise": true, "pythonsecurity": true,
	"common-cs": true, "csharpsquid": true, "roslyn.sonaranalyzer.security.cs": true,
	"common-vbnet": true, "vbnet": true, "vbnetsecurity": true, "vb": true,
	"common-kotlin": true, "kotlin": true, "kotlinsecurity": true,
	"common-ruby": true, "ruby": true, "rubydre": true,
	"common-scala": true, "scala": true,
	"common-go": true, "go": true, "godre": true, "gosecurity": true,
	"common-php": true, "php": true, "phpsecurity": true,
	"common-swift": true, "swift": true,
	"common-c": true, "c": true, "cpp": true, "common-cpp": true,
	"common-objc": true, "objc": true,
	"common-xml": true, "xml": true,
	"common-html": true, "html": true,
	"common-text": true, "text": true, "secrets": true,
	"plsql": true, "tsql": true, "abap": true, "cobol": true, "rpg": true,
	"flex": true, "pli": true, "apex": true, "apexdre": true,
	"cloudformation": true, "terraform": true, "docker": true, "kubernetes": true,
	"azureresourcemanager": true, "ipython": true, "ipythonenterprise": true,
	"shell": true, "shelldre": true,
	"dart": true, "rust": true,
	"ansible": true, "githubactions": true,
	"groovydre": true,
	"json":      true, "yaml": true,
	"jcl": true,
}

// resolveProjectVersion reads the extracted project version for a specific
// project+branch combination. Returns the version string, or empty if not found
// (the caller's BuildMetadata defaults to "1.0.0").
func resolveProjectVersion(e *Executor, serverURL, serverKey, branch string) string {
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey, Branch: branch}
	// Streaming lets this stop at the first usable version rather than
	// scanning the rest of the corpus.
	for item := range scopedExtractItems(e, "getProjectVersions", scope) {
		version := extractField(item.Data, "version")
		if version != "" && version != "not provided" {
			return version
		}
	}
	return ""
}

// activeRulesCache holds loadExtractedActiveRules' result per server for the
// run. getActiveProfileRules is server-wide, so re-reading it for every
// branch only repeated the same scan (#690).
type activeRulesCache struct {
	mu       sync.Mutex
	byServer map[string][]scanreport.ActiveRuleInput
}

func newActiveRulesCache() *activeRulesCache {
	return &activeRulesCache{byServer: make(map[string][]scanreport.ActiveRuleInput)}
}

// loadExtractedActiveRules returns a fresh slice on every call: callers
// filter and remap it in place (filterRulesByLanguage,
// remapActiveRuleProfiles), so the cached copy must never be handed out.
func loadExtractedActiveRules(e *Executor, serverURL, serverKey string) []scanreport.ActiveRuleInput {
	c := e.activeRules
	if c == nil {
		return readExtractedActiveRules(e, serverURL)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	rules, ok := c.byServer[serverURL]
	if !ok {
		rules = readExtractedActiveRules(e, serverURL)
		c.byServer[serverURL] = rules
	}
	return slices.Clone(rules)
}

func readExtractedActiveRules(e *Executor, serverURL string) []scanreport.ActiveRuleInput {
	var rules []scanreport.ActiveRuleInput
	for item := range serverExtractItems(e, "getActiveProfileRules", serverURL) {
		rule := extractField(item.Data, "key")
		repo, key := splitRule(rule)
		// Only include rules from known SonarCloud repositories.
		if !sonarCloudRuleRepos[repo] {
			continue
		}
		rules = append(rules, scanreport.ActiveRuleInput{
			RuleRepo:    repo,
			RuleKey:     key,
			Severity:    extractField(item.Data, "severity"),
			QProfileKey: extractField(item.Data, "qProfile"),
			Language:    extractField(item.Data, "lang"),
		})
	}
	return rules
}

func loadExtractedQProfiles(e *Executor, serverURL, serverKey string) []scanreport.QProfileInfo {
	items, err := readExtractItems(e, "getProfiles")
	if err != nil {
		return nil
	}
	var profiles []scanreport.QProfileInfo
	for _, item := range items {
		if item.ServerURL != serverURL {
			continue
		}
		profiles = append(profiles, scanreport.QProfileInfo{
			Key:      extractField(item.Data, "key"),
			Name:     extractField(item.Data, "name"),
			Language: extractField(item.Data, "language"),
		})
	}
	return profiles
}

// buildSCProfileMap fetches quality profiles from SonarCloud and returns one
// per lower-cased language: the organization's default profile of the
// language, or the first one listed when no default is reported. Falls back
// to an empty map on error.
//
// The profile chosen here is the one the analysis report declares, and the
// Compute Engine drops every imported issue whose rule that profile does not
// activate. Taking the first profile listed (in name order) picked an
// unrelated custom profile in organizations with several profiles per
// language, and silently lost the issues of rules it does not activate.
func buildSCProfileMap(ctx context.Context, e *Executor, orgKey string) map[string]scanreport.QProfileInfo {
	profiles := make(map[string]scanreport.QProfileInfo)
	if e.Cloud == nil || e.Cloud.QualityProfiles == nil {
		return profiles
	}
	scProfiles, err := e.Cloud.QualityProfiles.Search(ctx, orgKey)
	if err != nil {
		e.Logger.Warn("failed to fetch SC profiles, falling back to extract profiles", "err", err)
		return profiles
	}
	isDefault := make(map[string]bool)
	for _, p := range scProfiles {
		lang := strings.ToLower(p.Language)
		if _, exists := profiles[lang]; exists && (isDefault[lang] || !p.IsDefault) {
			continue
		}
		profiles[lang] = qProfileInfo(p.Key, p.Name, lang, p.RulesUpdatedAt)
		isDefault[lang] = p.IsDefault
	}
	return profiles
}

// buildProjectSCProfileMap is buildSCProfileMap for one target project: the
// profile the project uses for each language (its explicitly assigned
// profile, or the organization default) wins over the organization-wide
// choice. api/qualityprofiles/search with a project returns exactly those
// profiles. On error the organization-wide map is used unchanged.
func buildProjectSCProfileMap(ctx context.Context, e *Executor, orgKey, projectKey string) map[string]scanreport.QProfileInfo {
	profiles := buildSCProfileMap(ctx, e, orgKey)
	if e.Raw == nil || projectKey == "" {
		return profiles
	}
	items, err := e.Raw.GetArray(ctx, "api/qualityprofiles/search", "profiles",
		url.Values{"organization": {orgKey}, "project": {projectKey}})
	if err != nil {
		e.Logger.Warn("failed to fetch the project's quality profiles, using the organization defaults",
			"project", projectKey, "err", err)
		return profiles
	}
	for _, item := range items {
		lang := strings.ToLower(extractField(item, "language"))
		if lang == "" {
			continue
		}
		profiles[lang] = qProfileInfo(extractField(item, "key"), extractField(item, "name"), lang,
			extractField(item, "rulesUpdatedAt"))
	}
	return profiles
}

func qProfileInfo(key, name, lang, rulesUpdatedAt string) scanreport.QProfileInfo {
	var rulesUpdated time.Time
	if rulesUpdatedAt != "" {
		rulesUpdated, _ = time.Parse(time.RFC3339, rulesUpdatedAt)
	}
	return scanreport.QProfileInfo{Key: key, Name: name, Language: lang, RulesUpdatedAt: rulesUpdated}
}

// buildProjectQProfiles returns the SC QProfileInfo values for each language
// present in the project.
func buildProjectQProfiles(projectLangs map[string]bool, scProfileByLang map[string]scanreport.QProfileInfo) []scanreport.QProfileInfo {
	var qprofiles []scanreport.QProfileInfo
	for lang := range projectLangs {
		if scP, ok := scProfileByLang[lang]; ok {
			qprofiles = append(qprofiles, scP)
		}
	}
	return qprofiles
}

// remapActiveRuleProfiles rewrites each rule's QProfileKey to the matching SC
// profile key for its language.
func remapActiveRuleProfiles(rules []scanreport.ActiveRuleInput, scProfileByLang map[string]scanreport.QProfileInfo) {
	for i := range rules {
		lang := strings.ToLower(rules[i].Language)
		if scP, ok := scProfileByLang[lang]; ok {
			rules[i].QProfileKey = scP.Key
		}
	}
}

// dedupActiveRules removes duplicate active rules keyed by
// (RuleRepo, RuleKey, QProfileKey), keeping the first occurrence. After
// remapActiveRuleProfiles, multiple source profiles for a language share one
// SonarCloud profile key, so the same rule can appear more than once. The CE
// rejects a report that activates the same rule twice in a profile.
func dedupActiveRules(rules []scanreport.ActiveRuleInput) []scanreport.ActiveRuleInput {
	seen := make(map[string]bool, len(rules))
	out := make([]scanreport.ActiveRuleInput, 0, len(rules))
	for _, r := range rules {
		k := r.RuleRepo + "|" + r.RuleKey + "|" + r.QProfileKey
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, r)
	}
	return out
}

// maxIssueEndLineByComponent returns, per component key, the largest text-range
// end line referenced by any issue across the given groups. A component's
// declared line count must never be smaller than this, or the CE rejects the
// report with an out-of-range line error — which happens when source (and thus
// the real line count) is unavailable for a branch and the count falls back to
// ncloc.
func maxIssueEndLineByComponent(native, hotspots []scanreport.IssueInput, external []scanreport.ExternalIssueInput) map[string]int32 {
	m := make(map[string]int32)
	bump := func(comp string, start, end int32) {
		if start > end {
			end = start
		}
		if comp != "" && end > m[comp] {
			m[comp] = end
		}
	}
	for _, iss := range native {
		bump(iss.Component, iss.StartLine, iss.EndLine)
	}
	for _, iss := range hotspots {
		bump(iss.Component, iss.StartLine, iss.EndLine)
	}
	for _, iss := range external {
		bump(iss.Component, iss.StartLine, iss.EndLine)
	}
	return m
}

// dropIssuesWithInactiveRules removes native issues whose (repo, key) is not in
// the active-rule set, returning the kept issues and the dropped count. An issue
// on a rule the analysis doesn't activate makes the CE abort the whole report,
// and could not be recreated on the target anyway.
func dropIssuesWithInactiveRules(issues []scanreport.IssueInput, activeRules []scanreport.ActiveRuleInput) (kept []scanreport.IssueInput, dropped int) {
	active := make(map[string]struct{}, len(activeRules))
	for _, r := range activeRules {
		active[r.RuleRepo+":"+r.RuleKey] = struct{}{}
	}
	kept = make([]scanreport.IssueInput, 0, len(issues))
	for _, iss := range issues {
		if _, ok := active[iss.RuleRepo+":"+iss.RuleKey]; ok {
			kept = append(kept, iss)
		} else {
			dropped++
		}
	}
	return kept, dropped
}

func buildChangesetMap(cr *scanreport.ComponentRef, components []scanreport.ComponentInput, pbSources map[int32]string, scmByComp map[string][]blameLine, date time.Time) map[int32]*pb.Changesets {
	changesets := make(map[int32]*pb.Changesets)
	for _, comp := range components {
		ref, ok := cr.Refs()[comp.Key]
		if !ok {
			continue
		}
		lineCount := 0
		if src, hasSrc := pbSources[ref]; hasSrc && src != "" {
			lineCount = strings.Count(src, "\n") + 1
		}
		if lineCount == 0 {
			lineCount = int(comp.Lines)
		}
		if lineCount <= 0 {
			continue
		}
		// Prefer real per-line SCM blame so the SonarCloud Code view shows who
		// changed each line and when (matching SonarQube Server). Fall back to
		// a synthetic changeset when the source has no usable blame for the file
		// (e.g. a project analyzed without git history — every line empty).
		if runs := blameRunsFor(scmByComp[comp.Key]); len(runs) > 0 {
			if cs := scanreport.BuildChangesetsFromBlame(ref, runs, lineCount, date); cs != nil {
				changesets[ref] = cs
				continue
			}
		}
		changesets[ref] = scanreport.BuildDefaultChangesets(ref, lineCount, date)
	}
	return changesets
}

func toExtractedIssues(issues []scanreport.IssueInput) []scanreport.ExtractedIssue {
	result := make([]scanreport.ExtractedIssue, 0, len(issues))
	for _, iss := range issues {
		result = append(result, scanreport.ExtractedIssue{
			Key:          iss.Key,
			Component:    iss.Component,
			CreationDate: iss.CreationDate,
			StartLine:    iss.StartLine,
			EndLine:      iss.EndLine,
		})
	}
	return result
}

func extIssuesToExtracted(extIssues []scanreport.ExternalIssueInput) []scanreport.ExtractedIssue {
	result := make([]scanreport.ExtractedIssue, 0, len(extIssues))
	for _, iss := range extIssues {
		result = append(result, scanreport.ExtractedIssue{
			Component:    iss.Component,
			CreationDate: iss.CreationDate,
			StartLine:    iss.StartLine,
			EndLine:      iss.EndLine,
		})
	}
	return result
}

// totalSourceLen returns the combined byte length of all extracted source. Zero
// means the source server returned no source for any component on this branch.
func totalSourceLen(sources []sourceRecord) int {
	total := 0
	for _, s := range sources {
		total += len(s.Source)
	}
	return total
}

func buildSourceLineCountMap(sources []sourceRecord) map[string]int {
	m := make(map[string]int, len(sources))
	for _, s := range sources {
		if s.Source != "" {
			m[s.Component] = strings.Count(s.Source, "\n") + 1
		}
	}
	return m
}

// buildSourceKeySet returns a set of component keys that have extracted source code.
func buildSourceKeySet(sources []sourceRecord) map[string]bool {
	keys := make(map[string]bool, len(sources))
	for _, s := range sources {
		keys[s.Component] = true
	}
	return keys
}

// filterComponentsWithSource returns only components that have matching source code.
func filterComponentsWithSource(components []scanreport.ComponentInput, sourceKeys map[string]bool) []scanreport.ComponentInput {
	var filtered []scanreport.ComponentInput
	for _, c := range components {
		if sourceKeys[c.Key] {
			filtered = append(filtered, c)
		}
	}
	return filtered
}

func countFilesByExt(components []scanreport.ComponentInput) map[string]int32 {
	counts := make(map[string]int32)
	for _, c := range components {
		if c.Language != "" {
			counts[strings.ToLower(c.Language)]++
		}
	}
	return counts
}

// parseISODate parses a SonarQube date string in RFC3339 or legacy UTC-offset format.
// Returns zero time on parse failure.
func parseISODate(dateStr string) time.Time {
	if dateStr == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, dateStr)
	if err != nil {
		t, err = time.Parse("2006-01-02T15:04:05-0700", dateStr)
	}
	if err != nil {
		return time.Time{}
	}
	return t
}

func splitRule(rule string) (string, string) {
	idx := strings.Index(rule, ":")
	if idx < 0 {
		return rule, ""
	}
	return rule[:idx], rule[idx+1:]
}

func extractInt32(data json.RawMessage, objectKey, fieldKey string) int32 {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return 0
	}
	nested, ok := obj[objectKey]
	if !ok {
		return 0
	}
	return extractInt32Field(nested, fieldKey)
}

func extractInt32Field(data json.RawMessage, key string) int32 {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return 0
	}
	raw, ok := obj[key]
	if !ok {
		return 0
	}
	var v int32
	json.Unmarshal(raw, &v)
	return v
}

// extractMeasureInt32 reads a numeric value from the "measures" array by metric key.
// The measures array format is: [{"metric":"ncloc","value":"50"}, ...]
func extractMeasureInt32(data json.RawMessage, metricKey string) int32 {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return 0
	}
	raw, ok := obj["measures"]
	if !ok {
		return 0
	}
	var measures []struct {
		Metric string `json:"metric"`
		Value  string `json:"value"`
	}
	if err := json.Unmarshal(raw, &measures); err != nil {
		return 0
	}
	for _, m := range measures {
		if m.Metric == metricKey {
			v, _ := strconv.ParseInt(m.Value, 10, 32)
			return int32(v)
		}
	}
	return 0
}

// collectProjectLanguages returns the set of languages present in the project's components.
func collectProjectLanguages(components []scanreport.ComponentInput) map[string]bool {
	langs := make(map[string]bool)
	for _, c := range components {
		if c.Language != "" {
			langs[strings.ToLower(c.Language)] = true
		}
	}
	return langs
}

// filterProfilesByLanguage keeps only profiles whose language is in the project.
func filterProfilesByLanguage(profiles []scanreport.QProfileInfo, langs map[string]bool) []scanreport.QProfileInfo {
	var filtered []scanreport.QProfileInfo
	for _, p := range profiles {
		if langs[strings.ToLower(p.Language)] {
			filtered = append(filtered, p)
		}
	}
	return filtered
}

// stripNullBytes removes all NUL characters (U+0000) from a source text string.
// PHP and other languages used in security-research projects (e.g. RCE / null-byte
// injection demo files) may embed NUL bytes deliberately. The SonarCloud Compute
// Engine cannot process source-<ref>.txt files that contain NULs: Java's string
// operations and the underlying database both reject them, producing
// "Visit of Component failed" CE task errors. Stripping NULs preserves the rest
// of the file content so issues and measures still migrate correctly.
func stripNullBytes(s string) string {
	if !strings.ContainsRune(s, 0) {
		return s // fast path — most files have no NUL bytes
	}
	return strings.ReplaceAll(s, "\x00", "")
}

// logWidenedLangs reports the languages widenLangsForFindingRules added to the
// report's language set. No-op when nothing was added.
func logWidenedLangs(e *Executor, input importBranchInput, added []string) {
	if len(added) == 0 {
		return
	}
	e.Logger.Info("widened report language set for cross-language analyzer findings",
		"project", input.CloudKey, "branch", input.Branch, "languages", added)
}

// widenLangsForFindingRules adds to projectLangs the languages of the active
// rules referenced by the given findings, so that language-filtering the
// active-rule set does not strip rules the report's own issues depend on.
// projectLangs is mutated in place; the sorted list of newly added languages
// is returned for logging (empty when nothing changed).
//
// Motivation (#456): projectLangs is derived from the language SonarQube
// assigned to each file component. Cross-language analyzers break that
// assumption — a secret-detection rule (language "secrets") raises issues in
// `.sh`, `.xml` and extension-less files, so "secrets" is absent from the
// component-derived set. filterRulesByLanguage then dropped all secrets active
// rules, and dropIssuesWithInactiveRules dropped every secrets issue, so those
// issues never reached the target and the tag/status sync had nothing to write
// onto.
//
// rules must be the UNFILTERED active-rule list (that is the only place a
// rule's language is known). A language is only added when the target
// organization actually exposes a quality profile for it: without a target
// profile the rules cannot be remapped to a valid qprofile key
// (remapActiveRuleProfiles) and the report's metadata would reference a
// SonarQube Server profile key the Compute Engine rejects. Findings whose
// language has no target profile keep being dropped by
// dropIssuesWithInactiveRules, which logs them.
func widenLangsForFindingRules(
	projectLangs map[string]bool,
	scProfileByLang map[string]scanreport.QProfileInfo,
	rules []scanreport.ActiveRuleInput,
	findingGroups ...[]scanreport.IssueInput,
) []string {
	if projectLangs == nil || len(rules) == 0 {
		return nil
	}
	langByRule := make(map[string]string, len(rules))
	for _, r := range rules {
		if r.Language == "" {
			continue
		}
		langByRule[r.RuleRepo+":"+r.RuleKey] = strings.ToLower(r.Language)
	}

	var added []string
	for _, group := range findingGroups {
		for _, f := range group {
			lang, ok := langByRule[f.RuleRepo+":"+f.RuleKey]
			if !ok || projectLangs[lang] {
				continue
			}
			if _, hasProfile := scProfileByLang[lang]; !hasProfile {
				continue
			}
			projectLangs[lang] = true
			added = append(added, lang)
		}
	}
	slices.Sort(added)
	return added
}

// filterRulesByLanguage keeps only active rules whose language is in the project.
func filterRulesByLanguage(rules []scanreport.ActiveRuleInput, langs map[string]bool) []scanreport.ActiveRuleInput {
	var filtered []scanreport.ActiveRuleInput
	for _, r := range rules {
		if langs[strings.ToLower(r.Language)] {
			filtered = append(filtered, r)
		}
	}
	return filtered
}
