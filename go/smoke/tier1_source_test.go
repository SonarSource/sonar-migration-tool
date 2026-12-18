//go:build smoke

// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package smoke

import (
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// Tier 1 exercises the read-only, source-side half of the CLI pipeline:
// extract, structure, mappings, the migration/maturity reports, and the
// predictive report. It needs only a reachable source SonarQube Server —
// unlike Tier 2, it never migrates, creates, or resets anything on the
// SonarQube Cloud target, and predictive-report is specifically checked
// below to prove it makes zero SonarQube Cloud API calls at all.

// TestTier1_SourcePipeline drives extract -> structure -> mappings ->
// report -> predictive-report against a real source SonarQube Server,
// using ordered subtests that share a single export directory. Later
// subtests depend on artifacts produced by earlier ones; when an earlier
// subtest fails to produce what a later one needs, the later one is
// skipped with a clear reason rather than failing on a missing file.
func TestTier1_SourcePipeline(t *testing.T) {
	cfg := requireConfig(t)
	preflight(t, cfg.sourceURL, "source SonarQube Server")

	exportDir := t.TempDir()

	projectKey := strings.TrimSpace(os.Getenv("SMOKE_PROJECT_KEY"))
	if projectKey == "" {
		projectKey = discoverProjectKey(t, cfg.sourceURL)
	}
	if projectKey == "" {
		t.Skipf("no project key available: SMOKE_PROJECT_KEY is unset and auto-discovery via "+
			"%s/api/projects/search failed or found no projects (the harness holds no tokens by "+
			"design, so an unauthenticated discovery request will likely 401) — set SMOKE_PROJECT_KEY "+
			"to a real project key on the source instance to run Tier 1", cfg.sourceURL)
	}

	// extractRunID is set by the "extract" subtest and used as a guard by
	// every later subtest: if it's empty, extract did not succeed and
	// nothing downstream can work either.
	var extractRunID string

	t.Run("extract", func(t *testing.T) {
		defer track(t, "1", "extract")()

		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", projectKey)
		requireExit(t, res, 0, "extract")
		assertNoPanics(t, res.combined())

		runDir := latestRunDir(t, exportDir)
		extractRunID = filepath.Base(runDir)

		if !fileExists(filepath.Join(runDir, "extract.json")) {
			t.Errorf("expected extract.json under %q", runDir)
		}
		assertPartialExtractMeta(t, runDir, projectKey)

		foundResults := false
		walkErr := filepath.WalkDir(runDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, "results.") && strings.HasSuffix(name, ".jsonl") {
				info, infoErr := d.Info()
				if infoErr != nil {
					return infoErr
				}
				if info.Size() > 0 {
					foundResults = true
				}
			}
			return nil
		})
		if walkErr != nil {
			t.Fatalf("walking run dir %q: %v", runDir, walkErr)
		}
		if !foundResults {
			t.Errorf("no non-empty results.*.jsonl file found under %q", runDir)
		}

		// #503: extract runs structure and mappings itself, so every CSV
		// migrate needs is already there. A first extract has nothing to
		// back up.
		assertCSVColumns(t, exportDir, "organizations.csv", "sonarcloud_org_key")
		assertCSV(t, exportDir, "projects.csv")
		assertExtractMappingCSVs(t, exportDir)
		if backups := csvBackups(t, exportDir); len(backups) != 0 {
			t.Errorf("a first extract must not write CSV backups, found %v", backups)
		}
		if cfg.org != "" {
			assertOrgMapping(t, exportDir, cfg.org)
		}
		assertMeasuresIncludeNcloc(t, runDir)
		assertExtractBookkeeping(t, runDir)
		assertNewCodeBaselines(t, runDir)
	})

	// #688: an extract limited by --objects to a category that needs no
	// DevOps platform data still extracts it, so even a first extract of
	// groups alone writes an organizations.csv with every organization.
	// --project_key_regexp narrows those project reads too, which keeps
	// this case to one project like every other Tier 1 extract.
	t.Run("extract_groups_only_writes_organizations", func(t *testing.T) {
		defer track(t, "1", "extract_groups_only_writes_organizations")()

		groupsDir := t.TempDir()
		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", groupsDir,
			"--objects", "groups",
			"--project_key_regexp", projectKey)
		requireExit(t, res, 0, "extract --objects groups")
		assertNoPanics(t, res.combined())

		runDir := latestRunDir(t, groupsDir)
		assertPartialExtractMeta(t, runDir, projectKey)
		for _, task := range []string{"getBindings", "getProjects", "getProjectDetails", "getProjectBindings"} {
			if !fileExists(filepath.Join(runDir, ".done", task)) {
				t.Errorf("expected a done marker for the DevOps platform task %s under %q", task, filepath.Join(runDir, ".done"))
			}
		}
		if fileExists(filepath.Join(runDir, ".done", "getProjectSettings")) {
			t.Errorf("a groups-only extract must not extract project settings (getProjectSettings ran under %q)", runDir)
		}
		// #739: the groups category lists every group, with or without
		// permissions, for migrate --force. Every server has at least
		// sonar-users, so the inventory is never empty.
		if !fileExists(filepath.Join(runDir, ".done", "getGroupInventory")) {
			t.Errorf("expected a done marker for getGroupInventory under %q", filepath.Join(runDir, ".done"))
		}
		if !fileExists(filepath.Join(runDir, "getGroupInventory")) {
			t.Errorf("expected getGroupInventory output under %q", runDir)
		}
		assertCSVColumns(t, groupsDir, "organizations.csv", "sonarcloud_org_key")
		assertCSV(t, groupsDir, "projects.csv")

		// #688: a later slice only extends organizations.csv. A mapped row
		// that no extracted project uses is kept, with its mapping.
		const keptOrg = "smoke-kept-organization"
		appendLine(t, filepath.Join(groupsDir, "organizations.csv"),
			keptOrg+",smoke-kept-cloud-org,smoke-binding,"+cfg.sourceURL+",github,https://api.github.com,true,1")
		res = runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", groupsDir,
			"--objects", "groups",
			"--project_key_regexp", projectKey)
		requireExit(t, res, 0, "second extract --objects groups")
		rows, err := structure.LoadCSV(groupsDir, "organizations.csv")
		if err != nil {
			t.Fatalf("loading organizations.csv: %v", err)
		}
		kept := slices.IndexFunc(rows, func(r map[string]any) bool { return r["sonarqube_org_key"] == keptOrg })
		if kept < 0 {
			t.Fatalf("organizations.csv lost the row %q after a later slice", keptOrg)
		}
		if got := rows[kept]["sonarcloud_org_key"]; got != "smoke-kept-cloud-org" {
			t.Errorf("kept row sonarcloud_org_key = %v, want smoke-kept-cloud-org", got)
		}
	})

	t.Run("extract_resume", func(t *testing.T) {
		defer track(t, "1", "extract_resume")()
		if extractRunID == "" {
			t.Skip("skipping: the extract subtest did not produce a run directory")
		}

		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", projectKey,
			"--extract_id", extractRunID)
		requireExit(t, res, 0, "extract_resume")
		logf(t, "extract_resume output:\n%s\n", res.combined())
		// Every task of the first run finished, so resuming must not run
		// any of them again from the start.
		if strings.Contains(res.combined(), "did not finish in the earlier attempt") {
			t.Errorf("resuming a finished extract re-ran tasks:\n%s", res.combined())
		}

		entries, err := os.ReadDir(exportDir)
		if err != nil {
			t.Fatalf("reading export dir %q: %v", exportDir, err)
		}
		var runs []string
		for _, e := range entries {
			if e.IsDir() && runDirRE.MatchString(e.Name()) {
				runs = append(runs, e.Name())
			}
		}
		if len(runs) != 1 {
			t.Errorf("expected exactly one run directory after resuming, found %d: %v", len(runs), runs)
		}

		// #503: the second extract regenerates the CSVs, so the copies the
		// first one wrote, which an operator may have edited, are saved.
		backups := csvBackups(t, exportDir)
		for _, prefix := range []string{"organizations.csv.bak-", "projects.csv.bak-"} {
			if !slices.ContainsFunc(backups, func(b string) bool { return strings.HasPrefix(b, prefix) }) {
				t.Errorf("expected a %s* backup after re-extracting, found %v", prefix, backups)
			}
		}
	})

	t.Run("structure", func(t *testing.T) {
		defer track(t, "1", "structure")()
		if extractRunID == "" {
			t.Skip("skipping: the extract subtest did not produce data to structure")
		}

		res := runCLI(t, "structure", "--config", cfg.path, "--export_directory", exportDir)
		requireExit(t, res, 0, "structure")
		assertDeprecatedByExtract(t, res, "structure")

		// structure emits sonarcloud_org_key EMPTY by design when the config
		// names no single target org — the operator maps it to a Cloud org
		// afterwards. Assert the column exists, not that it has a value, or
		// this fails on a correct run.
		assertCSVColumns(t, exportDir, "organizations.csv", "sonarcloud_org_key")
		assertCSV(t, exportDir, "projects.csv")

		// #612: projects.csv carries a per-project organization override
		// column. Assert it is DECLARED and left EMPTY on every row —
		// structure must never fill it in, or every project would be
		// pinned to one organization regardless of organizations.csv.
		assertCSVColumns(t, exportDir, "projects.csv", "sonarcloud_org_key")
		assertCSVColumnEmpty(t, exportDir, "projects.csv", "sonarcloud_org_key")

		// #622: projects.csv must declare shared_repo_binding — the flag
		// marking projects whose non-monorepo repo binding collides with
		// another project's, which used to silently overwrite one
		// another instead of both surviving as rows. This run only
		// extracts a single project, so the column can't be exercised
		// for a real collision here (go/internal/structure's unit tests
		// cover that); this just guards the column itself never regresses.
		assertCSVColumns(t, exportDir, "projects.csv", "shared_repo_binding")

		// #566: the one case where the column IS pre-populated — the config
		// carries target.default_organization, so structure --config stamps
		// it on every row instead of leaving the mapping blank and having
		// every downstream report call the entities "Organization skipped".
		if cfg.org == "" {
			t.Log("config has no target.default_organization; skipping the #566 pre-population check")
			return
		}
		assertOrgMapping(t, exportDir, cfg.org)
	})

	t.Run("mappings", func(t *testing.T) {
		defer track(t, "1", "mappings")()
		if extractRunID == "" {
			t.Skip("skipping: the extract subtest did not produce data to map")
		}

		res := runCLI(t, "mappings", "--config", cfg.path, "--export_directory", exportDir)
		requireExit(t, res, 0, "mappings")
		assertDeprecatedByExtract(t, res, "mappings")

		// These CSVs can legitimately be empty on a minimal instance (no
		// permission templates, no portfolios, ...), so they only get a
		// tolerant existence + row-count check rather than assertCSV's
		// hard failure on zero rows.
		assertExtractMappingCSVs(t, exportDir)
	})

	t.Run("extract_permission_template_slice", func(t *testing.T) {
		defer track(t, "1", "extract_permission_template_slice")()
		if extractRunID == "" {
			t.Skip("skipping: the extract subtest did not produce templates to slice")
		}
		names := extractedTemplateNames(t, filepath.Join(exportDir, extractRunID))
		if len(names) == 0 {
			t.Skip("skipping: the source instance has no permission templates to slice")
		}

		// #665: extract one template by name. Work on a copy so the report
		// subtests below still read the single first extract.
		sliceDir := copyExportDir(t, exportDir)
		pattern := regexp.QuoteMeta(names[0])
		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", sliceDir,
			"--objects", "pt",
			"--pt_regexp", pattern)
		requireExit(t, res, 0, "extract_permission_template_slice")
		assertNoPanics(t, res.combined())

		runDir := latestRunDir(t, sliceDir)
		if filepath.Base(runDir) == extractRunID {
			t.Fatalf("the template slice wrote no new run directory under %q", sliceDir)
		}
		if got := extractedTemplateNames(t, runDir); !slices.Equal(got, names[:1]) {
			t.Errorf("getTemplates of the slice = %v, want only %q", got, names[0])
		}
		data, err := os.ReadFile(filepath.Join(runDir, "extract.json"))
		if err != nil {
			t.Fatalf("reading extract.json: %v", err)
		}
		var meta struct {
			Partial                  bool   `json:"partial"`
			PermissionTemplateRegexp string `json:"permission_template_regexp"`
		}
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatalf("parsing extract.json: %v", err)
		}
		if !meta.Partial || meta.PermissionTemplateRegexp != pattern {
			t.Errorf("extract.json: partial = %v, permission_template_regexp = %q; want true, %q",
				meta.Partial, meta.PermissionTemplateRegexp, pattern)
		}

		// Slices are cumulative: mapping the merged extracts still lists the
		// templates the slice left out.
		before := templateCSVNames(t, exportDir)
		res = runCLI(t, "mappings", "--config", cfg.path, "--export_directory", sliceDir)
		requireExit(t, res, 0, "extract_permission_template_slice mappings")
		if after := templateCSVNames(t, sliceDir); !slices.Equal(after, before) {
			t.Errorf("templates.csv after merging the slice = %v, want the unsliced %v", after, before)
		}
	})

	t.Run("report_migration", func(t *testing.T) {
		defer track(t, "1", "report_migration")()
		if extractRunID == "" {
			t.Skip("skipping: no extract data to report on")
		}

		res := runCLI(t, "report", "--report_type", "migration", "--export_directory", exportDir)
		requireExit(t, res, 0, "report_migration")
		assertFileContains(t, filepath.Join(exportDir, "migration.md"), 1024)
	})

	t.Run("report_maturity", func(t *testing.T) {
		defer track(t, "1", "report_maturity")()
		if extractRunID == "" {
			t.Skip("skipping: no extract data to report on")
		}

		res := runCLI(t, "report", "--report_type", "maturity", "--export_directory", exportDir)
		requireExit(t, res, 0, "report_maturity")
		assertFileContains(t, filepath.Join(exportDir, "maturity.md"), 1024)
	})

	t.Run("report_invalid_type", func(t *testing.T) {
		defer track(t, "1", "report_invalid_type")()
		if extractRunID == "" {
			t.Skip("skipping: no extract data on disk, so report_type is never reached")
		}

		res := runCLI(t, "report", "--report_type", "bogus", "--export_directory", exportDir)
		requireExit(t, res, 1, "report_invalid_type")

		const want = "unsupported report type: bogus (available: migration, maturity)"
		if !strings.Contains(res.combined(), want) {
			t.Errorf("expected output to contain %q, got:\n%s", want, res.combined())
		}
	})

	t.Run("predictive_report", func(t *testing.T) {
		defer track(t, "1", "predictive_report")()
		if extractRunID == "" {
			t.Skip("skipping: no extract data to predict from")
		}

		res := runCLI(t, "predictive-report", "--config", cfg.path, "--export_directory", exportDir)
		requireExit(t, res, 0, "predictive_report")
		assertPDF(t, filepath.Join(exportDir, "predictive_migration_summary.pdf"))

		// The predictive run forecasts the issue-metadata sync: any
		// syncIssueMetadata record it writes must have the real task's shape.
		if dirs, _ := filepath.Glob(filepath.Join(exportDir, "predictive-*")); len(dirs) > 0 {
			sort.Strings(dirs)
			n := assertIssueSyncRecords(t, dirs[len(dirs)-1])
			logf(t, "predictive_report: %d syncIssueMetadata record(s) (projects with sync-eligible issues)\n", n)
		} else {
			t.Errorf("predictive-report wrote no predictive-* run directory under %q", exportDir)
		}

		// #566: predictive-report applies the same default organization
		// migrate would, so the mapping is filled in rather than read as a
		// deliberate org skip. Still no Cloud call — asserted below.
		if cfg.org != "" {
			assertOrgMapping(t, exportDir, cfg.org)
		}
	})

	t.Run("predictive_report_makes_no_cloud_calls", func(t *testing.T) {
		defer track(t, "1", "predictive_report_makes_no_cloud_calls")()
		if extractRunID == "" {
			t.Skip("skipping: no extract data to predict from")
		}

		// Any request landing on this server proves predictive-report
		// broke its documented "no SonarQube Cloud API calls" contract.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Errorf("predictive-report made a Cloud API call: %s %s", r.Method, r.URL.Path)
			_, _ = w.Write([]byte("{}"))
		}))
		defer srv.Close()

		raw, err := os.ReadFile(cfg.path)
		if err != nil {
			t.Fatalf("reading config %q: %v", cfg.path, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			t.Fatalf("parsing config %q: %v", cfg.path, err)
		}
		target, ok := parsed["target"].(map[string]any)
		if !ok {
			t.Fatalf("config %q has no \"target\" object", cfg.path)
		}
		target["url"] = srv.URL
		parsed["target"] = target

		patched, err := json.Marshal(parsed)
		if err != nil {
			t.Fatalf("marshaling patched config: %v", err)
		}

		// The patched config still carries the real source/target tokens
		// verbatim, so it must live only inside t.TempDir() (auto-cleaned
		// at the end of the test) and its path/content must never be
		// logged.
		noCloudConfigPath := filepath.Join(t.TempDir(), "no-cloud-config.json")
		if err := os.WriteFile(noCloudConfigPath, patched, 0o600); err != nil {
			t.Fatalf("writing patched config: %v", err)
		}

		// predictive-report reads extract data + mapping CSVs from disk;
		// give it an isolated copy of exportDir so this run neither
		// shares nor mutates the state the other subtests rely on.
		freshExportDir := copyExportDir(t, exportDir)

		res := runCLI(t, "predictive-report", "--config", noCloudConfigPath, "--export_directory", freshExportDir)
		requireExit(t, res, 0, "predictive_report_makes_no_cloud_calls")
	})
}

// discoverProjectKey attempts to find a usable project key on the source
// instance via an unauthenticated /api/projects/search call. The harness
// holds no tokens by design (see requireConfig), so on most real instances
// this returns "" and the caller should skip with instructions to set
// SMOKE_PROJECT_KEY instead.
func discoverProjectKey(t *testing.T, sourceURL string) string {
	t.Helper()
	if sourceURL == "" {
		return ""
	}
	searchURL := strings.TrimSuffix(sourceURL, "/") + "/api/projects/search?ps=1"

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Get(searchURL)
	if err != nil {
		logf(t, "project discovery: GET %s: %v\n", searchURL, err)
		return ""
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		logf(t, "project discovery: GET %s returned HTTP %d (likely unauthenticated; the harness holds no tokens)\n",
			searchURL, resp.StatusCode)
		return ""
	}

	var body struct {
		Components []struct {
			Key string `json:"key"`
		} `json:"components"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		logf(t, "project discovery: decoding response from %s: %v\n", searchURL, err)
		return ""
	}
	if len(body.Components) == 0 {
		logf(t, "project discovery: %s returned no projects\n", searchURL)
		return ""
	}
	return body.Components[0].Key
}

// copyExportDir makes an isolated copy of src's contents under a new
// t.TempDir() and returns its path.
func copyExportDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()

	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, relErr := filepath.Rel(src, path)
		if relErr != nil {
			return relErr
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatalf("copying export dir %q to %q: %v", src, dst, err)
	}
	return dst
}

// TestTier1_InsecureSkipsCertVerification covers the --insecure flag (#586):
// a locally-hosted SonarQube Server whose TLS certificate is not signed by a
// trusted CA. httptest.NewTLSServer reproduces that exactly — it presents a
// certificate from its own throwaway CA, which is in no system trust store.
//
// Unlike the rest of Tier 1 this test needs no real source server and no
// credentials: the fake server below answers the two endpoints extract calls
// before anything else (version, then edition), which is all that is needed
// to prove whether the TLS handshake succeeded.
//
// Both directions are asserted. The "rejected by default" half is the one
// that matters most: it proves --insecure cannot silently become the default
// and quietly disable certificate checking for every user.
func TestTier1_InsecureSkipsCertVerification(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/server/version", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("2025.1.0.0"))
	})
	mux.HandleFunc("GET /api/system/info", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"edition": "developer"})
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()

	// The token is a throwaway string, never a real credential: the fake
	// server above accepts any Authorization header.
	configPath := filepath.Join(t.TempDir(), "insecure-config.json")
	body := `{"source": {"url": "` + srv.URL + `", "token": "smoke-not-a-real-token"},
	          "target": {"url": "https://example.invalid", "token": "smoke-not-a-real-token",
	                     "default_organization": "smoke-org"}}`
	if err := os.WriteFile(configPath, []byte(body), 0o600); err != nil {
		t.Fatalf("writing config: %v", err)
	}

	// versionStepFailure is how extract reports a source connection it could
	// not complete — initClient wraps detectVersion's error with it. Its
	// presence or absence is the signal this test reads.
	const versionStepFailure = "detecting server version"

	// insecureWarningText is the operator-facing warning --insecure emits.
	// It is matched on its own, and stripped before scanning for
	// certificate errors, because the warning legitimately contains the
	// word "certificate" and would otherwise match as a failure.
	const insecureWarningText = "TLS certificate verification is disabled"

	t.Run("rejected_by_default", func(t *testing.T) {
		defer track(t, "1", "insecure_rejected_by_default")()

		res := runCLI(t, "extract",
			"--config", configPath,
			"--export_directory", t.TempDir())
		if res.exitCode == 0 {
			t.Fatalf("extract against an untrusted certificate must fail without --insecure, got exit 0\n%s", res.combined())
		}
		out := res.combined()
		if !strings.Contains(out, versionStepFailure) {
			t.Errorf("expected the failure to come from the source connection (%q), got:\n%s", versionStepFailure, out)
		}
		// Either spelling is the stdlib's; assert on both rather than
		// pinning one exact Go error string.
		if !strings.Contains(out, "certificate") && !strings.Contains(out, "x509") {
			t.Errorf("expected a certificate-verification error, got:\n%s", out)
		}
	})

	t.Run("accepted_with_insecure", func(t *testing.T) {
		defer track(t, "1", "insecure_accepted_with_flag")()

		res := runCLI(t, "extract",
			"--config", configPath,
			"--export_directory", t.TempDir(),
			"--insecure")
		out := res.combined()
		// The run is not expected to complete: the fake server serves only
		// the first two endpoints. What must be true is that the source
		// connection itself is no longer the thing that fails.
		if strings.Contains(out, versionStepFailure) {
			t.Errorf("--insecure must let the source connection through, but it still failed at %q:\n%s", versionStepFailure, out)
		}
		if errs := withoutInsecureWarning(out, insecureWarningText); strings.Contains(errs, "certificate") || strings.Contains(errs, "x509") {
			t.Errorf("--insecure must suppress certificate verification, got:\n%s", out)
		}
		// The warning is the operator's only signal that verification is
		// off, so it is part of the contract, not incidental logging.
		if !strings.Contains(out, insecureWarningText) {
			t.Errorf("expected a warning that verification is disabled, got:\n%s", out)
		}
	})
}

// withoutInsecureWarning drops the lines carrying --insecure's own warning,
// so a scan for certificate errors is not satisfied by the warning text
// itself.
func withoutInsecureWarning(out, warning string) string {
	lines := strings.Split(out, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		if !strings.Contains(line, warning) {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// assertExtractMappingCSVs checks the CSVs mappings writes. They can
// legitimately be empty on a minimal instance (no permission templates,
// no portfolios, ...), so they only get a tolerant existence + row-count
// check rather than assertCSV's hard failure on zero rows.
func assertExtractMappingCSVs(t *testing.T, exportDir string) {
	t.Helper()
	for _, name := range []string{"templates.csv", "profiles.csv", "gates.csv", "portfolios.csv", "groups.csv"} {
		path := filepath.Join(exportDir, name)
		if !fileExists(path) {
			t.Errorf("expected %s to exist under %q", name, exportDir)
			continue
		}
		rows, err := structure.LoadCSV(exportDir, name)
		if err != nil {
			t.Errorf("loading %s: %v", name, err)
			continue
		}
		logf(t, "csv: %s has %d rows (may legitimately be empty)\n", name, len(rows))
	}
}

// extractedTemplateNames returns the sorted names of the permission templates
// an extract run wrote to getTemplates.
func extractedTemplateNames(t *testing.T, runDir string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, "getTemplates", "results.*.jsonl"))
	if err != nil {
		t.Fatalf("listing getTemplates results: %v", err)
	}
	var names []string
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %q: %v", f, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			var rec struct {
				Name string `json:"name"`
			}
			if line != "" && json.Unmarshal([]byte(line), &rec) == nil && rec.Name != "" {
				names = append(names, rec.Name)
			}
		}
	}
	sort.Strings(names)
	return names
}

// templateCSVNames returns the sorted, de-duplicated template names of
// templates.csv (one row per template and organization).
func templateCSVNames(t *testing.T, exportDir string) []string {
	t.Helper()
	rows, err := structure.LoadCSV(exportDir, "templates.csv")
	if err != nil {
		t.Fatalf("loading templates.csv under %q: %v", exportDir, err)
	}
	var names []string
	for _, row := range rows {
		if name, _ := row["name"].(string); name != "" {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return slices.Compact(names)
}

// csvBackups lists the <name>.csv.bak-<timestamp> files extract writes
// before it regenerates an existing CSV (#503).
func csvBackups(t *testing.T, exportDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(exportDir)
	if err != nil {
		t.Fatalf("reading export dir %q: %v", exportDir, err)
	}
	var backups []string
	for _, e := range entries {
		if !e.IsDir() && strings.Contains(e.Name(), ".csv.bak-") {
			backups = append(backups, e.Name())
		}
	}
	return backups
}

// assertDeprecatedByExtract checks the deprecated structure and mappings
// commands warn when they start and again when they end (#503).
func assertDeprecatedByExtract(t *testing.T, res cliResult, command string) {
	t.Helper()
	const notice = "this command is deprecated: extract now runs structure and mappings automatically"
	if got := strings.Count(res.combined(), notice); got != 2 {
		t.Errorf("%s: expected the deprecation notice twice (start and end), found %d:\n%s", command, got, res.combined())
  }
}

// assertMeasuresIncludeNcloc checks that getProjectMeasures recorded an
// ncloc measure, which the report sizes projects from when getUsage
// (api/projects/license_usage) was skipped. A project that was never
// analyzed has no measures at all, so an empty task is not a failure.
func assertMeasuresIncludeNcloc(t *testing.T, runDir string) {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, "getProjectMeasures", "results.*.jsonl"))
	if err != nil {
		t.Fatalf("listing getProjectMeasures results: %v", err)
	}
	sawMeasure := false
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %q: %v", f, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			var rec struct {
				Metric string `json:"metric"`
			}
			if line == "" || json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			sawMeasure = true
			if rec.Metric == "ncloc" {
				return
			}
		}
	}
	if sawMeasure {
		t.Errorf("getProjectMeasures under %q has measures but no ncloc measure", runDir)
	}
}

// assertExtractBookkeeping checks what extract records for a resume:
// finished tasks are marked in .done, and a run against a healthy server
// skips no project, so it writes no failed_projects.json.
func assertExtractBookkeeping(t *testing.T, runDir string) {
	t.Helper()
	if !fileExists(filepath.Join(runDir, ".done", "getProjects")) {
		t.Errorf("expected a done marker for getProjects under %q", filepath.Join(runDir, ".done"))
	}
	if fileExists(filepath.Join(runDir, "failed_projects.json")) {
		data, _ := os.ReadFile(filepath.Join(runDir, "failed_projects.json"))
		t.Errorf("expected no failed_projects.json against a healthy server, got:\n%s", data)
	}
}

// assertPartialExtractMeta checks that an extract limited by --project_key_regexp
// records itself as partial and lists the project it was limited to, which is
// what lets structure merge later slices onto earlier ones (#664, #666).
func assertPartialExtractMeta(t *testing.T, runDir, projectKey string) {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(runDir, "extract.json"))
	if err != nil {
		t.Errorf("reading extract.json: %v", err)
		return
	}
	var meta struct {
		Partial             bool     `json:"partial"`
		ProjectKeys         []string `json:"project_keys"`
		MaxNumberOfBranches int      `json:"max_number_of_branches"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		t.Errorf("parsing extract.json: %v", err)
		return
	}
	// #716: the effective branch limit is recorded so migrate applies the same one.
	if meta.MaxNumberOfBranches != 10 {
		t.Errorf("extract.json: max_number_of_branches = %d, want the default 10", meta.MaxNumberOfBranches)
	}
	if !meta.Partial {
		t.Errorf("extract.json: partial = false, want true for an extract limited by --project_key_regexp")
	}
	if !slices.Contains(meta.ProjectKeys, projectKey) {
		t.Errorf("extract.json: project_keys = %v, want it to contain %q", meta.ProjectKeys, projectKey)
	}
}

// appendLine appends one line to the file at path, adding the missing
// trailing newline of its last line first.
func appendLine(t *testing.T, path, line string) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	if len(data) > 0 && data[len(data)-1] != '\n' {
		data = append(data, '\n')
	}
	data = append(data, line+"\n"...)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// newCodeBaseline is one getNewCodeBaselines extract record (#696): the
// analysis that starts a branch's new code period when that period is
// PREVIOUS_VERSION or SPECIFIC_ANALYSIS, which migrate submits as a second,
// backdated analysis ahead of the branch's latest one.
type newCodeBaseline struct {
	ProjectKey           string `json:"projectKey"`
	Branch               string `json:"branch"`
	ServerURL            string `json:"serverUrl"`
	NCDType              string `json:"ncdType"`
	Date                 string `json:"date"`
	ProjectVersion       string `json:"projectVersion"`
	LatestProjectVersion string `json:"latestProjectVersion"`
}

// readNewCodeBaselines reads every getNewCodeBaselines record under runDir.
// The task writes nothing for a project whose branches use days or a
// reference branch, so an empty result is a valid outcome, not an error.
func readNewCodeBaselines(t *testing.T, runDir string) []newCodeBaseline {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, "getNewCodeBaselines", "results.*.jsonl"))
	if err != nil {
		t.Fatalf("listing getNewCodeBaselines results: %v", err)
	}
	var out []newCodeBaseline
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %q: %v", f, err)
		}
		for _, line := range strings.Split(string(data), "\n") {
			var rec newCodeBaseline
			if line == "" || json.Unmarshal([]byte(line), &rec) != nil {
				continue
			}
			out = append(out, rec)
		}
	}
	return out
}

// assertNewCodeBaselines checks the #696 extract task ran (it is always on,
// with no flag) and that every record it wrote is well formed. Whether any
// record exists depends on the source project's new code type, so none is
// logged, not failed.
func assertNewCodeBaselines(t *testing.T, runDir string) {
	t.Helper()
	if !fileExists(filepath.Join(runDir, ".done", "getNewCodeBaselines")) {
		t.Errorf("expected a done marker for getNewCodeBaselines under %q", filepath.Join(runDir, ".done"))
	}
	recs := readNewCodeBaselines(t, runDir)
	if len(recs) == 0 {
		logf(t, "new_code_baselines: no PREVIOUS_VERSION / SPECIFIC_ANALYSIS branch in this extract, nothing further to check\n")
		return
	}
	for _, r := range recs {
		if r.ProjectKey == "" || r.Branch == "" || r.ServerURL == "" {
			t.Errorf("getNewCodeBaselines record missing projectKey/branch/serverUrl: %+v", r)
		}
		if r.NCDType != "PREVIOUS_VERSION" && r.NCDType != "SPECIFIC_ANALYSIS" {
			t.Errorf("getNewCodeBaselines record has ncdType %q, want PREVIOUS_VERSION or SPECIFIC_ANALYSIS: %+v", r.NCDType, r)
		}
		if _, err := time.Parse(time.RFC3339, r.Date); err != nil {
			t.Errorf("getNewCodeBaselines record has unparseable date %q: %+v", r.Date, r)
		}
		if r.NCDType == "PREVIOUS_VERSION" && r.ProjectVersion == r.LatestProjectVersion {
			t.Errorf("a PREVIOUS_VERSION baseline must belong to an earlier version than the latest analysis, both are %q: %+v", r.ProjectVersion, r)
		}
	}
}
