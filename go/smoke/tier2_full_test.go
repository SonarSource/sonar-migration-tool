//go:build smoke

// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package smoke

// TestTier2_PathA_Transfer and TestTier2_PathB_FullPipeline drive the real
// prebuilt binary against a real SonarQube Server AND a real staging
// SonarQube Cloud organization. This tier is DESTRUCTIVE: Path B's "reset"
// subtest calls `reset --yes`, which deletes migrated entities from the
// target organization. It only runs when the operator opts in via
// SMOKE_ALLOW_DESTRUCTIVE=1 (see requireDestructive), and requireDestructive
// additionally enforces the staging host allowlist in assertHostAllowed so
// this suite can never point at a production SonarQube Cloud host.
//
// Both tests migrate project data (issues, hotspots, source code, SCM
// blame) rather than passing --skip_project_data_migration: regtest's Issues
// and Measures categories compare source vs. target project data, so
// skipping that migration here would make those categories fail every run
// regardless of whether the tool actually works. This costs real wall-clock
// time: PollCETask (go/internal/scanreport/submit.go:170) polls the Compute
// Engine task queue on a hardcoded 5-second interval that is not injectable
// from tests.

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// tier2Setup performs the guardrails and reachability checks shared by both
// Tier 2 tests: it loads the unified config, enforces the destructive-tier
// opt-in and staging host allowlist, and confirms both instances are
// reachable before any CLI invocation runs.
func tier2Setup(t *testing.T) smokeConfig {
	t.Helper()
	cfg := requireConfig(t)
	requireDestructive(t, cfg)
	preflight(t, cfg.sourceURL, "source SonarQube Server")
	preflight(t, cfg.targetURL, "target SonarQube Cloud")
	if cfg.org == "" {
		t.Fatalf("config has no target.default_organization set — the smoke suite needs it to scope the destructive reset")
	}
	return cfg
}

// assertClearMeta checks the clear.json a reset run writes: whether it was a
// dry run, whether every phase completed, and the organizations it was
// confirmed for. The cumulative final report (#667) relies on the last two
// to decide which earlier migrate runs a reset wiped.
func assertClearMeta(t *testing.T, runDir string, dryRun, completed bool, org string) {
	t.Helper()
	path := filepath.Join(runDir, "clear.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	var meta struct {
		DryRun        bool     `json:"dry_run"`
		Completed     bool     `json:"completed"`
		Organizations []string `json:"organizations"`
	}
	if err := json.Unmarshal(raw, &meta); err != nil {
		t.Fatalf("parsing %s: %v", path, err)
	}
	if meta.DryRun != dryRun || meta.Completed != completed {
		t.Errorf("%s: dry_run=%v completed=%v, want dry_run=%v completed=%v", path, meta.DryRun, meta.Completed, dryRun, completed)
	}
	if strings.Join(meta.Organizations, ",") != org {
		t.Errorf("%s: organizations=%v, want [%s]", path, meta.Organizations, org)
	}
}

// regtestConfigPath copies the smoke config with target.export_directory
// overridden to exportDir. Unlike extract/migrate/transfer, `regtest` has no
// --export_directory (or --export_dir) flag at all (see cmd/regtest.go) — it
// only reads the field from the file passed to --config, via
// regtest.LoadConfigFile. Passing this path as a later --config to runRegtest
// overrides the earlier one: pflag applies repeated string flags in order, so
// the last one set wins.
func regtestConfigPath(t *testing.T, cfg smokeConfig, exportDir string) string {
	t.Helper()
	raw, err := os.ReadFile(cfg.path)
	if err != nil {
		t.Fatalf("reading %s: %v", cfg.path, err)
	}
	var parsed map[string]json.RawMessage
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("parsing %s: %v", cfg.path, err)
	}
	var target map[string]json.RawMessage
	if raw, ok := parsed["target"]; ok {
		if err := json.Unmarshal(raw, &target); err != nil {
			t.Fatalf("parsing %s target section: %v", cfg.path, err)
		}
	} else {
		target = map[string]json.RawMessage{}
	}
	dirJSON, err := json.Marshal(exportDir)
	if err != nil {
		t.Fatalf("marshaling export dir: %v", err)
	}
	target["export_directory"] = dirJSON
	targetJSON, err := json.Marshal(target)
	if err != nil {
		t.Fatalf("marshaling target section: %v", err)
	}
	parsed["target"] = targetJSON
	out, err := json.Marshal(parsed)
	if err != nil {
		t.Fatalf("marshaling scoped config: %v", err)
	}
	path := filepath.Join(t.TempDir(), "regtest-config.json")
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
	return path
}

// tier2ProjectKey resolves the source project key the destructive tier
// operates on. The harness deliberately holds no tokens (see smokeConfig), so
// it cannot discover a real project key on its own; the operator must supply
// one that exists on the source SonarQube Server.
func tier2ProjectKey(t *testing.T) string {
	t.Helper()
	key := strings.TrimSpace(os.Getenv("SMOKE_PROJECT_KEY"))
	if key == "" {
		t.Skipf("SMOKE_PROJECT_KEY not set — set it to a real project key on the source SonarQube Server to run this destructive tier")
	}
	return key
}

// TestTier2_PathA_Transfer exercises the transfer command's single-call
// extract -> structure -> mappings -> migrate chain for one project (see
// docs/REGRESSION-TESTING-PLAN.md Path A). Subtests run in order and share
// one export directory.
func TestTier2_PathA_Transfer(t *testing.T) {
	cfg := tier2Setup(t)
	projectKey := tier2ProjectKey(t)
	exportDir := t.TempDir()

	var transferDuration time.Duration

	t.Run("reset_dry_run", func(t *testing.T) {
		defer track(t, "2A", "reset_dry_run")()

		res := runCLI(t, "reset",
			"--config", cfg.path,
			"--dry-run",
			"--organization", cfg.org,
			"--export_directory", exportDir,
		)
		if res.exitCode != 0 {
			// A dry run against a brand-new export directory has no
			// organizations.csv to scope against yet, so this can fail
			// legitimately on the very first subtest of a fresh run.
			if strings.Contains(res.combined(), "organizations.csv") {
				logf(t, "reset_dry_run: fresh export dir has no organizations.csv yet, skipping: %s\n", res.combined())
				t.Skipf("dry run against a fresh export dir has no organizations.csv yet:\n%s", res.combined())
			}
			t.Fatalf("reset --dry-run: got exit %d, want 0\n--- output ---\n%s", res.exitCode, res.combined())
		}
		if !strings.Contains(res.stdout, "Dry run: no organizations will be modified.") {
			t.Errorf("reset --dry-run stdout does not contain the expected banner:\n%s", res.stdout)
		}
		if !strings.Contains(res.stdout, cfg.org) {
			t.Errorf("reset --dry-run stdout does not mention the target organization %q:\n%s", cfg.org, res.stdout)
		}
		assertClearMeta(t, latestRunDir(t, exportDir), true, false, cfg.org)
	})

	t.Run("transfer", func(t *testing.T) {
		defer track(t, "2A", "transfer")()

		// CAUTION: transfer uses --export_dir, not --export_directory.
		res := runCLI(t, "transfer",
			"--config", cfg.path,
			"--project_key_regexp", projectKey,
			"--export_dir", exportDir,
		)
		requireExit(t, res, 0, "transfer")
		assertNoPanics(t, res.combined())
		transferDuration = res.duration
	})

	t.Run("transfer_artifacts", func(t *testing.T) {
		defer track(t, "2A", "transfer_artifacts")()

		assertPDF(t, filepath.Join(exportDir, "migration_summary.pdf"))
		assertFileContains(t, filepath.Join(exportDir, "migration_summary.md"), 512)

		runDir := latestRunDir(t, exportDir)
		for _, name := range []string{"plan.json", "run_meta.json", "run_events.jsonl", "requests.log"} {
			p := filepath.Join(runDir, name)
			if !fileExists(p) {
				t.Errorf("expected %q under the latest run directory, but it is missing", p)
			}
		}
		// The real sync writes one syncIssueMetadata record per project,
		// now carrying the source total and the per-reason breakdown.
		n := assertIssueSyncRecords(t, runDir)
		logf(t, "transfer_artifacts: %d syncIssueMetadata record(s)\n", n)
	})

	t.Run("regtest", func(t *testing.T) {
		defer track(t, "2A", "regtest")()
		// Scoped to the one project this run actually transferred and to
		// the export dir it used — unscoped, regtest checks every project
		// on the source against the default "./migration-files" and fails
		// on projects this run never touched.
		runRegtest(t, cfg, "--project_key_regexp", projectKey, "--config", regtestConfigPath(t, cfg, exportDir))
	})

	t.Run("report_accuracy", func(t *testing.T) {
		defer track(t, "2A", "report_accuracy")()
		assertReportAccuracy(t, filepath.Join(exportDir, "migration_summary.md"), transferDuration)
	})
}

// TestTier2_PathB_FullPipeline exercises the multi-step extract -> structure
// -> mappings -> reset -> migrate flow (see docs/REGRESSION-TESTING-PLAN.md
// Path B). Both paths are required because they exercise different code
// paths. Subtests run in order and share one export directory, distinct from
// Path A's.
func TestTier2_PathB_FullPipeline(t *testing.T) {
	cfg := tier2Setup(t)
	projectKey := tier2ProjectKey(t)
	exportDir := t.TempDir()

	t.Run("extract", func(t *testing.T) {
		defer track(t, "2B", "extract")()

		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", projectKey,
			// #583 — a deliberately permissive cutoff: exercises the
			// --branch_analyzed_after code path live without excluding this
			// project's actual branches.
			"--branch_analyzed_after", "2000-01-01",
		)
		requireExit(t, res, 0, "extract")
	})

	t.Run("structure", func(t *testing.T) {
		defer track(t, "2B", "structure")()

		res := runCLI(t, "structure",
			"--config", cfg.path,
			"--export_directory", exportDir,
		)
		requireExit(t, res, 0, "structure")

		// structure emits sonarcloud_org_key EMPTY by design: mapping a source
		// org to a Cloud org is the operator's decision. Assert the column
		// exists rather than that it holds a value.
		assertCSVColumns(t, exportDir, "organizations.csv", "sonarcloud_org_key")

		// Now perform the edit the operator would make by hand. This is
		// required, not cosmetic: `reset` derives its target organization list
		// from this column (loadResetTargetOrgs in go/cmd/reset.go), so in an
		// isolated export dir it would otherwise find no orgs and refuse.
		setOrgMapping(t, exportDir, cfg.org)
	})

	t.Run("mappings", func(t *testing.T) {
		defer track(t, "2B", "mappings")()

		res := runCLI(t, "mappings",
			"--config", cfg.path,
			"--export_directory", exportDir,
		)
		requireExit(t, res, 0, "mappings")
	})

	t.Run("reset", func(t *testing.T) {
		defer track(t, "2B", "reset")()

		// This is the suite's one destructive call: it deletes migrated
		// entities from the SonarCloud organization(s) scoped by
		// --organization. It runs after "structure" (not before) so
		// organizations.csv already exists on disk for org scoping.
		res := runCLI(t, "reset",
			"--config", cfg.path,
			"--yes",
			"--organization", cfg.org,
			"--export_directory", exportDir,
		)
		requireExit(t, res, 0, "reset")
		assertClearMeta(t, latestRunDir(t, exportDir), false, true, cfg.org)
	})

	t.Run("migrate", func(t *testing.T) {
		defer track(t, "2B", "migrate")()

		res := runCLI(t, "migrate",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", projectKey,
			// #583 — same permissive cutoff as extract; exercises the
			// migrate-side filter live.
			"--branch_analyzed_after", "2000-01-01",
		)
		requireExit(t, res, 0, "migrate")
		assertNoPanics(t, res.combined())
		assertBaselineScansSubmitted(t, exportDir)
	})

	t.Run("regtest", func(t *testing.T) {
		defer track(t, "2B", "regtest")()
		// Scoped to the one project this run actually migrated and to the
		// export dir it used — unscoped, regtest checks every project on
		// the source against the default "./migration-files" and fails on
		// projects this run never touched.
		runRegtest(t, cfg, "--project_key_regexp", projectKey, "--config", regtestConfigPath(t, cfg, exportDir))
	})

	t.Run("migrate_idempotent", func(t *testing.T) {
		defer track(t, "2B", "migrate_idempotent")()

		// Re-running migrate against already-migrated entities exercises the
		// already-exists code paths (#550): groups, templates, gates, and
		// profiles that already exist on the target must be recognised as
		// "no action needed" rather than counted as new failures.
		res := runCLI(t, "migrate",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", projectKey,
		)
		requireExit(t, res, 0, "migrate (idempotent re-run)")
		assertNoPanics(t, res.combined())
		runRegtest(t, cfg, "--project_key_regexp", projectKey, "--config", regtestConfigPath(t, cfg, exportDir))
		assertCumulativeReport(t, filepath.Join(exportDir, "migration_summary.md"), 2)
	})

	t.Run("sync_issues", func(t *testing.T) {
		defer track(t, "2B", "sync_issues")()

		// CAUTION: sync-issues shares transfer's flagExportDir constant
		// (go/cmd), so it takes --export_dir, not --export_directory.
		res := runCLI(t, "sync-issues",
			"--config", cfg.path,
			"--project_key_regexp", projectKey,
			"--export_dir", exportDir,
		)
		requireExit(t, res, 0, "sync-issues")
	})

	t.Run("analysis_report", func(t *testing.T) {
		defer track(t, "2B", "analysis_report")()

		runDir := latestRunDir(t, exportDir)
		runID := filepath.Base(runDir)

		res := runCLI(t, "analysis_report", runID, "--export_directory", exportDir)
		requireExit(t, res, 0, "analysis_report")

		// This pipeline migrates project data, so requests.log normally holds
		// POST requests to report on. If the test project happens to have no
		// issues/hotspots to push, requests.log holds none either:
		// cmd/analysis_report.go prints this exact message and exits 0
		// without writing the CSV. That is the tool working as designed,
		// not a failure.
		if strings.Contains(res.stdout, "No POST requests found in requests.log") {
			return
		}

		reportPath := filepath.Join(runDir, "final_analysis_report.csv")
		raw, err := os.ReadFile(reportPath)
		if err != nil {
			t.Fatalf("expected %q to exist: %v", reportPath, err)
		}
		lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
		if len(lines) < 2 {
			t.Errorf("%q has fewer than 2 lines (want a header plus at least one data row): got %d", reportPath, len(lines))
		}
	})

	// #685 — groups and permission templates migrated in SEPARATE runs. The
	// three subtests below must stay together and last: analysis_report
	// above reads the latest run dir, which they replace.
	//
	// The reset comes first on purpose. The earlier migrate runs already
	// created every template AND every template grant, so a tranche run
	// against that target would pass whether or not it granted anything
	// (the unfixed binary passes it too). Wiping the target forces the
	// templates tranche to create the grants itself.
	t.Run("reset_for_tranche", func(t *testing.T) {
		defer track(t, "2B", "reset_for_tranche")()

		res := runCLI(t, "reset",
			"--config", cfg.path,
			"--yes",
			"--organization", cfg.org,
			"--export_directory", exportDir,
		)
		requireExit(t, res, 0, "reset (before the tranche runs)")
		assertClearMeta(t, latestRunDir(t, exportDir), false, true, cfg.org)
	})

	t.Run("migrate_groups_tranche", func(t *testing.T) {
		defer track(t, "2B", "migrate_groups_tranche")()

		res := runCLI(t, "migrate",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--objects", "groups",
		)
		requireExit(t, res, 0, "migrate --objects groups")
		assertNoPanics(t, res.combined())
	})

	t.Run("migrate_templates_tranche", func(t *testing.T) {
		defer track(t, "2B", "migrate_templates_tranche")()

		// This run has no createGroups output of its own (the groups were
		// migrated by the previous run), so every template group grant must
		// resolve its group by name in the target.
		res := runCLI(t, "migrate",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--objects", "permission_templates",
		)
		requireExit(t, res, 0, "migrate --objects permission_templates")
		assertNoPanics(t, res.combined())
		// The unfixed binary logged nothing when it dropped a grant, so
		// these messages only prove the resolver did not give up; the real
		// oracle is the grant check below.
		for _, bad := range []string{
			"setTemplateGroupPermissions: the group does not exist in the target organization",
			"setTemplateGroupPermissions: could not look up the group",
		} {
			if strings.Contains(res.combined(), bad) {
				t.Errorf("the templates tranche output contains %q (#685)\n--- output ---\n%s", bad, res.combined())
			}
		}

		// The cumulative report: the reset above is organization-scoped and
		// completed (clear.json: completed=true, organizations=[cfg.org]),
		// so CollectCumulativeSummary (go/internal/report/summary/
		// cumulative.go earlierRuns/readReset) treats every migrate run older
		// than it as wiped for this org. dropOrganizations strips their
		// entities and a run left with none is dropped, so the "migrate" and
		// "migrate_idempotent" runs no longer count. Only the groups run and
		// this templates run remain: 2, not the 4 a never-reset directory
		// would list.
		assertCumulativeReport(t, filepath.Join(exportDir, "migration_summary.md"), 2)

		// The oracle. The harness holds no tokens and never calls
		// SonarQube, so both sides come from files on disk: the grants the
		// source extract says must exist, and the grant POSTs this run
		// logged to requests.log.
		runDir := latestRunDir(t, exportDir)
		want, custom := expectedTemplateGrants(t, extractRunDir(t, exportDir), runDir)
		if custom == 0 {
			msg := fmt.Sprintf("the source has no permission-template grant for a custom group among the %d expected grant(s) (only built-in Members grants, or none): add a template that grants a custom group to the source server, otherwise this test proves nothing about #685", len(want))
			logf(t, "SKIP migrate_templates_tranche: %s\n", msg)
			t.Skip(msg)
		}
		got := loggedTemplateGrants(t, runDir)
		var missing []string
		for g, name := range want {
			if !got[g] {
				missing = append(missing, fmt.Sprintf("template %q (%s) group %q permission %q", name, g.cloudTemplateID, g.group, g.perm))
			}
		}
		sort.Strings(missing)
		logf(t, "template grants: %d expected (%d for custom groups), %d granted, %d missing\n", len(want), custom, len(want)-len(missing), len(missing))
		if len(missing) > 0 {
			t.Errorf("%d of %d expected template group grants were never POSTed successfully to /api/permissions/add_group_to_template by the templates tranche (#685):\n  %s",
				len(missing), len(want), strings.Join(missing, "\n  "))
		}
	})
}

// templateGrant is one permission of one group on one SonarQube Cloud
// permission template: the unit the #685 oracle compares.
type templateGrant struct{ cloudTemplateID, group, perm string }

// extractRunDir returns the newest run directory under exportDir holding an
// extract.json. The directory also holds the reset and migrate run dirs
// (run_meta.json / clear.json), whose feeds are not the source of truth.
func extractRunDir(t *testing.T, exportDir string) string {
	t.Helper()
	entries, err := os.ReadDir(exportDir)
	if err != nil {
		t.Fatalf("reading export dir %q: %v", exportDir, err)
	}
	var runs []string
	for _, e := range entries {
		if e.IsDir() && runDirRE.MatchString(e.Name()) && fileExists(filepath.Join(exportDir, e.Name(), "extract.json")) {
			runs = append(runs, e.Name())
		}
	}
	if len(runs) == 0 {
		t.Fatalf("no extract run directory (one holding extract.json) found under %q", exportDir)
	}
	sort.Strings(runs)
	return filepath.Join(exportDir, runs[len(runs)-1])
}

// expectedTemplateGrants derives, from files only, every template group
// grant the templates tranche must have made. It joins:
//   - the extract's getTemplateGroupsScanners / getTemplateGroupsViewers
//     feeds (rows: templateId, name = group, permissions[], serverUrl), and
//   - the templates run's createPermissionTemplates output, mapping each
//     migrated source template (server_url + source_template_key) to its
//     cloud_template_id.
//
// Only templates present in createPermissionTemplates are expected: a
// template whose projectKeyPattern matches no extracted project is not
// migrated by design (structure MapTemplates), which is the normal case when
// the extract was scoped by --project_key_regexp. The group rules mirror
// runSetTemplateGroupPermissions (go/internal/migrate/tasks_permissions.go)
// and builtin_groups.go: the administrators group, the migration groups and
// "Anyone" (reserved on the target, never granted) are skipped, sonar-users
// becomes Members and is never granted admin, and (template, group, perm)
// is deduplicated across both feeds. It returns the grants (value: template
// name for failure messages) and how many are for a group other than Members.
func expectedTemplateGrants(t *testing.T, extractDir, templatesRunDir string) (map[templateGrant]string, int) {
	t.Helper()

	type cloudTemplate struct{ id, name string }
	migrated := map[string]cloudTemplate{} // server_url \x00 source_template_key
	templates, err := common.NewDataStore(templatesRunDir).ReadAll("createPermissionTemplates")
	if err != nil {
		t.Fatalf("reading createPermissionTemplates from %s: %v", templatesRunDir, err)
	}
	for _, raw := range templates {
		var row struct {
			ServerURL   string `json:"server_url"`
			SourceKey   string `json:"source_template_key"`
			CloudID     string `json:"cloud_template_id"`
			Name        string `json:"name"`
			SonarCloudO string `json:"sonarcloud_org_key"`
		}
		if json.Unmarshal(raw, &row) != nil || row.ServerURL == "" || row.SourceKey == "" || row.CloudID == "" || row.SonarCloudO == "" {
			continue
		}
		migrated[row.ServerURL+"\x00"+row.SourceKey] = cloudTemplate{row.CloudID, row.Name}
	}

	skip := map[string]bool{
		"sonar-administrators": true, "Anyone": true,
		"migration-scanners": true, "migration-viewers": true,
	}
	want := map[templateGrant]string{}
	custom := 0
	for _, feed := range []string{"getTemplateGroupsScanners", "getTemplateGroupsViewers"} {
		rows, err := common.NewDataStore(extractDir).ReadAll(feed)
		if err != nil {
			t.Fatalf("reading %s from %s: %v", feed, extractDir, err)
		}
		for _, raw := range rows {
			var row struct {
				TemplateID  string   `json:"templateId"`
				Name        string   `json:"name"`
				Permissions []string `json:"permissions"`
				ServerURL   string   `json:"serverUrl"`
			}
			if json.Unmarshal(raw, &row) != nil || row.TemplateID == "" || row.Name == "" || skip[row.Name] {
				continue
			}
			tmpl, ok := migrated[row.ServerURL+"\x00"+row.TemplateID]
			if !ok {
				continue
			}
			group := row.Name
			if group == "sonar-users" {
				group = "Members"
			}
			for _, perm := range row.Permissions {
				if perm == "" || (row.Name == "sonar-users" && perm == "admin") {
					continue
				}
				g := templateGrant{tmpl.id, group, perm}
				if _, dup := want[g]; dup {
					continue
				}
				want[g] = tmpl.name
				if group != "Members" {
					custom++
				}
			}
		}
	}
	return want, custom
}

// loggedTemplateGrants returns the template grants a run POSTed successfully
// to /api/permissions/add_group_to_template, read from its requests.log.
// Each line is one JSON object:
//
//	{"payload":{"data":{"groupName":"g","organization":"o","permission":"scan",
//	 "templateId":"AaHN..."},"method":"POST","status":204,
//	 "url":"/api/permissions/add_group_to_template"},
//	 "process_type":"request_completed","status":"success"}
//
// The body sits under payload data, json or params (an object or a JSON
// string), and a request failed when its numeric status is >= 400, or, with
// no numeric status, when the line's status is "failure": the same rules as
// parseConfigLogLine, configRequestBody and isFailure in
// go/internal/report/summary (unexported there, hence reimplemented).
func loggedTemplateGrants(t *testing.T, runDir string) map[templateGrant]bool {
	t.Helper()
	path := filepath.Join(runDir, "requests.log")
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()

	got := map[templateGrant]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for sc.Scan() {
		var entry map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(sc.Text())), &entry) != nil {
			continue
		}
		payload, _ := entry["payload"].(map[string]any)
		if payload == nil || entry["process_type"] != "request_completed" || payload["method"] != "POST" {
			continue
		}
		if u, _ := payload["url"].(string); !strings.HasSuffix(u, "/api/permissions/add_group_to_template") {
			continue
		}
		if status, ok := payload["status"].(float64); ok {
			if status >= 400 {
				continue
			}
		} else if logStatus, _ := entry["status"].(string); logStatus == "failure" {
			continue
		}
		body := requestLogBody(payload)
		tid, _ := body["templateId"].(string)
		group, _ := body["groupName"].(string)
		perm, _ := body["permission"].(string)
		if tid != "" && group != "" && perm != "" {
			got[templateGrant{tid, group, perm}] = true
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return got
}

// requestLogBody returns the request body of a requests.log payload.
func requestLogBody(payload map[string]any) map[string]any {
	for _, key := range []string{"data", "json", "params"} {
		switch v := payload[key].(type) {
		case map[string]any:
			return v
		case string:
			var m map[string]any
			if json.Unmarshal([]byte(v), &m) == nil {
				return m
			}
		}
	}
	return map[string]any{}
}

// mdSeparatorCellRE matches one cell of a Markdown table's header-separator
// row, e.g. the "---" or ":---:" pieces of "|---|:---:|---|".
var mdSeparatorCellRE = regexp.MustCompile(`^:?-+:?$`)

// assertReportAccuracy checks migration_summary.md against the defect
// classes fixed by commit 4a76134 ("make the migration report's numbers and
// outcomes trustworthy"). The exact Markdown layout is NOT pinned by this
// test: every check here is regex-based and logs + skips itself rather than
// failing when its pattern finds nothing, so a future layout change degrades
// this test to a no-op instead of a false failure.
func assertReportAccuracy(t *testing.T, mdPath string, observedWallClock time.Duration) {
	t.Helper()

	raw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("reading %q: %v", mdPath, err)
	}
	lines := strings.Split(string(raw), "\n")

	// Assertion A guards the defect where skipped items whose reason had no
	// entry in skipReasonOrder were counted in a section's total but never
	// rendered, so a row's own parts stopped summing to its own whole (e.g.
	// "284 skipped" above a table that only listed 274 rows).
	assertAttemptedRowsBalance(t, lines)

	// Assertion B guards the defect where the retry ledger's Last Status
	// column was blank because an HTTP status logged as a number was read
	// back as a string; that class of bug renders status codes as quoted
	// strings (e.g. "404") instead of plain numbers.
	quotedStatusRE := regexp.MustCompile(`"\d{3}"`)
	if matches := quotedStatusRE.FindAllString(string(raw), -1); len(matches) > 0 {
		t.Errorf("migration_summary.md renders an HTTP status code as a quoted string (found %v) — status codes must render as plain numbers, not quoted strings (4a76134)", matches)
	}

	// Assertion C guards the defect where the four coarse phase durations
	// summed per-task times of tasks that run concurrently (reporting, per
	// the fix's own example, 47.9s of work inside a 26.7s run) instead of
	// measuring the wall-clock union.
	assertTotalDurationSane(t, lines, observedWallClock)

	// Assertion D (#583) is best-effort: this run's --branch_analyzed_after
	// cutoff (2000-01-01, see TestTier2_PathB_FullPipeline) is deliberately
	// permissive, so the test project's real branches are not expected to
	// trigger a force-included main branch. It only checks that IF the
	// section is present, it renders the exact heading the report package
	// emits — never fails when the section is absent.
	assertForcedMainBranchSectionWellFormed(t, string(raw))

	// Assertion E: the issue-sync reason breakdown, when rendered, lists
	// "<n> <reason>" items with known reason labels — never a raw ir=
	// marker leaking through.
	assertIssueSyncReasonsWellFormed(t, string(raw))
}

// issueSyncReasonsRE matches one rendered reason breakdown, e.g. "by reason:
// 2 false positive, 3 with comments (an issue counts under every reason it
// matches)".
var issueSyncReasonsRE = regexp.MustCompile(`by reason: \d+ (false positive|accepted|won't fix|with manual severity|with custom tags|with comments)(, \d+ (false positive|accepted|won't fix|with manual severity|with custom tags|with comments))* \(an issue counts under every reason it matches\)`)

func assertIssueSyncReasonsWellFormed(t *testing.T, raw string) {
	t.Helper()
	if strings.Contains(raw, "|syncStats:") {
		t.Errorf("migration_summary.md leaks a raw |syncStats: marker")
	}
	n := strings.Count(raw, "by reason:")
	if n == 0 {
		t.Logf("assertIssueSyncReasonsWellFormed: no issue-sync reason breakdown in migration_summary.md (no triaged issues synced), skipping")
		return
	}
	if got := len(issueSyncReasonsRE.FindAllString(raw, -1)); got != n {
		t.Errorf("migration_summary.md has %d \"by reason:\" breakdown(s) but only %d are well formed", n, got)
	}
}

// assertCumulativeReport checks that migration_summary.md is cumulative over
// the wantRuns migrate runs since the reset (#667): it carries the "Migration
// Runs" section and lists every one of those runs.
func assertCumulativeReport(t *testing.T, mdPath string, wantRuns int) {
	t.Helper()

	raw, err := os.ReadFile(mdPath)
	if err != nil {
		t.Fatalf("reading %q: %v", mdPath, err)
	}
	md := string(raw)
	if !strings.Contains(md, "## Migration Runs") {
		t.Fatalf("migration_summary.md has no \"Migration Runs\" section after %d migrate runs — the report is not cumulative (#667)", wantRuns)
	}
	if want := fmt.Sprintf("cumulative over %d migration runs", wantRuns); !strings.Contains(md, want) {
		t.Errorf("migration_summary.md does not say %q", want)
	}
	rowRE := regexp.MustCompile(`(?m)^\| \d{4}-\d{2}-\d{2}-\d+ \|`)
	if got := len(rowRE.FindAllString(md, -1)); got != wantRuns {
		t.Errorf("migration_summary.md lists %d runs in Migration Runs, want %d", got, wantRuns)
	}
}

// assertForcedMainBranchSectionWellFormed implements Assertion D (#583): if
// migration_summary.md contains a "Force-Included Main Branches" section
// (WarningLedger.ForcedMainBranches, go/internal/report/summary), it must
// use the exact heading text the report package renders. Logs and returns
// without failing when the section is absent — a live run's real branch
// dates aren't controlled by this test, so force-inclusion is not
// guaranteed to occur.
func assertForcedMainBranchSectionWellFormed(t *testing.T, raw string) {
	t.Helper()

	const heading = "Force-Included Main Branches"
	if !strings.Contains(raw, heading) {
		t.Logf("assertForcedMainBranchSectionWellFormed: no %q section found in migration_summary.md — this run's branches did not trigger --branch_analyzed_after force-inclusion, skipping", heading)
		return
	}
	if !strings.Contains(raw, "Analysis Date") || !strings.Contains(raw, "Cutoff") {
		t.Errorf("migration_summary.md has a %q section but is missing the expected Analysis Date / Cutoff columns", heading)
	}
}

// assertAttemptedRowsBalance implements Assertion A: it looks for a Markdown
// table header row naming attempted/succeeded/skipped/failed columns (in any
// order, case-insensitive) and, for every parseable data row under it,
// checks succeeded+skipped+failed == attempted. It logs and returns without
// failing when no such header is found anywhere in the report.
func assertAttemptedRowsBalance(t *testing.T, lines []string) {
	t.Helper()

	found := false
	for i := 0; i < len(lines); i++ {
		header := lines[i]
		if !strings.Contains(header, "|") {
			continue
		}
		lower := strings.ToLower(header)
		if !strings.Contains(lower, "attempted") || !strings.Contains(lower, "succeeded") ||
			!strings.Contains(lower, "skipped") || !strings.Contains(lower, "failed") {
			continue
		}
		found = true

		cols := splitMarkdownRow(header)
		idx := map[string]int{}
		for ci, c := range cols {
			cl := strings.ToLower(strings.TrimSpace(c))
			switch {
			case strings.Contains(cl, "attempted"):
				idx["attempted"] = ci
			case strings.Contains(cl, "succeeded"):
				idx["succeeded"] = ci
			case strings.Contains(cl, "skipped"):
				idx["skipped"] = ci
			case strings.Contains(cl, "failed"):
				idx["failed"] = ci
			}
		}
		if len(idx) != 4 {
			logf(t, "report_accuracy: header row %q named all four words but only %d resolved to distinct columns; skipping this table\n", header, len(idx))
			continue
		}

		for j := i + 1; j < len(lines) && strings.Contains(lines[j], "|"); j++ {
			row := splitMarkdownRow(lines[j])
			if isMarkdownSeparatorRow(row) {
				continue
			}
			attempted, okA := parseIntCell(row, idx["attempted"])
			succeeded, okS := parseIntCell(row, idx["succeeded"])
			skipped, okK := parseIntCell(row, idx["skipped"])
			failed, okF := parseIntCell(row, idx["failed"])
			if !okA || !okS || !okK || !okF {
				// Not every row under the header is numeric (e.g. a Totals
				// row phrased differently, or a non-numeric placeholder) —
				// skip rather than fail on a row this check cannot read.
				continue
			}
			if succeeded+skipped+failed != attempted {
				t.Errorf("report_accuracy: row does not balance (succeeded=%d + skipped=%d + failed=%d = %d, want attempted=%d): %q",
					succeeded, skipped, failed, succeeded+skipped+failed, attempted, lines[j])
			}
		}
	}

	if !found {
		logf(t, "report_accuracy: no table header naming attempted/succeeded/skipped/failed found; skipping Assertion A\n")
	}
}

// splitMarkdownRow splits one Markdown table row into its cells, preserving
// empty cells so column indices stay aligned with the header row.
func splitMarkdownRow(line string) []string {
	trimmed := strings.TrimSpace(line)
	trimmed = strings.TrimPrefix(trimmed, "|")
	trimmed = strings.TrimSuffix(trimmed, "|")
	parts := strings.Split(trimmed, "|")
	for i, p := range parts {
		parts[i] = strings.TrimSpace(p)
	}
	return parts
}

// isMarkdownSeparatorRow reports whether row is a Markdown table's header
// separator row (e.g. the cells of "|---|:---:|---|").
func isMarkdownSeparatorRow(row []string) bool {
	for _, c := range row {
		if c == "" {
			continue
		}
		if !mdSeparatorCellRE.MatchString(c) {
			return false
		}
	}
	return true
}

// parseIntCell parses row[idx] as an integer, tolerating thousands
// separators (commas) a human-readable report might use. It returns ok=false
// rather than failing on anything it cannot parse.
func parseIntCell(row []string, idx int) (int, bool) {
	if idx < 0 || idx >= len(row) {
		return 0, false
	}
	cell := strings.ReplaceAll(strings.TrimSpace(row[idx]), ",", "")
	if cell == "" {
		return 0, false
	}
	n, err := strconv.Atoi(cell)
	if err != nil {
		return 0, false
	}
	return n, true
}

// assertTotalDurationSane implements Assertion C: it looks for a line
// mentioning "duration" or "elapsed" (case-insensitive) that also carries a
// Go-style duration value (e.g. "1m2.5s", "350ms") and checks it does not
// exceed 2x the CLI's own observed wall-clock duration for the run — that
// gap is exactly what "summed per-task times" looks like from the outside.
// It logs and returns without failing when no such line is found.
func assertTotalDurationSane(t *testing.T, lines []string, observedWallClock time.Duration) {
	t.Helper()

	labelRE := regexp.MustCompile(`(?i)duration|elapsed`)
	// Ordered h, ms, m, s so the greedy repeated group prefers the two-letter
	// "ms" unit over matching a bare "m" and stranding the trailing "s".
	valueRE := regexp.MustCompile(`(?:\d+(?:\.\d+)?(?:h|ms|m|s))+`)

	for _, line := range lines {
		if !labelRE.MatchString(line) {
			continue
		}
		rawValue := valueRE.FindString(line)
		if rawValue == "" {
			continue
		}
		reported, err := time.ParseDuration(rawValue)
		if err != nil {
			logf(t, "report_accuracy: found duration-like text %q on line %q but could not parse it: %v\n", rawValue, line, err)
			continue
		}
		maxAllowed := observedWallClock * 2
		if reported > maxAllowed {
			t.Errorf("report_accuracy: reported duration %s (line %q) is more than 2x the observed wall-clock transfer duration %s — looks like durations were summed instead of measured as wall-clock (4a76134)",
				reported, strings.TrimSpace(line), observedWallClock)
		} else {
			logf(t, "report_accuracy: reported duration %s is within 2x observed wall-clock %s (line %q)\n", reported, observedWallClock, line)
		}
		return
	}
	logf(t, "report_accuracy: no duration-like line found near \"duration\"/\"elapsed\"; skipping Assertion C\n")
}

// readRunRows reads every JSON record of one task's results.*.jsonl under
// runDir (empty when the task wrote none).
func readRunRows(t *testing.T, runDir, task string) []map[string]any {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(runDir, task, "results.*.jsonl"))
	if err != nil {
		t.Fatalf("listing %s results: %v", task, err)
	}
	var rows []map[string]any
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("reading %q: %v", f, err)
		}
		for _, line := range strings.Split(string(raw), "\n") {
			var row map[string]any
			if line != "" && json.Unmarshal([]byte(line), &row) == nil {
				rows = append(rows, row)
			}
		}
	}
	return rows
}

// countCompletedCESubmits counts the successful /api/ce/submit calls in a
// requests.log. Only parsed request_completed entries with a non-error status
// count, so start lines, failures and unparseable lines are ignored.
func countCompletedCESubmits(t *testing.T, path string) int {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("opening %s: %v", path, err)
	}
	defer func() { _ = f.Close() }()
	n := 0
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1024*1024), 10*1024*1024)
	for sc.Scan() {
		var entry map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(sc.Text())), &entry) != nil || entry["process_type"] != "request_completed" {
			continue
		}
		payload, _ := entry["payload"].(map[string]any)
		if payload == nil || payload["method"] != "POST" {
			continue
		}
		if u, _ := payload["url"].(string); !strings.HasSuffix(u, "/api/ce/submit") {
			continue
		}
		if status, ok := payload["status"].(float64); ok && status >= 400 {
			continue
		}
		if st, _ := entry["status"].(string); st == "failure" {
			continue
		}
		n++
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return n
}

// assertBaselineScansSubmitted covers #696: a branch whose new code period is
// PREVIOUS_VERSION or SPECIFIC_ANALYSIS gets a second, backdated analysis
// ahead of its latest one. The harness holds no SonarQube Cloud token (see
// smokeConfig) and requests.log does not record multipart bodies, so the
// submissions cannot be attributed to a project or branch from the log. The
// check is therefore scoped to what the migrate run itself migrated: from the
// importProjectData rows it takes the branches imported successfully, joins
// the extract's baselines to them (source key -> cloud key through
// createProjects), and requires at least one submission per migrated branch
// plus one per migrated baseline branch. Baselines of branches that were not
// imported successfully are not expected and are logged. Skips itself, with a
// log line, when the source has no baseline, the run left no requests.log or
// no branch was imported.
func assertBaselineScansSubmitted(t *testing.T, exportDir string) {
	t.Helper()
	baselines := readNewCodeBaselines(t, extractRunDir(t, exportDir))
	if len(baselines) == 0 {
		logf(t, "baseline_scans: source project has no PREVIOUS_VERSION / SPECIFIC_ANALYSIS branch, skipping\n")
		return
	}
	runDir := latestRunDir(t, exportDir)
	logPath := filepath.Join(runDir, "requests.log")
	if !fileExists(logPath) {
		logf(t, "baseline_scans: no requests.log in the migrate run dir, skipping\n")
		return
	}
	type branchID struct{ cloudKey, branch string }
	migrated := map[branchID]bool{}
	for _, r := range readRunRows(t, runDir, "importProjectData") {
		key, _ := r["cloud_project_key"].(string)
		branch, _ := r["branch"].(string)
		if status, _ := r["status"].(string); strings.EqualFold(status, "success") && key != "" && branch != "" {
			migrated[branchID{key, branch}] = true
		}
	}
	if len(migrated) == 0 {
		logf(t, "baseline_scans: the migrate run imported no branch successfully, skipping\n")
		return
	}
	cloudKeys := map[[2]string]string{}
	for _, r := range readRunRows(t, runDir, "createProjects") {
		key, _ := r["key"].(string)
		server, _ := r["server_url"].(string)
		cloud, _ := r["cloud_project_key"].(string)
		cloudKeys[[2]string{server, key}] = cloud
	}
	expected := len(migrated)
	var migratedBaselines []newCodeBaseline
	for _, b := range baselines {
		if migrated[branchID{cloudKeys[[2]string{b.ServerURL, b.ProjectKey}], b.Branch}] {
			expected++
			migratedBaselines = append(migratedBaselines, b)
		} else {
			logf(t, "baseline_scans: baseline of %s / %s was not imported successfully (or has no cloud mapping), not expected\n", b.ProjectKey, b.Branch)
		}
	}
	if got := countCompletedCESubmits(t, logPath); got < expected {
		t.Errorf("baseline_scans: %d migrated branch(es) incl. their baselines need at least %d report submissions, requests.log shows %d completed", len(migrated), expected, got)
	}
	assertSpecificAnalysisReported(t, exportDir, migratedBaselines)
}

// assertSpecificAnalysisReported checks the #696 report output for a source
// branch with specific-analysis new code and a migrated baseline: the
// migration summary carries the limitation bullet naming it. Skips with an
// explicit log line when the fixture has no such branch or no summary.
func assertSpecificAnalysisReported(t *testing.T, exportDir string, baselines []newCodeBaseline) {
	t.Helper()
	found := false
	for _, b := range baselines {
		found = found || b.NCDType == "SPECIFIC_ANALYSIS"
	}
	if !found {
		logf(t, "baseline_scans: fixture has no migrated SPECIFIC_ANALYSIS baseline, skipping the report Details / limitation assertions\n")
		return
	}
	md, err := os.ReadFile(filepath.Join(exportDir, "migration_summary.md"))
	if err != nil {
		logf(t, "baseline_scans: no migration_summary.md (%v), skipping the report Details / limitation assertions\n", err)
		return
	}
	if !strings.Contains(string(md), "does not support new code defined by a specific analysis") {
		t.Errorf("baseline_scans: the source has a SPECIFIC_ANALYSIS branch with a baseline, but migration_summary.md has no specific-analysis limitation bullet")
	}
}
