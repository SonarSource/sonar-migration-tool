// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"golang.org/x/sync/errgroup"
)

var htmlTagRe = regexp.MustCompile(`<[^>]+>`)

// issueStatusesRename is the SonarQube Server release where the issue
// search swapped its statuses parameter to issueStatuses + the new
// ACCEPTED value.
var issueStatusesRename = common.MustParseVersion("10.4")

// projectDataTasks returns extract tasks needed for project data migration.
// These tasks extract full issue data, component trees, source code, and SCM
// blame data — all per-project, per-branch.
func projectDataTasks() []TaskDef {
	return []TaskDef{
		{
			Name:         "getProjectIssuesFull",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches"},
			Run:          projectIssuesFullTask(),
		},
		{
			Name:         "getProjectHotspotsFull",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches"},
			Run:          projectHotspotsFullTask(),
		},
		{
			Name:         "getProjectComponentTree",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches"},
			Run:          projectComponentTreeTask(),
		},
		{
			Name:         "getProjectSourceCode",
			Editions:     AllEditions,
			Dependencies: []string{"getProjectComponentTree"},
			Run:          projectSourceCodeTask(),
		},
		{
			Name:         "getProjectSCMData",
			Editions:     AllEditions,
			Dependencies: []string{"getProjectComponentTree"},
			Run:          projectSCMDataTask(),
		},
		{
			Name:         "getProjectVersions",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches"},
			Run:          projectVersionsTask(),
		},
		{
			// #554 — PoC project-history migration. Opt-in via
			// --migrate_history; a pure no-op (zero API calls) otherwise.
			Name:         "getProjectAnalysisHistory",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches"},
			Run:          projectAnalysisHistoryTask(),
		},
		{
			// #696 — baseline analysis for previous-version / specific-analysis
			// new code. Always on; the history API is called only for branches whose
			// resolved new code definition needs a baseline. Skips with a warning
			// when no new code definitions were extracted.
			Name:         "getNewCodeBaselines",
			Editions:     AllEditions,
			Dependencies: []string{"getProjects", "getBranches", "getNewCodePeriods", "getGlobalNewCodePeriod"},
			Run:          newCodeBaselinesTask(),
		},
	}
}

// projectIssuesFullTask extracts all open issues per project per branch with
// full metadata (creation date, text range, flows, etc.).
func projectIssuesFullTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachProjectBranch(ctx, e, "getProjectIssuesFull",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				params := url.Values{
					// componentKeys (not components) is the canonical project
					// filter on /api/issues/search across every SQ version we
					// support — 9.9, 10.x, current, and SQC. SQ 9.9 silently
					// ignores `components`, returning the global issue set
					// instead, which then gets enriched per-project and
					// pollutes every project's import with the first ~10k
					// issues server-wide. #400.
					"componentKeys": {projectKey},
					"branch":        {branch},
					"ps":            {"500"},
				}
				// additionalFields=_all is what brings comments and
				// changelog into the response — the data only the
				// migrate-side per-issue sync would consume. Skip it
				// when the operator opted out of that sync. #398.
				if !e.SkipIssueSync {
					params.Set("additionalFields", "_all")
				}
				if e.Version.Less(issueStatusesRename) {
					params.Set("statuses", "OPEN,CONFIRMED,REOPENED,RESOLVED")
				} else {
					params.Set("issueStatuses", "OPEN,CONFIRMED,FALSE_POSITIVE,ACCEPTED")
				}
				// meta is built before the fetch so the per-window sink
				// can capture it: fetchProjectIssues hands over one
				// window at a time precisely so each chunk is enriched
				// and written as it arrives, rather than the whole
				// project being held in memory at once (#574).
				meta := map[string]any{
					"projectKey": projectKey,
					"branch":     branch,
					"serverUrl":  e.ServerURL,
				}
				// Every parameter above is inherited, never rebuilt:
				// fetchProjectIssues clones this set and sets only
				// createdAfter / createdBefore, and keeps the 20-page
				// cap on every request it makes. A project under the
				// result ceiling costs exactly the requests it did
				// before #574, with no date parameter on any of them.
				err := fetchProjectIssues(ctx, e, projectKey, branch, params,
					func(items []json.RawMessage) error {
						return w.WriteChunk(enrichAll(items, meta))
					})
				if err != nil {
					if isNonFatalHTTPErr(err) {
						// Logged, and deliberately NOT recorded as a
						// truncation. A 403/404 here is a permission
						// skip: no ceiling was hit, nothing was
						// fetched and nothing reached disk. Recording
						// it made a run that truncated nothing write
						// extract_truncation.json, print the
						// end-of-run data-loss block and add a
						// Limitations bullet whose incomplete_slice
						// wording promises "the issues already
						// written are on disk" when there were none.
						// A walk that genuinely dies part-way is a
						// different thing and still records itself,
						// from the slicer, with real counts. This
						// skip travels the same way as every other
						// non-fatal per-project denial, including the
						// per-status hotspots skip below (#574).
						e.Logger.Warn("getProjectIssuesFull skipped", "project", projectKey, "branch", branch, "err", err)
						return nil
					}
					return err
				}
				return nil
			})
	}
}

// projectHotspotsFullTask extracts all hotspots per project per branch,
// fetching detail via /api/hotspots/show for every hotspot to get
// comments and ruleKey.
//
// SonarQube Server's /api/hotspots/search applies a TO_REVIEW default
// on several versions when the `status` parameter is omitted, which
// silently drops every REVIEWED hotspot (including ACKNOWLEDGED) from
// the extract — and therefore from migration's source set (#323). To
// be version-independent, the extract issues one paginated request
// per status (TO_REVIEW + REVIEWED) and concatenates the results.
func projectHotspotsFullTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachProjectBranch(ctx, e, "getProjectHotspotsFull",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				baseParams := func() url.Values {
					p := url.Values{
						hotspotsProjectParam(e.Version): {projectKey},
						"ps":                            {"500"},
					}
					if branch != "" {
						p.Set("branch", branch)
					}
					return p
				}

				var all []json.RawMessage
				seen := make(map[string]bool)
				for _, status := range []string{"TO_REVIEW", "REVIEWED"} {
					params := baseParams()
					params.Set("status", status)
					items, err := e.Raw.GetPaginated(ctx, PaginatedOpts{
						Path:      "api/hotspots/search",
						Params:    params,
						ResultKey: "hotspots",
						PageLimit: 20,
						// Warning only, never sliced: /api/hotspots/search
						// declares no createdAfter/createdBefore and
						// silently ignores unknown parameters, so a date
						// window here returns HTTP 200 with the same
						// truncated set forever. Detail keeps the two
						// per-status fetches apart so a REVIEWED ceiling
						// is not merged into the TO_REVIEW record (#574).
						Scope: TruncationScope{
							Task:       "getProjectHotspotsFull",
							ProjectKey: projectKey,
							Branch:     branch,
							Detail:     "status=" + status,
						},
					})
					if err != nil {
						if isNonFatalHTTPErr(err) {
							// Skip only THIS status. A bare `return nil` here
							// abandoned the whole project/branch, so a 403/404
							// on the second status silently threw away every
							// hotspot already collected for the first — and
							// wrote no chunk at all, leaving the operator with
							// a warning that named only the failing status.
							e.Logger.Warn("getProjectHotspotsFull skipped", "project", projectKey, "branch", branch, "status", status, "err", err)
							continue
						}
						return err
					}
					for _, raw := range items {
						key := extractField(raw, "key")
						if key == "" || seen[key] {
							continue
						}
						seen[key] = true
						all = append(all, raw)
					}
				}

				meta := map[string]any{
					"projectKey": projectKey,
					"branch":     branch,
					"serverUrl":  e.ServerURL,
				}

				enriched := enrichAll(all, meta)
				// enrichHotspotDetails issues one /api/hotspots/show call
				// per hotspot to pick up comments + rule — data only the
				// migrate-side hotspot sync would consume. Skip when
				// opted out. #398.
				if !e.SkipIssueSync {
					if err := enrichHotspotDetails(ctx, e, enriched); err != nil {
						return err
					}
				}
				return w.WriteChunk(enriched)
			})
	}
}

// enrichHotspotDetails fetches /api/hotspots/show for every hotspot and
// merges the detail (comments, rule) into the enriched items in-place.
//
// Every hotspot is fetched, not just REVIEWED ones: SonarQube Server
// lets a user comment on a TO_REVIEW hotspot without changing its
// status, and #527's sync-eligibility rule treats such a comment as
// grounds to sync it — a case that can never be detected if TO_REVIEW
// comments are never fetched. Parallelized with the executor's
// semaphore since the item count is no longer bounded to the smaller
// REVIEWED subset.
func enrichHotspotDetails(ctx context.Context, e *Executor, enriched []json.RawMessage) error {
	g, ctx := errgroup.WithContext(ctx)
	// Bound the fan-out, and deliberately do NOT take a semaphore slot per
	// hotspot.
	//
	// This is the one place in the extract where a fan-out runs while its
	// caller already holds a slot: forEachProjectBranch -> iterateBranches
	// takes a slot for the project+branch, then calls this. Acquiring again
	// here is hold-and-wait on a single shared pool. Today the project walk
	// is sequential so only one goroutine is ever in that state and 24 of
	// 25 slots stay drainable — but at --concurrency 1 it is a hard,
	// permanent deadlock, and docs/TROUBLESHOOTING.md recommends lowering
	// concurrency on large instances, so that is a reachable configuration.
	//
	// The caller's slot covers this whole enrichment instead. In-flight
	// requests can therefore briefly reach cap(e.Sem) beneath one slot,
	// which is a bounded over-subscription accepted in exchange for
	// removing a deadlock that no timeout would ever break.
	g.SetLimit(cap(e.Sem))
	for i := range enriched {
		hotspotKey := extractField(enriched[i], "key")
		if hotspotKey == "" {
			continue
		}
		g.Go(func() error {
			detail, err := e.Raw.Get(ctx, "api/hotspots/show", url.Values{"hotspot": {hotspotKey}})
			if err != nil {
				e.Logger.Debug("hotspot detail fetch failed", "hotspot", hotspotKey, "err", err)
				return nil
			}
			// enriched[i] is written by exactly one goroutine (index i is
			// fixed per closure) so concurrent writes to disjoint slice
			// elements are safe.
			enriched[i] = mergeHotspotDetail(enriched[i], detail)
			return nil
		})
	}
	return g.Wait()
}

func mergeHotspotDetail(base, detail json.RawMessage) json.RawMessage {
	var baseMap map[string]json.RawMessage
	if err := json.Unmarshal(base, &baseMap); err != nil {
		return base
	}
	var detailMap map[string]json.RawMessage
	if err := json.Unmarshal(detail, &detailMap); err != nil {
		return base
	}
	if comments, ok := detailMap["comment"]; ok {
		baseMap["comment"] = comments
	}
	if rule, ok := detailMap["rule"]; ok {
		baseMap["rule"] = rule
		var ruleObj map[string]json.RawMessage
		if err := json.Unmarshal(rule, &ruleObj); err == nil {
			if ruleKey, ok := ruleObj["key"]; ok {
				baseMap["ruleKey"] = ruleKey
			}
		}
	}
	merged, err := json.Marshal(baseMap)
	if err != nil {
		return base
	}
	return merged
}

// projectComponentTreeTask extracts the file component tree per project per branch.
func projectComponentTreeTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachProjectBranch(ctx, e, "getProjectComponentTree",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				params := url.Values{
					"component":  {projectKey},
					"branch":     {branch},
					"qualifiers": {"FIL,UTS"},
					// Per-file size/complexity measures. Without measures the
					// packaged report carries no measures-*.pb, SonarCloud's CE
					// computes a null project ncloc, and the branch renders as
					// "main branch is empty". ncloc alone clears the overlay
					// (CloudVoyager precedent); the rest populate the dashboard.
					// Data metrics (ncloc_data, executable_lines_data) are NOT
					// requestable via component_tree — the API requires
					// api/measures/component (one call per file) — so they are
					// intentionally omitted here.
					"metricKeys": {"ncloc,comment_lines,complexity,cognitive_complexity,functions,statements,classes"},
					"ps":         {"500"},
				}
				items, err := e.Raw.GetPaginated(ctx, PaginatedOpts{
					Path:      "api/measures/component_tree",
					Params:    params,
					ResultKey: "components",
					PageLimit: 20, // SonarQube caps at 10,000 results
					// Warning only: the component tree has no date axis
					// at all, so its natural partition is the component
					// subtree — a different algorithm with a much wider
					// blast radius (source and SCM blame both hang off
					// these components). Reported, not worked around
					// (#574).
					Scope: TruncationScope{
						Task:       "getProjectComponentTree",
						ProjectKey: projectKey,
						Branch:     branch,
					},
				})
				if err != nil {
					if isNonFatalHTTPErr(err) {
						e.Logger.Warn("getProjectComponentTree skipped", "project", projectKey, "branch", branch, "err", err)
						return nil
					}
					return err
				}
				meta := map[string]any{
					"projectKey": projectKey,
					"branch":     branch,
					"serverUrl":  e.ServerURL,
				}
				return w.WriteChunk(enrichAll(items, meta))
			})
	}
}

// projectSourceCodeTask extracts source code for each file component.
func projectSourceCodeTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachDep(ctx, e, "getProjectSourceCode", "getProjectComponentTree",
			func(ctx context.Context, item json.RawMessage, w *ChunkWriter) error {
				return fetchSourceCode(ctx, e, item, w)
			})
	}
}

func fetchSourceCode(ctx context.Context, e *Executor, item json.RawMessage, w *ChunkWriter) error {
	fileKey := extractField(item, "key")
	branch := extractField(item, "branch")
	if fileKey == "" {
		return nil
	}
	if branch == "" {
		e.Logger.Warn("getProjectSourceCode skipped: component has no branch field", "file", fileKey)
		return nil
	}
	params := fileParams(fileKey, branch)
	raw, err := e.Raw.GetRaw(ctx, "api/sources/raw", params)
	if err != nil {
		if isNonFatalHTTPErr(err) {
			e.Logger.Warn("getProjectSourceCode skipped", "file", fileKey, "branch", branch, "err", err)
			// Write an empty source record so the branch×file is tracked even when source
			// is absent (purged or restricted). Without this, zero records in a branch make
			// totalSourceLen indistinguishable from "source never attempted".
			raw = []byte{}
		} else {
			return err
		}
	}
	// Always fetch the per-line highlighted HTML from api/sources/lines. Its
	// "code" field carries the syntax highlighting that api/sources/raw lacks
	// (issue #420), and it doubles as a source-text fallback when raw has been
	// purged. Highlighting failures are non-fatal — source still migrates.
	highlightedLines, hErr := fetchHighlightedLines(ctx, e, fileKey, branch)
	if hErr != nil {
		e.Logger.Warn("getProjectSourceCode: syntax highlighting unavailable",
			"file", fileKey, "branch", branch, "err", hErr)
	}

	if len(raw) == 0 && len(highlightedLines) > 0 {
		// api/sources/raw returned empty — SonarQube housekeeping may have purged the
		// raw_source_data column while the data column (used by the Code view UI) remains.
		// Reconstruct plain source text from the highlighted lines we just fetched.
		if fallback := plainTextFromHighlighted(highlightedLines); fallback != "" {
			e.Logger.Info("getProjectSourceCode: recovered source via sources/lines fallback",
				"file", fileKey, "branch", branch, "bytes", len(fallback))
			raw = []byte(fallback)
		}
	}
	record := map[string]any{
		"key":              fileKey,
		"branch":           branch,
		"projectKey":       extractField(item, "projectKey"),
		"source":           string(raw),
		"highlightedLines": highlightedLines,
		"serverUrl":        e.ServerURL,
	}
	b, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return w.WriteOne(b)
}

// fetchHighlightedLines retrieves the per-line highlighted HTML ("code" field)
// from api/sources/lines. The returned slice is indexed by line-1; any line the
// API omits is left as an empty string so indices keep matching line numbers.
// The lines endpoint reads the 'data' column (behind the SonarQube Code view),
// which housekeeping leaves intact even after purging raw_source_data. This HTML
// is the only place the source server still exposes syntax highlighting.
func fetchHighlightedLines(ctx context.Context, e *Executor, fileKey, branch string) ([]string, error) {
	resp, err := e.Raw.Get(ctx, "api/sources/lines", fileParams(fileKey, branch))
	if err != nil {
		return nil, err
	}
	var result struct {
		Sources []struct {
			Line int    `json:"line"`
			Code string `json:"code"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(resp, &result); err != nil {
		return nil, fmt.Errorf("parsing sources/lines response: %w", err)
	}
	maxLine := 0
	for _, s := range result.Sources {
		if s.Line > maxLine {
			maxLine = s.Line
		}
	}
	if maxLine == 0 {
		return nil, nil
	}
	lines := make([]string, maxLine)
	for _, s := range result.Sources {
		if s.Line >= 1 && s.Line <= maxLine {
			lines[s.Line-1] = s.Code
		}
	}
	return lines, nil
}

// plainTextFromHighlighted reconstructs plain source text from highlighted HTML
// lines by stripping tags and unescaping entities. Used as a fallback when
// api/sources/raw returns empty.
func plainTextFromHighlighted(lines []string) string {
	plain := make([]string, len(lines))
	for i, code := range lines {
		plain[i] = html.UnescapeString(htmlTagRe.ReplaceAllString(code, ""))
	}
	return strings.Join(plain, "\n")
}

// projectSCMDataTask extracts SCM blame data for each file component.
func projectSCMDataTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachDep(ctx, e, "getProjectSCMData", "getProjectComponentTree",
			func(ctx context.Context, item json.RawMessage, w *ChunkWriter) error {
				return fetchSCMData(ctx, e, item, w)
			})
	}
}

func fetchSCMData(ctx context.Context, e *Executor, item json.RawMessage, w *ChunkWriter) error {
	fileKey := extractField(item, "key")
	branch := extractField(item, "branch")
	if fileKey == "" {
		return nil
	}
	if branch == "" {
		e.Logger.Warn("getProjectSCMData skipped: component has no branch field", "file", fileKey)
		return nil
	}
	meta := map[string]any{
		"key":        fileKey,
		"branch":     branch,
		"projectKey": extractField(item, "projectKey"),
		"serverUrl":  e.ServerURL,
	}
	raw, err := e.Raw.Get(ctx, "api/sources/scm", fileParams(fileKey, branch))
	if err == nil && scmResponseHasData(raw) {
		return w.WriteOne(EnrichRaw(raw, meta))
	}
	if err != nil && !isNonFatalHTTPErr(err) {
		return err
	}
	// api/sources/scm is missing (404 "component not found") or empty for this
	// file even though its source — and its per-line blame — are available via
	// api/sources/lines. SonarQube does this for some files, notably on
	// non-main branches where /sources/scm 404s while /sources/{raw,lines}
	// return 200. Reconstruct the blame from api/sources/lines (which carries
	// scmAuthor/scmDate/scmRevision per line) so these files migrate with real
	// SCM instead of the synthetic fallback (#410).
	linesRaw, lerr := e.Raw.Get(ctx, "api/sources/lines", fileParams(fileKey, branch))
	if lerr != nil {
		if err != nil {
			return handleNonFatal(e, "getProjectSCMData", fileKey, err)
		}
		return handleNonFatal(e, "getProjectSCMData", fileKey, lerr)
	}
	rows := scmRowsFromLines(linesRaw)
	if len(rows) == 0 {
		return nil // no blame available for this file on this branch
	}
	e.Logger.Debug("getProjectSCMData: recovered blame via sources/lines fallback",
		"file", fileKey, "branch", branch, "lines", len(rows))
	meta["scm"] = rows
	b, mErr := json.Marshal(meta)
	if mErr != nil {
		return mErr
	}
	return w.WriteOne(b)
}

// scmResponseHasData reports whether an api/sources/scm response carries at
// least one blame row. An empty/200 response triggers the sources/lines
// fallback in fetchSCMData (#410).
func scmResponseHasData(raw json.RawMessage) bool {
	var obj struct {
		Scm [][]json.RawMessage `json:"scm"`
	}
	if json.Unmarshal(raw, &obj) != nil {
		return false
	}
	return len(obj.Scm) > 0
}

// scmRowsFromLines extracts per-line SCM (author, date, revision) from an
// api/sources/lines response into the [line, author, date, revision] row
// format used by api/sources/scm, keeping only lines that carry blame (#410).
func scmRowsFromLines(raw json.RawMessage) [][]any {
	var result struct {
		Sources []struct {
			Line        int    `json:"line"`
			ScmAuthor   string `json:"scmAuthor"`
			ScmDate     string `json:"scmDate"`
			ScmRevision string `json:"scmRevision"`
		} `json:"sources"`
	}
	if json.Unmarshal(raw, &result) != nil {
		return nil
	}
	rows := make([][]any, 0, len(result.Sources))
	for _, s := range result.Sources {
		if s.Line <= 0 {
			continue
		}
		if s.ScmAuthor == "" && s.ScmRevision == "" && s.ScmDate == "" {
			continue
		}
		rows = append(rows, []any{s.Line, s.ScmAuthor, s.ScmDate, s.ScmRevision})
	}
	return rows
}

// projectVersionsTask extracts the current project version per branch via
// /api/navigation/component. This matches how CloudVoyager resolves the
// source project version for each branch during transfer.
func projectVersionsTask() func(ctx context.Context, e *Executor) error {
	return func(ctx context.Context, e *Executor) error {
		return forEachProjectBranch(ctx, e, "getProjectVersions",
			func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error {
				params := url.Values{
					"component": {projectKey},
				}
				if branch != "" {
					params.Set("branch", branch)
				}
				raw, err := e.Raw.Get(ctx, "api/navigation/component", params)
				if err != nil {
					if isNonFatalHTTPErr(err) {
						e.Logger.Debug("getProjectVersions skipped", "project", projectKey, "branch", branch, "err", err)
						return nil
					}
					return err
				}
				version := extractField(raw, "version")
				record := map[string]any{
					"projectKey": projectKey,
					"branch":     branch,
					"version":    version,
					"serverUrl":  e.ServerURL,
				}
				b, err := json.Marshal(record)
				if err != nil {
					return err
				}
				return w.WriteOne(b)
			})
	}
}

// forEachProjectBranch iterates over all projects and their branches,
// calling fn for each project+branch combination.
func forEachProjectBranch(ctx context.Context, e *Executor, taskName string,
	fn func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error) error {

	projects, err := e.Store.ReadAll("getProjects")
	if err != nil {
		return fmt.Errorf("%s: reading projects: %w", taskName, err)
	}
	branches, err := e.Store.ReadAll("getBranches")
	if err != nil {
		return fmt.Errorf("%s: reading branches: %w", taskName, err)
	}

	branchMap := buildBranchMap(branches, e.BranchAnalyzedAfter, e.ExcludeBranches, e.Logger, &e.branchCapLogged, e.MaxNumberOfBranches)

	w, err := e.Store.Writer(taskName)
	if err != nil {
		return err
	}

	// Filter once to know how many projects we'll actually process —
	// projects with no key or marked skipped (e.g. permissions denied
	// earlier in the extract) don't count toward the progress total.
	var keys []string
	for _, proj := range projects {
		projectKey := extractField(proj, "key")
		if projectKey == "" || e.IsSkipped(projectKey) {
			continue
		}
		keys = append(keys, projectKey)
	}

	// Progress is counted in projects, not project×branch pairs —
	// branches per project are sequential (see iterateBranches) and
	// typically singular, so projects is the right operator-visible
	// denominator (#340).
	e.Logger.Info("starting task", "task", taskName, "items", len(keys))
	prog := common.NewProgressLogger(e.Logger, taskName, len(keys))
	e.Progress.Registry().Register(taskName, prog)

	for _, projectKey := range keys {
		if err := iterateBranches(ctx, e, w, taskName, projectKey, branchMap[projectKey], fn); err != nil {
			return err
		}
		prog.Increment()
	}
	return nil
}

func iterateBranches(ctx context.Context, e *Executor, w *ChunkWriter,
	taskName, projectKey string, branches []string,
	fn func(ctx context.Context, projectKey, branch string, w *ChunkWriter) error) error {

	if len(branches) == 0 {
		branches = []string{"main"}
	}
	for _, branch := range branches {
		if err := acquireSem(ctx, e.Sem); err != nil {
			return err
		}
		if e.IsSkipped(projectKey) {
			<-e.Sem
			return nil // project skipped in another task meanwhile
		}
		err := fn(ctx, projectKey, branch, w)
		<-e.Sem
		if err != nil {
			if serr := skipFailedProject(ctx, e, taskName, projectKey, err); serr != nil {
				return fmt.Errorf("%s [%s/%s]: %w", taskName, projectKey, branch, serr)
			}
			return nil // project skipped; do not request its other branches
		}
	}
	e.recordProjectSuccess()
	return nil
}

// buildBranchMap selects, per project, the branches that get per-branch data,
// by the same pipeline migrate applies, in the same order: the main branch
// first, --exclude_branches, --branch_analyzed_after (--branch_regexp was
// applied when getBranches was written), then the per-project branch cap
// (max_number_of_branches, default 10, #716) with its priority order (#584). Doing the cap here means extract never fetches files,
// issues or blame for a branch migrate will drop. Both sides share
// common.ExcludeBranchesByGlob, SelectBranchesAnalyzedAfter and
// CapBranchesBy, so they cannot disagree on which branches survive.
//
// Every per-branch task calls this, so capLogged (when non-nil) keeps the cap
// INFO line to one per project per run instead of one per task.
func buildBranchMap(branches []json.RawMessage, cutoff *time.Time, exclude []string, logger *slog.Logger, capLogged *sync.Map, maxBranches int) map[string][]string {
	maxBranches = common.ResolveMaxNumberOfBranches(maxBranches)
	metaByProject := groupBranchMeta(branches)
	result := make(map[string][]string, len(metaByProject))
	for projectKey, metas := range metaByProject {
		sortBranchMetaMainFirst(metas)
		metas = common.ExcludeBranchesByGlob(metas, exclude, branchDateView)
		res := common.SelectBranchesAnalyzedAfter(metas, cutoff)
		if res.ForcedMainBranch != "" && logger != nil {
			logger.Warn(common.ForcedMainBranchLogMessage,
				"project", projectKey, "branch", res.ForcedMainBranch,
				"analysisDate", res.ForcedMainDate, "cutoff", cutoff)
		}
		// Back to the order the branches came in, as migrate does, so the cap
		// sees exactly the list migrate's does.
		kept, dropped := common.CapBranchesBy(keepInOrder(metas, res.Kept), maxBranches, branchDateView)
		logBranchCap(logger, capLogged, projectKey, len(kept), dropped, maxBranches)
		for _, b := range kept {
			result[projectKey] = append(result[projectKey], b.Name)
		}
	}
	return result
}

// sortBranchMetaMainFirst moves the main branch ahead of the others, keeping
// the API order otherwise, as migrate's sortBranchesMainFirst does.
func sortBranchMetaMainFirst(metas []common.BranchDateInfo) {
	slices.SortStableFunc(metas, func(a, b common.BranchDateInfo) int {
		switch {
		case a.IsMain && !b.IsMain:
			return -1
		case !a.IsMain && b.IsMain:
			return 1
		}
		return 0
	})
}

// keepInOrder returns the branches of metas that are in kept, in metas' order.
func keepInOrder(metas, kept []common.BranchDateInfo) []common.BranchDateInfo {
	keptNames := make(map[string]bool, len(kept))
	for _, k := range kept {
		keptNames[k.Name] = true
	}
	var inOrder []common.BranchDateInfo
	for _, m := range metas {
		if keptNames[m.Name] {
			inOrder = append(inOrder, m)
		}
	}
	return inOrder
}

// logBranchCap logs, once per project when capLogged is non-nil, which
// branches the cap dropped. It does nothing when nothing was dropped.
func logBranchCap(logger *slog.Logger, capLogged *sync.Map, projectKey string, kept int, dropped []common.BranchDateInfo, limit int) {
	if len(dropped) == 0 || logger == nil || !firstCapLog(capLogged, projectKey) {
		return
	}
	names := make([]string, len(dropped))
	for i, d := range dropped {
		names[i] = d.Name
	}
	logger.Info("branch cap: not extracting per-branch data for branches migrate will not migrate",
		"project", projectKey, "kept", kept, "dropped", len(dropped),
		"droppedBranches", strings.Join(names, ","), "limit", limit)
}

// firstCapLog reports whether the cap line for projectKey has not been logged
// yet in this run, and marks it logged. A nil map always logs.
func firstCapLog(logged *sync.Map, projectKey string) bool {
	if logged == nil {
		return true
	}
	_, already := logged.LoadOrStore(projectKey, struct{}{})
	return !already
}

// branchDateView lets the shared branch selection read a BranchDateInfo.
func branchDateView(b common.BranchDateInfo) (string, bool, time.Time) {
	return b.Name, b.IsMain, b.AnalysisDate
}

// groupBranchMeta extracts name/isMain/analysisDate per project from raw
// getBranches records, excluding short-lived/PR (SHORT) branches.
func groupBranchMeta(branches []json.RawMessage) map[string][]common.BranchDateInfo {
	result := make(map[string][]common.BranchDateInfo)
	for _, item := range branches {
		projectKey := extractField(item, "projectKey")
		name := extractField(item, "name")
		if projectKey == "" || name == "" {
			continue
		}
		// Only include long-lived branches (not short-lived/PR branches).
		branchType := strings.ToUpper(extractField(item, "type"))
		if branchType == "SHORT" {
			continue
		}
		result[projectKey] = append(result[projectKey], common.BranchDateInfo{
			Name:         name,
			IsMain:       common.ExtractBool(item, "isMain"),
			AnalysisDate: common.ParseAnalysisDate(extractField(item, "analysisDate")),
		})
	}
	return result
}

// fileParams builds url.Values for a file key and its branch.
// Both fetchSourceCode and fetchSCMData guard against empty branch before
// calling this, so branch is always non-empty here.
func fileParams(fileKey, branch string) url.Values {
	params := url.Values{"key": {fileKey}}
	if branch != "" {
		params.Set("branch", branch)
	}
	return params
}

// handleNonFatal returns nil for 403/404 errors (logging them), or the original error.
func handleNonFatal(e *Executor, task, key string, err error) error {
	if isNonFatalHTTPErr(err) {
		e.Logger.Debug(task+" skipped", "file", key, "err", err)
		return nil
	}
	return err
}
