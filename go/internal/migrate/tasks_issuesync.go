// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
	sqapi "github.com/sonar-solutions/sq-api-go"
	sqtypes "github.com/sonar-solutions/sq-api-go/types"
)

const resolutionFalsePositive = "FALSE-POSITIVE"

// issueMetadataSyncTasks returns the task definition for synchronising
// issue metadata (status transitions, comments, tags) from the extracted
// SonarQube Server data to the newly-created SonarQube Cloud issues.
//
// The task depends on importProjectData because Cloud issues only exist
// after the scan report has been processed by the CE.
func issueMetadataSyncTasks() []TaskDef {
	return []TaskDef{{
		Name:         "syncIssueMetadata",
		Editions:     common.AllEditions,
		Dependencies: []string{"importProjectData"},
		Run:          runSyncIssueMetadata,
	}}
}

// ---------------------------------------------------------------------------
// Domain types
// ---------------------------------------------------------------------------

// matchableIssue is a normalised issue representation used to pair source
// (SQS extract) issues with their Cloud counterparts. The struct is
// intentionally flat so that matching and filtering logic stays simple.
//
// Tags holds ONLY the user-added subset (issue.tags minus the rule's
// default tags+sysTags). The raw /api/issues/search response folds
// rule defaults into every issue's tags array, so the unsubtracted
// list is useless as a "manual triage" signal — see ruleTagDefaults
// (#352 follow-up). Tags is the *actionability* signal only.
//
// AllTags holds the issue's COMPLETE tag list as the source server
// reports it (rule defaults included). It is what actually gets
// written to the Cloud issue: /api/issues/set_tags REPLACES the tag
// list rather than merging into it, so writing only the user-added
// subset would strip the rule-default tags the Cloud issue carries
// from its own analysis (#456). Populated for source-side issues;
// empty for Cloud-side candidates.
//
// ManualSeverity mirrors the `manualSeverity` boolean on the SQ Server
// API response: true means a user has explicitly overridden the issue's
// severity vs the rule default.
//
// Branch is populated for source-side issues (from the
// getProjectIssuesFull extract's branch enrichment) and left empty for
// Cloud-side candidates. Used at sync time to log a per-project
// branch count so operators can see the project's shape.
//
// IssueStatus mirrors the modern unified `issueStatus` enum
// (SonarQube 10.4+ / MQR model: OPEN, CONFIRMED, FALSE_POSITIVE,
// ACCEPTED, FIXED). It is the authoritative triage signal and the only
// field that distinguishes an ACCEPTED issue from a legacy Won't Fix —
// an accepted issue reports status=RESOLVED, resolution=WONTFIX,
// issueStatus=ACCEPTED. Populated for source-side issues; left empty
// for Cloud candidates (the search response is consulted via
// Transitions instead). See #322.
//
// Transitions is the Cloud issue's available-transition list (from
// /api/issues/search?additionalFields=transitions). Populated only for
// Cloud-side candidates; used to verify the "accept" transition is
// offered before applying it (#322). Empty for source-side issues.
type matchableIssue struct {
	Key            string
	Rule           string
	Component      string
	Line           int
	Status         string
	Resolution     string
	IssueStatus    string
	Tags           []string
	AllTags        []string
	Comments       []issueComment
	Assignee       string
	ManualSeverity bool
	Branch         string
	Transitions    []string

	// Message, Type, Severity and Author feed the approximate-match scorer
	// (matchscore.go, issue #412) — they play no role in the transition /
	// comment / tag sync logic below.
	Message  string
	Type     string
	Severity string
	Author   string
}

// issueComment is a normalised comment attached to a matchableIssue.
type issueComment struct {
	Login     string
	HTMLText  string
	Markdown  string
	CreatedAt string
}

// issuePair binds a source SQS issue to its Cloud counterpart after matching.
type issuePair struct {
	source matchableIssue
	cloud  matchableIssue
}

// ---------------------------------------------------------------------------
// Matching helpers
// ---------------------------------------------------------------------------

// stripProjectKeyPrefix removes all leading colon-separated key segments
// from a SonarQube component path, returning the bare file path. SonarQube
// formats components as either:
//
//   - "projectKey:src/main/java/Foo.java"              (single-module), or
//   - "projectKey:moduleKey:src/main/java/Foo.java"    (multi-module / monorepo)
//
// SonarCloud has no module layer, so the cloud componentKeys search parameter
// must use only the bare file path. Segments are stripped left-to-right as
// long as the part before the ":" contains no "/" — a "/" means we have
// already reached the file path, which always starts with a directory name.
// This fixes matching failures for monorepo projects where the SQS extract
// records the module key as part of the component identifier but SonarCloud
// stores the issue at the plain file path.
func stripProjectKeyPrefix(component string) string {
	for {
		idx := strings.Index(component, ":")
		if idx < 0 {
			break
		}
		prefix := component[:idx]
		if strings.Contains(prefix, "/") {
			// Reached the file path — the prefix is a directory segment, stop.
			break
		}
		// prefix looks like a project/module key (no path separators); strip it.
		component = component[idx+1:]
	}
	return component
}

// ---------------------------------------------------------------------------
// Transition logic
// ---------------------------------------------------------------------------

// acceptTransition is the MQR-model transition that moves a Cloud issue
// into the ACCEPTED state. It supersedes the deprecated "wontfix"
// transition: applying "wontfix" lands the issue as Won't Fix, which the
// modern issue lifecycle surfaces differently from Accepted. SonarCloud
// is always the migration target and exposes "accept" (per SPEC-008), so
// accepted / won't-fix source issues map here. See issue #322.
const acceptTransition = "accept"

// getFallbackTransition maps an SQS issue to the Cloud transition name
// required to move the Cloud issue into the equivalent state.
//
// Precedence — most authoritative first:
//  1. issueStatus: the modern unified enum (SonarQube 10.4+ / MQR
//     model). It is the ONLY field that distinguishes ACCEPTED from a
//     legacy Won't Fix — an accepted issue reports status=RESOLVED,
//     resolution=WONTFIX, issueStatus=ACCEPTED. The previous code
//     checked resolution first and so mapped every ACCEPTED issue to
//     "wontfix", landing it as Won't Fix on Cloud (issue #322). Reading
//     issueStatus first fixes that.
//  2. resolution: legacy signal for pre-10.4 servers that emit no
//     issueStatus.
//  3. status: final legacy fallback.
//
// Accepted / won't-fix issues resolve to acceptTransition; availability
// of that transition on the specific Cloud issue is verified separately
// by resolveTransition, which leaves the issue OPEN (rather than
// mislabeling it) when "accept" is not offered.
//
// Returns "" when no transition is needed (e.g. OPEN issues).
func getFallbackTransition(issueStatus, resolution, status string) string {
	// 1. Modern unified issueStatus enum — most authoritative.
	switch strings.ToUpper(issueStatus) {
	case "ACCEPTED":
		return acceptTransition
	case "FALSE_POSITIVE":
		return "falsepositive"
	case "CONFIRMED":
		return "confirm"
	case "OPEN", "FIXED":
		// OPEN needs no transition; FIXED issues are excluded at load
		// time (no Cloud counterpart) and should not reach here.
		return ""
	}

	// 2. Legacy resolution-based priority (pre-10.4 servers that emit no
	// issueStatus). A genuine legacy WONTFIX keeps mapping to the
	// deprecated-but-still-accepted "wontfix" transition, per SPEC-008,
	// to avoid regressing pre-10.4 migrations. Only the MODERN
	// issueStatus=ACCEPTED case (handled above) routes to "accept";
	// modern accepted issues never reach here because issueStatus is
	// checked first.
	switch strings.ToUpper(resolution) {
	case resolutionFalsePositive:
		return "falsepositive"
	case "WONTFIX":
		return "wontfix"
	}

	// 3. Legacy status-based fallback.
	switch strings.ToUpper(status) {
	case "CONFIRMED":
		return "confirm"
	case "REOPENED":
		return "reopen"
	case "OPEN":
		return ""
	case "RESOLVED", "CLOSED":
		return "resolve"
	case "ACCEPTED":
		return acceptTransition
	case "FALSE_POSITIVE":
		return "falsepositive"
	case "IN_SANDBOX":
		return ""
	default:
		return ""
	}
}

// resolveTransition decides the Cloud transition to apply for a source
// issue, gating the MQR "accept" transition on its availability on the
// matched Cloud issue.
//
// cloudTransitions is the matched Cloud issue's available-transition
// list (from /api/issues/search?additionalFields=transitions). A
// non-empty list that does NOT contain "accept" means the Cloud issue
// cannot be accepted from its current state. Rather than downgrade to
// "wontfix" — which would mislabel the issue as Won't Fix — we leave it
// OPEN (return "") and report downgraded=true so the caller can log the
// fidelity loss (issue #322). An empty/unknown list is treated
// optimistically: we still attempt "accept" and let do_transition +
// isExpectedTransitionError absorb a rejection.
func resolveTransition(src matchableIssue, cloudTransitions []string) (transition string, downgraded bool) {
	desired := getFallbackTransition(src.IssueStatus, src.Resolution, src.Status)
	if desired == acceptTransition && len(cloudTransitions) > 0 && !slices.Contains(cloudTransitions, acceptTransition) {
		return "", true
	}
	return desired, false
}

// ---------------------------------------------------------------------------
// Filtering
// ---------------------------------------------------------------------------

// metadataSyncTag is the idempotency marker applied to Cloud issues after
// their metadata has been synchronised. Its presence prevents redundant
// re-application on subsequent runs.
const metadataSyncTag = "metadata-synchronized"

// hasManualChanges returns true when the source issue carries metadata
// that should be propagated to Cloud — i.e. the issue was manually
// triaged on the source server. Issues that have never been touched
// are skipped to avoid unnecessary API calls.
//
// Triggers (per #350):
//   - Triage state: status ACCEPTED / FALSE_POSITIVE (modern unified
//     issueStatus enum, post-10.4), or legacy resolution FALSE-POSITIVE
//     / WONTFIX. CONFIRMED is intentionally excluded per the issue spec.
//   - manualSeverity == true on the API response — user has overridden
//     the rule's default severity.
//   - User-added tags (rule defaults already subtracted at load time).
//   - Any comment on the issue.
//
// Assignee was previously a trigger but was dropped per the issue spec:
// auto-assigned issues (e.g. via "default assignee") are common and
// inflate the actionable set without carrying real triage signal.
//
// #527 / --fast_sync note: syncProjectIssues only ever visits, tags, and
// back-links issues that pass this filter — an untouched issue (OPEN, no
// custom tags, no comments) never reaches the per-item Cloud lookup at
// all, unconditionally, regardless of the --fast_sync flag. So --fast_sync
// has no additional effect on the issue path today; its effect is visible
// only on the hotspot path (tasks_hotspotsync.go's syncOneHotspotAsIssue),
// which — unlike this one — still resolves and tags every hotspot by
// default so #423's identifiability guarantee holds even for hotspots
// with zero user changes.
func hasManualChanges(iss matchableIssue) bool {
	status := strings.ToUpper(iss.Status)
	resolution := strings.ToUpper(iss.Resolution)
	issueStatus := strings.ToUpper(iss.IssueStatus)
	// Modern unified issueStatus enum (10.4+) is the authoritative
	// triage signal: an accepted issue can report status=RESOLVED (or
	// OPEN) with the triage state living only in issueStatus, so check
	// it directly rather than relying on the legacy fields (#322).
	if issueStatus == "ACCEPTED" || issueStatus == "FALSE_POSITIVE" {
		return true
	}
	if status == "ACCEPTED" || status == "FALSE_POSITIVE" {
		return true
	}
	if resolution == resolutionFalsePositive || resolution == "WONTFIX" {
		return true
	}
	if iss.ManualSeverity {
		return true
	}
	if len(iss.Tags) > 0 {
		return true
	}
	if len(iss.Comments) > 0 {
		return true
	}
	return false
}

// actionableReasonBreakdown counts each issue under EVERY signal it
// trips (an issue with both ACCEPTED status and a user tag is counted
// once under acceptedOrFP and once under customTags). The numbers
// therefore sum to ≥ len(actionable). Surfaced at INFO at the start
// of the per-project sync so operators can see what's driving the
// migration cost.
type actionableReasonBreakdown struct {
	acceptedOrFP   int
	accepted       int
	falsePositive  int
	wontFix        int
	customTags     int
	manualSeverity int
	comments       int
}

func classifyActionableReasons(actionable []matchableIssue) actionableReasonBreakdown {
	var b actionableReasonBreakdown
	for _, iss := range actionable {
		b.add(iss)
	}
	return b
}

// add tallies every reason one actionable issue trips.
func (b *actionableReasonBreakdown) add(iss matchableIssue) {
	b.addStatus(iss)
	b.comments += boolToInt(len(iss.Comments) > 0)
	b.customTags += boolToInt(len(iss.Tags) > 0)
	b.manualSeverity += boolToInt(iss.ManualSeverity)
}

// addStatus tallies the triage-status reasons for one issue.
func (b *actionableReasonBreakdown) addStatus(iss matchableIssue) {
	status := strings.ToUpper(iss.Status)
	resolution := strings.ToUpper(iss.Resolution)
	issueStatus := strings.ToUpper(iss.IssueStatus)
	isAccepted := issueStatus == "ACCEPTED" || status == "ACCEPTED"
	isFP := issueStatus == "FALSE_POSITIVE" || status == "FALSE_POSITIVE" || resolution == resolutionFalsePositive
	isWontFix := resolution == "WONTFIX"
	b.acceptedOrFP += boolToInt(isAccepted || isFP || isWontFix)
	b.accepted += boolToInt(isAccepted)
	b.falsePositive += boolToInt(isFP)
	b.wontFix += boolToInt(isWontFix && !isAccepted && !isFP)
}

func boolToInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

// countDistinctBranches returns the number of unique branch names in
// the source issues for a project. Reported at sync start so operators
// can see project shape (single-branch vs. fan-out across feature
// branches) when reading the log.
func countDistinctBranches(issues []matchableIssue) int {
	seen := make(map[string]struct{})
	for _, iss := range issues {
		if iss.Branch != "" {
			seen[iss.Branch] = struct{}{}
		}
	}
	return len(seen)
}

// ---------------------------------------------------------------------------
// Backoff / Cloud indexing wait
// ---------------------------------------------------------------------------

// waitForCloudIndexing polls fetchFn with exponential backoff until a
// non-zero total is returned or the maximum number of retries is exhausted.
//
// This accommodates the delay between CE task completion and the issues
// becoming searchable via /api/issues/search. If the max retries are
// exhausted without results the function returns nil (non-fatal) so the
// sync proceeds with zero matches — the alternative would be a hard
// failure that blocks later projects unnecessarily.
//
// A zero count is ambiguous on its own — it means either "not searchable
// yet, keep waiting" or "this project genuinely has no issues on the
// target, and the count can never rise." This function does not try to
// tell the two apart; callers must rule the second case out BEFORE calling
// it, using submittedIssueIndex.nothingSubmitted (#597), and skip the call entirely
// when nothing was submitted. See that function's doc comment for why: a
// project whose every finding was dropped on an inactive target rule
// burned the full 8m17s backoff here and then did nothing, on 7 of the 17
// migrate runs archived for #597.
//
// An earlier version of this fix tried to resolve the ambiguity inside
// this function, by probing whether the target branch had a completed
// analysis. That probe was wrong: SonarQube Cloud's Compute Engine writes
// a branch's analysisDate as soon as the CE task itself finishes, which is
// exactly the event this wait exists to wait *past* — every project's
// analysisDate is already set by the time either sync task starts, so the
// probe returned true on attempt 1 regardless of whether search indexing
// had caught up, silently removing the wait for the very case (real
// indexing lag) it was built to survive. Caught in review on #620.
//
// Retries are logged (task/project-scoped) because the backoff can run up
// to ~8 minutes (10+20+40+60*7s) with no other activity for this project:
// without a log line here, that wait is indistinguishable from a hang —
// the run-wide progress percentage can't move either, since it only
// advances once this project's whole sync completes.
func waitForCloudIndexing(ctx context.Context, logger *slog.Logger, task, projectKey string, fetchFn func() (int, error)) error {
	const (
		initialDelay = 10 * time.Second
		maxDelay     = 60 * time.Second
		maxRetries   = 10
	)

	delay := initialDelay
	for attempt := 0; attempt < maxRetries; attempt++ {
		total, err := fetchFn()
		if err != nil {
			return err
		}
		if total > 0 {
			return nil
		}
		logger.Info(fmt.Sprintf("%s: waiting for Cloud indexing to catch up", task),
			"project", projectKey, "attempt", attempt+1, "max_attempts", maxRetries, "retry_in", delay)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		// Exponential backoff capped at maxDelay.
		delay = delay * 2
		if delay > maxDelay {
			delay = maxDelay
		}
	}
	// Non-fatal: proceed with 0 matches.
	return nil
}

// submittedIssueIndex records, per target project, how many findings
// importProjectData packaged into that project's scanner reports during
// this run (#597): native issues, hotspots converted to issues, and
// external issues, all after dropIssuesWithInactiveRules.
//
// It exists so syncIssueMetadata and syncHotspotMetadata can rule out the
// one case where a zero issue count on the target is a fact rather than
// indexing lag, and skip waitForCloudIndexing for it. The signal comes from
// the source side on purpose. Both target-side signals tried are wrong:
// the issue count is subject to the very lag the wait exists for, and a
// branch's analysisDate is set the moment the CE task finishes, before
// indexing (#620 review).
//
// Built once per task by loadSubmittedIssueIndex, the same way
// loadRuleTagDefaults builds its index, and read-only afterwards, so it is
// safe to share across the per-project fan-out.
//
// The zero value means "nothing known", and nothingSubmitted then always
// reports false, so a caller that has no index keeps the original
// always-wait behaviour. The standalone sync-issues command relies on that:
// it never runs importProjectData, so it has no records to read.
type submittedIssueIndex struct {
	loaded bool
	// counts sums submitted_issues per cloud_project_key.
	counts map[string]int
	// unknown marks a project with at least one record that carries no
	// submitted_issues field, i.e. one written before #597 and read back by
	// a resumed run. Its true count is unknowable, so it keeps waiting.
	unknown map[string]bool
}

// loadSubmittedIssueIndex reads every importProjectData record once.
//
// A read failure is logged and yields the zero value, which falls back to
// waiting for every project. It must not yield "nothing submitted": that
// is the least conservative answer available, and an I/O error is no
// evidence for it.
func loadSubmittedIssueIndex(e *Executor) submittedIssueIndex {
	records, err := e.Store.ReadAll("importProjectData")
	if err != nil {
		e.Logger.Warn("could not read importProjectData results; every project will wait for Cloud indexing as before",
			"err", err)
		return submittedIssueIndex{}
	}
	idx := submittedIssueIndex{loaded: true, counts: map[string]int{}, unknown: map[string]bool{}}
	for _, rec := range records {
		key := extractField(rec, "cloud_project_key")
		if key == "" {
			continue
		}
		n, ok := submittedIssuesField(rec)
		if !ok {
			idx.unknown[key] = true
		}
		idx.counts[key] += n
	}
	return idx
}

// submittedIssuesField reads a record's submitted_issues value, and whether
// the field was present at all.
func submittedIssuesField(rec json.RawMessage) (int, bool) {
	var r struct {
		SubmittedIssues *int `json:"submitted_issues"`
	}
	if err := json.Unmarshal(rec, &r); err != nil || r.SubmittedIssues == nil {
		return 0, false
	}
	return *r.SubmittedIssues, true
}

// nothingSubmitted reports whether cloudKey is known to have had zero
// findings submitted to the target in this run, so waitForCloudIndexing
// can be skipped. It is true only when the index loaded, the project has
// at least one import record, every one of those records carries the
// field, and they sum to zero. Anything less certain reports false and the
// caller waits exactly as it did before #597.
func (x submittedIssueIndex) nothingSubmitted(cloudKey string) bool {
	if !x.loaded || x.unknown[cloudKey] {
		return false
	}
	n, seen := x.counts[cloudKey]
	return seen && n == 0
}

// ---------------------------------------------------------------------------
// Expected error classification
// ---------------------------------------------------------------------------

// isExpectedTransitionError returns true for API errors that are harmless
// and expected during transition replay. Cloud returns 400 when a transition
// is invalid for the current issue state — this is normal because the Cloud
// issue may already be in the target state from a previous run or because the
// available transitions differ between SQ and SC.
func isExpectedTransitionError(err error) bool {
	var apiErr *sqapi.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == 400
}

// ---------------------------------------------------------------------------
// Main task entry point
// ---------------------------------------------------------------------------

// runSyncIssueMetadata iterates every migrated project and synchronises
// the issue metadata (transitions, comments, tags) from the SQS extract
// to the corresponding Cloud issues.
//
// Rule-default tags are indexed ONCE up front and shared across all
// projects — the index is read-only after construction so it's safe
// to fan out concurrently.
func runSyncIssueMetadata(ctx context.Context, e *Executor) error {
	counter := TaskCounterFromContext(ctx)
	ruleDefaults := loadRuleTagDefaults(e)
	submitted := loadSubmittedIssueIndex(e)
	err := forEachMigrateItem(ctx, e, "syncIssueMetadata", "createProjects",
		func(ctx context.Context, item json.RawMessage, w *common.ChunkWriter) error {
			if isFailedMigrateRecord(item) {
				return nil
			}
			cloudKey := extractField(item, "cloud_project_key")
			orgKey := extractField(item, "sonarcloud_org_key")
			serverURL := extractField(item, "server_url")
			serverKey := extractField(item, "key")
			if cloudKey == "" || orgKey == "" {
				return nil
			}
			stats := syncProjectIssues(ctx, e, syncIssuesInput{
				CloudKey: cloudKey, OrgKey: orgKey, ServerURL: serverURL, ServerKey: serverKey,
				Counter: counter, RuleDefaults: ruleDefaults, Submitted: submitted,
			})
			return w.WriteOne(issueSyncRecord(cloudKey, stats))
		})
	return err
}

// projectSyncStats is the per-project breakdown reported back from
// syncProjectIssues / syncProjectHotspots for #356. A counts case a
// (1 cloud counterpart on the same line — synced); B counts case b
// (>1 counterparts on the same line — ambiguous, skipped); C counts
// case c (no counterpart on the source's line — skipped). Actionable
// is the size of the input set, so A+B+C+AckDemoted ≤ Actionable
// (some pairs may short-circuit before classification, e.g. lookup
// errors).
//
// AckDemoted (#323) is hotspot-only: a hotspot whose source resolution
// is ACKNOWLEDGED. SonarQube Cloud has no equivalent resolution, so
// the hotspot is left in its default TO_REVIEW state. It IS NOT
// counted in A — "synced" is reserved for hotspots whose status was
// fully preserved on Cloud.
//
// SourceTotal and Reasons are issue-only: the number of source issues
// considered, and why each actionable issue was actionable. They let the
// migration report — and the predictive report, which computes the same
// numbers from the extract — say how many false-positive / accepted /
// commented issues the sync covers.
type projectSyncStats struct {
	Actionable  int64
	A           int64
	B           int64
	C           int64
	AckDemoted  int64
	SourceTotal int64
	Reasons     actionableReasonBreakdown
}

// issueSyncRecord is the per-project syncIssueMetadata JSONL record. Shared
// by the real task and by IssueSyncTally (the predictive report), so the
// two can never disagree on its schema.
func issueSyncRecord(cloudKey string, stats projectSyncStats) json.RawMessage {
	r := stats.Reasons
	record, _ := json.Marshal(map[string]any{
		"cloud_project_key":        cloudKey,
		"synced":                   stats.A,
		"line_mismatch":            stats.B,
		"not_found":                stats.C,
		"actionable":               stats.Actionable,
		"source_total":             stats.SourceTotal,
		"by_status_accepted":       r.accepted,
		"by_status_false_positive": r.falsePositive,
		"by_status_wont_fix":       r.wontFix,
		"by_manual_severity":       r.manualSeverity,
		"by_tag":                   r.customTags,
		"by_comment":               r.comments,
	})
	return record
}

// syncIssuesInput bundles syncProjectIssues' per-project arguments,
// keeping it under go:S107's parameter-count limit (#620 review) and
// matching syncHotspotInput's existing shape for the sibling task.
type syncIssuesInput struct {
	CloudKey, OrgKey, ServerURL, ServerKey string
	Counter                                *TaskCounter
	RuleDefaults                           *ruleTagDefaults
	// Submitted is shared across every project in the task (#597). Its
	// zero value keeps the original always-wait behaviour.
	Submitted submittedIssueIndex
}

// ---------------------------------------------------------------------------
// Per-project sync
// ---------------------------------------------------------------------------

// syncProjectIssues handles the full issue-metadata sync for a single project:
//
//  1. Load + pre-filter source issues (only "actionable" via hasManualChanges)
//  2. Wait for Cloud indexing to complete
//  3. For each actionable source issue, search Cloud scoped to its file + rule
//  4. Resolve by line: 1 hit → sync, 0 hits → not_found, >1 → line_mismatch
//  5. Persist per-project a/b/c stats
//
// Replaces the previous fetch-all + FIFO match scheme (#356). The old
// approach paginated /api/issues/search across every cloud issue in the
// project (10k cap, O(cloud) per project regardless of source size);
// the new approach issues one targeted search per ACTIONABLE source
// issue and resolves it in memory. For projects where actionable is in
// the dozens, this is dramatically faster — and the 10k cap no longer
// bites large projects whose total issue count exceeds it.
func syncProjectIssues(ctx context.Context, e *Executor, input syncIssuesInput) projectSyncStats {
	var stats projectSyncStats

	// 1. Load source issues + pre-filter to actionable.
	sourceIssues := loadMatchableIssues(e, input.ServerURL, input.ServerKey, input.RuleDefaults)
	if len(sourceIssues) == 0 {
		e.Logger.Debug("syncIssueMetadata: no source issues", "project", input.CloudKey)
		return stats
	}
	var actionable []matchableIssue
	for _, s := range sourceIssues {
		if hasManualChanges(s) {
			actionable = append(actionable, s)
		}
	}
	stats.Actionable = int64(len(actionable))
	stats.SourceTotal = int64(len(sourceIssues))
	if len(actionable) == 0 {
		e.Logger.Debug("syncIssueMetadata: no actionable source issues after filter", "project", input.CloudKey, "source_total", len(sourceIssues))
		return stats
	}

	// Logged before the indexing wait so the operator sees what the sync will
	// do (and why) even while the wait is running.
	breakdown := classifyActionableReasons(actionable)
	stats.Reasons = breakdown
	e.Logger.Info(fmt.Sprintf("syncIssueMetadata: %d of %d source issues eligible for sync "+
		"(status: %d [accepted %d, false-positive %d, won't-fix %d], manual severity: %d, tags: %d, comments: %d; "+
		"an issue is counted under every reason it matches)",
		len(actionable), len(sourceIssues), breakdown.acceptedOrFP, breakdown.accepted, breakdown.falsePositive,
		breakdown.wontFix, breakdown.manualSeverity, breakdown.customTags, breakdown.comments),
		"project", input.CloudKey,
		"source_total", len(sourceIssues),
		"eligible", len(actionable),
		"branches", countDistinctBranches(sourceIssues),
		"by_status", breakdown.acceptedOrFP,
		"by_status_accepted", breakdown.accepted,
		"by_status_false_positive", breakdown.falsePositive,
		"by_status_wont_fix", breakdown.wontFix,
		"by_manual_severity", breakdown.manualSeverity,
		"by_tag", breakdown.customTags,
		"by_comment", breakdown.comments,
	)

	// 2. Wait for Cloud indexing — proves the CE task is done so per-
	// issue searches return real data. Skipped up front when this run's
	// import submitted zero findings for the project: the target's issue
	// count can then never rise, so every retry would be pure waste (#597).
	if e.SkipIndexingWait {
		e.Logger.Debug("syncIssueMetadata: standalone run, not waiting for Cloud indexing", "project", input.CloudKey)
	} else if input.Submitted.nothingSubmitted(input.CloudKey) {
		e.Logger.Info("syncIssueMetadata: import submitted no findings for this project, nothing to wait for",
			"project", input.CloudKey)
	} else if err := waitForCloudIndexing(ctx, e.Logger, "syncIssueMetadata", input.CloudKey, func() (int, error) {
		params := url.Values{}
		params.Set("componentKeys", input.CloudKey)
		params.Set("organization", input.OrgKey)
		return e.Cloud.Issues.Count(ctx, params)
	}); err != nil {
		logAPIWarn(e.Logger, "syncIssueMetadata: indexing wait failed", err, "project", input.CloudKey)
		return stats
	}

	// 3 + 4. Per-actionable-source: targeted search, resolve by line,
	// dispatch. Counted via atomics on the shared stats. Race-safety:
	// the actionable slice is read-only, each goroutine receives one
	// source by value, and stats.{A,B,C} use atomic adds.
	// Public base URL for back-links — prefer the SQS sonar.core.serverBaseURL
	// setting over the (often localhost) connection URL (#321).
	baseURL := resolveSourceBaseURL(e, input.ServerURL)

	var a, b, c atomic.Int64
	label := "Project key " + input.CloudKey + " issue sync:"
	// Bounded, not dynamic: this loop is nested inside
	// runSyncIssueMetadata's own per-project fan-out, so both levels
	// reading Current() would put Current()² calls in flight — see
	// nestedSyncLoopConcurrency.
	runProjectSyncLoopBounded(ctx, e, actionable, label, 20, nestedSyncLoopConcurrency,
		func(gctx context.Context, src matchableIssue) {
			defer e.countIssueSynced()
			outcome := resolveAndSyncIssue(gctx, e, input.CloudKey, input.OrgKey, baseURL, input.ServerKey, src, input.Counter)
			switch outcome {
			case syncOutcomeSynced:
				a.Add(1)
			case syncOutcomeLineMismatch:
				b.Add(1)
			case syncOutcomeNotFound:
				c.Add(1)
			}
		})
	stats.A = a.Load()
	stats.B = b.Load()
	stats.C = c.Load()
	// Surface unmatched triaged issues at WARN. Each unmatched pair means a
	// manually triaged source issue whose status, comments and tags were NOT
	// migrated — previously only visible per-issue at DEBUG, which is how #456
	// (every "secrets" finding dropped from the scan report, so nothing to sync
	// onto) went unnoticed. The counts make the fidelity loss visible in a
	// default-verbosity run.
	if stats.B+stats.C > 0 {
		e.Logger.Warn("syncIssueMetadata: triaged source issues without a unique Cloud counterpart — their status, comments and tags were NOT migrated (run with --debug for the per-issue rule/file/line)",
			"project", input.CloudKey,
			"actionable", stats.Actionable,
			"synced", stats.A,
			"ambiguous_line", stats.B,
			"not_found", stats.C,
		)
	}
	return stats
}

// syncOutcome is the per-source classification produced by
// resolveAndSyncIssue (#356).
type syncOutcome int

const (
	// syncOutcomeSynced — exactly one cloud counterpart on the same
	// line; pair was sync'd (case a).
	syncOutcomeSynced syncOutcome = iota
	// syncOutcomeLineMismatch — multiple cloud counterparts on the
	// same line (case b); ambiguous, skipped.
	syncOutcomeLineMismatch
	// syncOutcomeNotFound — zero cloud counterparts on the source's
	// line (case c); unexpected for a freshly migrated project,
	// skipped.
	syncOutcomeNotFound
	// syncOutcomeLookupError — the per-source search call failed
	// (network, 5xx). Reported but not classified into a/b/c so a
	// noisy network doesn't pollute the near-perfect signal.
	syncOutcomeLookupError
	// syncOutcomeAckDemoted — hotspot-only (#323). The source hotspot
	// is REVIEWED/ACKNOWLEDGED; SonarQube Cloud has no equivalent
	// resolution so the cloud counterpart is left in TO_REVIEW. Not
	// counted as synced — the user-facing "synced" notion is reserved
	// for hotspots whose state was fully preserved.
	syncOutcomeAckDemoted
)

// resolveAndSyncIssue searches Cloud for counterparts of src, resolves
// to one by line, and dispatches the sync. Returns the case-a/b/c/lookup
// outcome.
func resolveAndSyncIssue(ctx context.Context, e *Executor, cloudKey, orgKey, baseURL, projectKey string, src matchableIssue, counter *TaskCounter) syncOutcome {
	filePath := stripProjectKeyPrefix(src.Component)
	if filePath == "" || src.Rule == "" || src.Line <= 0 {
		e.Logger.Debug("syncIssueMetadata: source issue not matchable", "key", src.Key, "rule", src.Rule, "component", src.Component, "line", src.Line)
		return syncOutcomeNotFound
	}
	candidates, err := findCloudIssueCandidates(ctx, e, cloudKey, orgKey, filePath, cloudRuleKey(src.Rule), src.Branch)
	if err != nil {
		logAPIWarn(e.Logger, "syncIssueMetadata: cloud candidate lookup failed", err,
			"project", cloudKey, "source_key", src.Key, "rule", src.Rule, "file", filePath, "branch", src.Branch)
		return syncOutcomeLookupError
	}
	target, outcome := classifyIssueCandidatesByScore(candidates, src)
	switch outcome {
	case syncOutcomeSynced:
		syncOnePair(ctx, e, issuePair{source: src, cloud: target}, baseURL, projectKey, counter)
	case syncOutcomeNotFound:
		e.Logger.Debug("syncIssueMetadata: no cloud counterpart matched", "source_key", src.Key, "rule", src.Rule, "file", filePath, "line", src.Line)
	case syncOutcomeLineMismatch:
		keys := make([]string, 0)
		for _, c := range candidates {
			keys = append(keys, c.Key)
		}
		e.Logger.Debug("syncIssueMetadata: multiple cloud counterparts matched, skipping", "source_key", src.Key, "rule", src.Rule, "file", filePath, "line", src.Line, "candidates", keys)
	}
	return outcome
}

// classifyIssueCandidatesByLine implements the case a/b/c decision
// from #356: among candidates returned by /api/issues/search, pick
// the one on the source's line. 1 → synced, 0 → not_found, n>1 →
// line_mismatch. Factored out so the per-pair logic is unit testable
// without HTTP mocking.
//
// Used by hotspot-sync (tasks_hotspotsync.go), which reuses the issue
// matcher against hotspots re-imported as ordinary Cloud issues (#423)
// but has no message/type/severity/author fields to feed the
// approximate scorer that resolveAndSyncIssue uses instead (#412).
func classifyIssueCandidatesByLine(candidates []matchableIssue, sourceLine int) (matchableIssue, syncOutcome) {
	var pick matchableIssue
	matches := 0
	for _, c := range candidates {
		if c.Line == sourceLine {
			matches++
			if matches == 1 {
				pick = c
			}
		}
	}
	switch matches {
	case 0:
		return matchableIssue{}, syncOutcomeNotFound
	case 1:
		return pick, syncOutcomeSynced
	default:
		return matchableIssue{}, syncOutcomeLineMismatch
	}
}

// cloudRuleKey returns the rule key a migrated issue carries on SonarQube
// Cloud. importProjectData replays an issue whose rule repository is not a
// SonarQube Cloud one (classifyExternalIssue) as an external issue, which
// SonarQube Cloud files under "external_<repo>:<key>". Searching the target
// with the source rule key would then never find it, and the issue's
// status, comments and tags would not be synced. Native and already
// external rule keys are returned unchanged.
func cloudRuleKey(rule string) string {
	repo, key := splitRule(rule)
	if repo == "" || strings.HasPrefix(repo, "external_") || sonarCloudRuleRepos[repo] {
		return rule
	}
	return "external_" + repo + ":" + key
}

// findCloudIssueCandidates queries /api/issues/search for cloud issues
// matching the given file path + rule on the given branch. Typical result
// set is 1–3 issues; pagination cost is dwarfed by the savings from no
// longer fetching every issue in the project.
//
// The branch parameter is essential for multi-branch projects: without it
// /api/issues/search resolves against the project's main branch only, so
// issues on non-main branches never find their cloud counterpart and go
// unsynced. Source and target branch names match 1:1 (the main branch is
// renamed to the source name on import — #428), so the source branch name
// is the correct cloud branch to search.
func findCloudIssueCandidates(ctx context.Context, e *Executor, cloudKey, orgKey, filePath, ruleKey, branch string) ([]matchableIssue, error) {
	params := url.Values{}
	params.Set("componentKeys", cloudKey+":"+filePath)
	params.Set("organization", orgKey)
	params.Set("rules", ruleKey)
	if branch != "" {
		params.Set("branch", branch)
	}
	// Same statuses we already use on the source side — we want to be
	// idempotent against issues that were already migrated in a prior
	// run (the cloud counterpart may be in ACCEPTED / FALSE_POSITIVE
	// state already).
	params.Set("issueStatuses", "OPEN,CONFIRMED,FALSE_POSITIVE,ACCEPTED")
	// Ask for the per-issue available-transition list so we can verify
	// the "accept" transition is offered before applying it (#322), and
	// the comment list so the source-link comment can be added
	// idempotently — including on issues already carrying the
	// metadata-synchronized tag from an earlier run (#321).
	params.Set("additionalFields", "transitions,comments")
	apiIssues, err := e.Cloud.Issues.SearchAll(ctx, params)
	if err != nil {
		return nil, err
	}
	out := make([]matchableIssue, 0, len(apiIssues))
	for _, ai := range apiIssues {
		out = append(out, apiIssueToMatchable(ai))
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Per-pair sync
// ---------------------------------------------------------------------------

// syncOnePair synchronises a single source-to-cloud issue pair.
// Operations are strictly sequential within the pair to maintain
// ordering guarantees (transition before comments before tags).
//
// Idempotency: if the cloud issue already carries the metadataSyncTag
// the pair is skipped entirely.
func syncOnePair(ctx context.Context, e *Executor, pair issuePair, baseURL, projectKey string, counter *TaskCounter) {
	cloudKey := pair.cloud.Key

	// The metadata-synchronized tag means the expensive metadata sync
	// (transition, comments, tags) already ran in a previous run. We still
	// ensure the source-link comment exists, because issues synced by an
	// earlier tool version carry the tag but no back-link (#321). The link
	// is idempotent — skipped when a cloud comment already contains it.
	if slices.Contains(pair.cloud.Tags, metadataSyncTag) {
		syncIssueSourceLink(ctx, e, cloudKey, baseURL, projectKey, pair.source.Key, pair.source.Branch, pair.cloud.Comments)
		return
	}

	transFailed := syncIssueTransition(ctx, e, cloudKey, pair.source, pair.cloud.Transitions)
	commentFailed := syncIssueComments(ctx, e, cloudKey, pair.source.Comments, pair.cloud.Comments, e.MaxIssueComments)
	// Source-link back to the original SonarQube Server issue, added as
	// the final comment so traceability survives the migration (#321).
	// Best-effort: a failure here (e.g. an upstream CDN/WAF rejecting the
	// URL-bearing comment body) must NOT fail the pair — the status,
	// comments and tags have already synced successfully.
	syncIssueSourceLink(ctx, e, cloudKey, baseURL, projectKey, pair.source.Key, pair.source.Branch, pair.cloud.Comments)
	tagsFailed := syncIssueTags(ctx, e, cloudKey, pair.source.tagsToApply(), pair.cloud.Tags)

	if transFailed || commentFailed || tagsFailed {
		counter.Fail()
	} else {
		counter.Success()
	}
}

// resolveSourceBaseURL returns the public base URL of the source SonarQube
// Server, used to build issue/hotspot back-links (#321). Preference order:
//
//  1. the SQS `sonar.core.serverBaseURL` global setting captured at extract
//     time (the operator-configured public URL), when non-empty;
//  2. the URL the tool connected to (source_url / --source_url).
//
// The connection URL is frequently http://localhost:9000 — useless as a
// click-through for engineers and liable to trip an upstream WAF's SSRF
// rules — so the configured public base URL is preferred. Trailing slash is
// trimmed. Safe for concurrent use (read-only extract access).
func resolveSourceBaseURL(e *Executor, serverURL string) string {
	if items, err := readExtractItems(e, "getServerSettings"); err == nil {
		for _, it := range items {
			if it.ServerURL != serverURL {
				continue
			}
			if extractField(it.Data, "key") != "sonar.core.serverBaseURL" {
				continue
			}
			if v := strings.TrimSpace(extractField(it.Data, "value")); v != "" {
				return strings.TrimRight(v, "/")
			}
		}
	}
	return strings.TrimRight(serverURL, "/")
}

// issueSourceLinkURL builds the SonarQube Server deep link back to the
// original issue, or "" when any component is missing. baseURL is the
// resolved public server base (see resolveSourceBaseURL); branch, when
// non-empty, scopes the link to the issue's source branch. #321.
func issueSourceLinkURL(baseURL, projectKey, issueKey, branch string) string {
	if baseURL == "" || projectKey == "" || issueKey == "" {
		return ""
	}
	base := strings.TrimRight(baseURL, "/")
	u := fmt.Sprintf("%s/project/issues?id=%s&issues=%s&open=%s",
		base, url.QueryEscape(projectKey), url.QueryEscape(issueKey), url.QueryEscape(issueKey))
	if branch != "" {
		u += "&branch=" + url.QueryEscape(branch)
	}
	return u
}

// issueSourceLinkMarker is the stable, per-issue-unique prefix used to
// detect an already-added source-link comment. Matching on this rather than
// the full URL avoids false negatives when the cloud API returns the comment
// with the URL's "&" HTML-escaped (which would duplicate the link on re-run).
const issueSourceLinkMarker = "Link to [Original issue]"

// syncIssueSourceLink posts a one-line "Link to [Original issue](…)" comment
// pointing back to the source SonarQube Server issue (#321). Idempotent:
// skipped when a comment already carries the marker. Best-effort — a failure
// (e.g. an upstream CDN/WAF rejecting the URL-bearing body) is logged
// concisely and never fails the issue sync.
func syncIssueSourceLink(ctx context.Context, e *Executor, cloudKey, baseURL, projectKey, sourceIssueKey, branch string, cloudComments []issueComment) {
	link := issueSourceLinkURL(baseURL, projectKey, sourceIssueKey, branch)
	if link == "" {
		return
	}
	if issueCommentsContain(cloudComments, issueSourceLinkMarker) {
		return
	}
	text := issueSourceLinkMarker + "(" + link + ")"
	if err := e.Cloud.Issues.AddComment(ctx, cloudKey, text); err != nil {
		e.Logger.Warn("syncIssueMetadata: could not add source-link comment (non-fatal)",
			"issue", cloudKey, "reason", sourceLinkErrSummary(err))
	}
}

// sourceLinkErrSummary collapses the verbose HTML body an upstream CDN/WAF
// (e.g. AWS CloudFront) returns on a 403 block into a short, actionable
// note, so the log isn't flooded with an HTML error page per issue.
func sourceLinkErrSummary(err error) string {
	s := err.Error()
	low := strings.ToLower(s)
	if strings.Contains(low, "<html") || strings.Contains(low, "cloudfront") ||
		strings.Contains(low, "request blocked") || strings.Contains(low, "403 error") {
		return "blocked by an upstream CDN/WAF (the comment body contains a URL the WAF rejected)"
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	return s
}

// issueCommentsContain reports whether any cloud comment's text contains substr.
func issueCommentsContain(cloudComments []issueComment, substr string) bool {
	for _, cc := range cloudComments {
		t := cc.Markdown
		if t == "" {
			t = cc.HTMLText
		}
		if strings.Contains(t, substr) {
			return true
		}
	}
	return false
}

// syncIssueTransition applies the status transition on the Cloud issue.
// cloudTransitions is the matched Cloud issue's available-transition list,
// used to gate the "accept" transition (see resolveTransition).
// Returns true if the transition failed with an unexpected error.
func syncIssueTransition(ctx context.Context, e *Executor, cloudKey string, src matchableIssue, cloudTransitions []string) bool {
	transition, downgraded := resolveTransition(src, cloudTransitions)
	if downgraded {
		// Fidelity loss surfaced explicitly per #322: the source issue
		// is ACCEPTED but the Cloud issue cannot take "accept", so we
		// leave it OPEN rather than mislabeling it as Won't Fix.
		e.Logger.Warn("syncIssueMetadata: 'accept' transition unavailable on Cloud issue; leaving it OPEN rather than mislabeling it Won't Fix",
			"issue", cloudKey,
			"source_issue_status", src.IssueStatus,
			"source_resolution", src.Resolution,
			"available_transitions", cloudTransitions)
	}
	if transition == "" {
		return false
	}
	e.Logger.Debug("syncIssueMetadata: transition", "issue", cloudKey, "transition", transition)
	if err := e.Cloud.Issues.DoTransition(ctx, cloudKey, transition); err != nil {
		if !isExpectedTransitionError(err) {
			logAPIWarn(e.Logger, "syncIssueMetadata: transition failed", err,
				"issue", cloudKey, "transition", transition)
			return true
		}
	}
	return false
}

// migratedIssueCommentPrefix is the marker prepended to every migrated issue comment.
// Its presence in a Cloud comment indicates that comment was already migrated.
const migratedIssueCommentPrefix = "[Migrated from"

// syncIssueComments migrates the source comments to the Cloud issue,
// capped to the maxComments most recent ones (#571) — every comment is an
// extra /api/issues/add_comment call, so an issue with a long discussion
// thread would otherwise put outsized pressure on SonarQube Cloud.
// Skips comments that are already present (idempotency via prefix match).
// Returns true if any comment failed to be added.
func syncIssueComments(ctx context.Context, e *Executor, cloudKey string, sourceComments []issueComment, cloudComments []issueComment, maxComments int) bool {
	var failed bool
	capped := capIssueComments(sourceComments, maxComments)
	if dropped := len(sourceComments) - len(capped); dropped > 0 {
		e.Logger.Debug("syncIssueMetadata: comments capped by max_issue_comments",
			"issue", cloudKey, "dropped", dropped, "max_issue_comments", maxComments)
	}
	for _, c := range capped {
		text := c.Markdown
		if text == "" {
			text = c.HTMLText
		}
		if text == "" {
			continue
		}
		prefix := fmt.Sprintf("[Migrated from %s", c.Login)
		if c.CreatedAt != "" {
			prefix += " on " + c.CreatedAt
		}
		prefix += "]\n\n"
		fullText := prefix + text

		if isAlreadyMigratedIssueComment(text, cloudComments) {
			continue
		}

		if err := e.Cloud.Issues.AddComment(ctx, cloudKey, fullText); err != nil {
			logAPIWarn(e.Logger, "syncIssueMetadata: add comment failed", err,
				"issue", cloudKey, "login", c.Login)
			failed = true
		}
	}
	return failed
}

// capIssueComments returns the maxComments most-recent entries of comments,
// in their original (chronological) order (#571). CreatedAt is an ISO-8601
// timestamp, so a lexical sort is also a chronological sort. maxComments <=
// 0 (including the -1 "no cap" sentinel — see ValidateMaxIssueComments) or
// a comments slice no longer than maxComments is returned unchanged —
// sorting is skipped so callers with few comments pay no extra cost.
//
// Stable and deterministic across re-runs: given the same source comments,
// it always keeps the same trailing subset, so a re-run's idempotency check
// (isAlreadyMigratedIssueComment) keeps working correctly.
func capIssueComments(comments []issueComment, maxComments int) []issueComment {
	if maxComments <= 0 || len(comments) <= maxComments {
		return comments
	}
	sorted := make([]issueComment, len(comments))
	copy(sorted, comments)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].CreatedAt < sorted[j].CreatedAt
	})
	return sorted[len(sorted)-maxComments:]
}

// isAlreadyMigratedIssueComment returns true when a migrated comment containing
// body already exists in the Cloud issue's comment list, preventing duplicates on re-run.
// Mirrors the hotspot pattern: checks for the migration prefix AND the original body text.
func isAlreadyMigratedIssueComment(body string, cloudComments []issueComment) bool {
	for _, cc := range cloudComments {
		ccText := cc.Markdown
		if ccText == "" {
			ccText = cc.HTMLText
		}
		if strings.Contains(ccText, migratedIssueCommentPrefix) && strings.Contains(ccText, body) {
			return true
		}
	}
	return false
}

// syncIssueTags writes the source issue's tags onto the Cloud issue, unioned
// with the tags the Cloud issue already carries, plus the idempotency marker.
// Returns true if the API call failed.
//
// /api/issues/set_tags REPLACES the tag list, so the union matters: sending
// only the source tags would drop the rule-default tags the Cloud analysis
// assigned, and sending only the user-added subset would drop both those and
// the source's own rule-default tags (#456).
func syncIssueTags(ctx context.Context, e *Executor, cloudKey string, sourceTags, cloudTags []string) bool {
	tags := mergeIssueTags(sourceTags, cloudTags)
	if err := e.Cloud.Issues.SetTags(ctx, cloudKey, tags); err != nil {
		logAPIWarn(e.Logger, "syncIssueMetadata: set tags failed", err, "issue", cloudKey)
		return true
	}
	return false
}

// mergeIssueTags returns the de-duplicated union of the source issue's tags and
// the Cloud issue's existing tags, with the metadataSyncTag idempotency marker
// appended. Blank entries are dropped and the result is sorted so the payload
// (and therefore the unit tests) is deterministic.
func mergeIssueTags(sourceTags, cloudTags []string) []string {
	seen := make(map[string]struct{}, len(sourceTags)+len(cloudTags)+1)
	out := make([]string, 0, len(sourceTags)+len(cloudTags)+1)
	add := func(t string) {
		t = strings.TrimSpace(t)
		if t == "" {
			return
		}
		if _, dup := seen[t]; dup {
			return
		}
		seen[t] = struct{}{}
		out = append(out, t)
	}
	for _, t := range cloudTags {
		add(t)
	}
	for _, t := range sourceTags {
		add(t)
	}
	add(metadataSyncTag)
	slices.Sort(out)
	return out
}

// tagsToApply returns the tag list to write onto the Cloud counterpart: the
// source issue's complete tag set when available, falling back to the
// user-added subset for records built before AllTags existed.
func (m matchableIssue) tagsToApply() []string {
	if len(m.AllTags) > 0 {
		return m.AllTags
	}
	return m.Tags
}

// ---------------------------------------------------------------------------
// Extract loaders
// ---------------------------------------------------------------------------

// ruleTagDefaults indexes the default tag set (rule.tags ∪ rule.sysTags)
// by serverURL → ruleKey. Issue extracts fold these defaults into every
// issue's `tags` array, so a plain `len(tags) > 0` check would treat
// every issue as user-tagged. Subtracting these defaults at load time
// keeps `matchableIssue.Tags` honest as a "user-added tags" signal
// (#352 follow-up).
type ruleTagDefaults struct {
	bySrv map[string]map[string]map[string]struct{}
}

// loadRuleTagDefaults reads the getRuleDetails extract and indexes
// each rule's default tag set. Safe to call when the extract is
// missing or empty — returns a non-nil receiver that simply yields no
// subtraction, in which case issue.Tags falls back to the raw API
// values (the pre-fix behaviour, no worse than what shipped).
func loadRuleTagDefaults(e *Executor) *ruleTagDefaults {
	return newRuleTagDefaults(serverAgnosticExtractItems(e, "getRuleDetails"))
}

// newRuleTagDefaults indexes getRuleDetails records. Split from
// loadRuleTagDefaults so the predictive report can build the same index
// straight from the extract, without an Executor.
func newRuleTagDefaults(items iter.Seq[structure.ExtractItem]) *ruleTagDefaults {
	r := &ruleTagDefaults{bySrv: make(map[string]map[string]map[string]struct{})}
	for item := range items {
		key := extractField(item.Data, "key")
		if key == "" {
			continue
		}
		defaults := make(map[string]struct{})
		for _, t := range extractStringArray(item.Data, "tags") {
			defaults[t] = struct{}{}
		}
		for _, t := range extractStringArray(item.Data, "sysTags") {
			defaults[t] = struct{}{}
		}
		inner := r.bySrv[item.ServerURL]
		if inner == nil {
			inner = make(map[string]map[string]struct{})
			r.bySrv[item.ServerURL] = inner
		}
		inner[key] = defaults
	}
	return r
}

// UserTagsOnly returns the subset of allTags that are NOT default tags
// on the given rule. When the rule isn't indexed (missing extract,
// stale cache) the input is returned unchanged — the caller pays the
// cost of an over-trigger, which is no worse than the pre-fix behaviour.
func (r *ruleTagDefaults) UserTagsOnly(serverURL, ruleKey string, allTags []string) []string {
	if r == nil || len(allTags) == 0 {
		return allTags
	}
	inner := r.bySrv[serverURL]
	if inner == nil {
		return allTags
	}
	defaults, ok := inner[ruleKey]
	if !ok {
		return allTags
	}
	out := make([]string, 0, len(allTags))
	for _, t := range allTags {
		if _, isDefault := defaults[t]; !isDefault {
			out = append(out, t)
		}
	}
	return out
}

// loadMatchableIssues reads the extracted SQS issues for a project and
// converts them to matchableIssue values.
//
// Issues with no Cloud counterpart are excluded — intentionally and,
// per #322, explicitly (the FIXED count is logged rather than silently
// dropped):
//   - CLOSED status: the issue was removed by analysis.
//   - FIXED (legacy resolution=FIXED or modern issueStatus=FIXED): the
//     underlying code was fixed, so a fresh Cloud scan does not re-raise
//     the issue. There is nothing to sync onto — this is a documented
//     exclusion, not a bug.
//
// ruleDefaults is used to strip rule-default tags from each issue's
// tag list so that matchableIssue.Tags holds only the user-added tags
// — see the type doc on ruleTagDefaults.
func loadMatchableIssues(e *Executor, serverURL, serverKey string, ruleDefaults *ruleTagDefaults) []matchableIssue {
	// Project-scoped with no branch filter. Streaming matters here: this
	// runs once per project at concurrency 25, so materializing the whole
	// instance's issue corpus meant 25 concurrent copies of it.
	scope := extractScope{ServerURL: serverURL, ProjectKey: serverKey}

	var issues []matchableIssue
	var excludedFixed int
	for item := range scopedExtractItems(e, "getProjectIssuesFull", scope) {
		iss, outcome := matchableFromExtract(serverURL, item.Data, ruleDefaults)
		switch outcome {
		case extractIssueFixed:
			excludedFixed++
		case extractIssueKept:
			issues = append(issues, iss)
		}
	}

	// Surface the FIXED exclusion explicitly (#322) rather than dropping
	// silently: FIXED issues are resolved because the code was fixed, so
	// a fresh Cloud scan does not re-raise them and there is nothing to
	// sync onto. Operators should still see how many were skipped.
	if excludedFixed > 0 {
		e.Logger.Info("syncIssueMetadata: excluding FIXED source issues from status sync (code was fixed; no Cloud counterpart is re-raised by analysis)",
			"project", serverKey, "excluded_fixed", excludedFixed)
	}
	return issues
}

// extractIssueOutcome classifies one getProjectIssuesFull record for the
// metadata sync.
type extractIssueOutcome int

const (
	// extractIssueKept — the issue can have a Cloud counterpart.
	extractIssueKept extractIssueOutcome = iota
	// extractIssueClosed — removed by analysis; no Cloud counterpart.
	extractIssueClosed
	// extractIssueFixed — the code was fixed; no Cloud counterpart (#322).
	extractIssueFixed
)

// matchableFromExtract converts one extracted source issue into a
// matchableIssue, or reports why it is excluded (CLOSED / FIXED). Shared by
// loadMatchableIssues and IssueSyncTally so the real sync and the
// predictive report see exactly the same source issues.
func matchableFromExtract(serverURL string, data json.RawMessage, ruleDefaults *ruleTagDefaults) (matchableIssue, extractIssueOutcome) {
	status := strings.ToUpper(extractField(data, "status"))
	resolution := strings.ToUpper(extractField(data, "resolution"))
	issueStatus := strings.ToUpper(extractField(data, "issueStatus"))
	if status == "CLOSED" {
		return matchableIssue{}, extractIssueClosed
	}
	if resolution == "FIXED" || issueStatus == "FIXED" {
		return matchableIssue{}, extractIssueFixed
	}

	rule := extractField(data, "rule")
	allTags := extractStringArray(data, "tags")
	return matchableIssue{
		Key:            extractField(data, "key"),
		Rule:           rule,
		Component:      extractField(data, "component"),
		Line:           int(extractInt32Field(data, "line")),
		Status:         extractField(data, "status"),
		Resolution:     extractField(data, "resolution"),
		IssueStatus:    extractField(data, "issueStatus"),
		Tags:           ruleDefaults.UserTagsOnly(serverURL, rule, allTags),
		AllTags:        allTags,
		Comments:       parseIssueComments(data),
		Assignee:       extractField(data, "assignee"),
		ManualSeverity: extractBool(data, "manualSeverity"),
		Branch:         extractField(data, "branch"),
		Message:        extractField(data, "message"),
		Type:           extractField(data, "type"),
		Severity:       extractField(data, "severity"),
		Author:         extractField(data, "author"),
	}, extractIssueKept
}

// apiIssueToMatchable converts an sq-api-go Issue into the local
// matchableIssue shape used by the sync orchestration.
func apiIssueToMatchable(ai sqtypes.Issue) matchableIssue {
	comments := make([]issueComment, 0, len(ai.Comments))
	for _, c := range ai.Comments {
		comments = append(comments, issueComment{
			Login:     c.Login,
			HTMLText:  c.HTMLText,
			Markdown:  c.Markdown,
			CreatedAt: c.CreatedAt,
		})
	}
	return matchableIssue{
		Key:         ai.Key,
		Rule:        ai.Rule,
		Component:   ai.Component,
		Line:        ai.Line,
		Status:      ai.Status,
		Resolution:  ai.Resolution,
		Tags:        ai.Tags,
		Comments:    comments,
		Assignee:    ai.Assignee,
		Transitions: ai.Transitions,
		Message:     ai.Message,
		Type:        ai.Type,
		Severity:    ai.Severity,
		Author:      ai.Author,
	}
}

// ---------------------------------------------------------------------------
// JSON helpers
// ---------------------------------------------------------------------------

// parseIssueComments extracts the "comments" array from an issue's raw
// JSON data and returns them as issueComment values.
func parseIssueComments(data json.RawMessage) []issueComment {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	commentsRaw, ok := obj["comments"]
	if !ok {
		return nil
	}
	var raw []struct {
		Login     string `json:"login"`
		HTMLText  string `json:"htmlText"`
		Markdown  string `json:"markdown"`
		CreatedAt string `json:"createdAt"`
	}
	if err := json.Unmarshal(commentsRaw, &raw); err != nil {
		return nil
	}
	comments := make([]issueComment, 0, len(raw))
	for _, r := range raw {
		comments = append(comments, issueComment{
			Login:     r.Login,
			HTMLText:  r.HTMLText,
			Markdown:  r.Markdown,
			CreatedAt: r.CreatedAt,
		})
	}
	return comments
}
