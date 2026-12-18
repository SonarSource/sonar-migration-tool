// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/report/summary"
	"github.com/spf13/cobra"
)

// flagForce is migrate's --force (#739).
const flagForce = "force"

var migrateCmd = &cobra.Command{
	Use:   "migrate",
	Short: "Migrate configurations to SonarQube Cloud",
	Long: `Migrate SonarQube Server configurations to SonarQube Cloud.
User must run structure and mappings commands and add SonarQube Cloud
organization keys to organizations.csv.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := buildMigrateConfig(cmd, args)
		if err != nil {
			return err
		}
		if err := validateAPIMaxRatePerMin(cfg.APIMaxRatePerMin); err != nil {
			return err
		}
		// migrate's target is always SonarQube Cloud (#573).
		warnIfConcurrencyDeprecated(cfg.Concurrency)
		if cfg.Token == "" || cfg.EnterpriseKey == "" {
			return fmt.Errorf("TOKEN and ENTERPRISE_KEY are required (--target_token/--enterprise_key flags or in config file)")
		}
		runID, err := migrate.RunMigrate(cmd.Context(), cfg)
		// Attempt the summary report whenever a run directory exists, even
		// if RunMigrate returned an error — a partial/failed run still has
		// useful timings, failures, and warnings to surface.
		if runID != "" {
			runDir := filepath.Join(cfg.ExportDirectory, runID)
			if pdfPath, mdPath, reportErr := summary.GenerateReports(runDir, cfg.ExportDirectory, cfg.ExportDirectory); reportErr == nil {
				fmt.Printf("PDF summary report: %s\n", pdfPath)
				fmt.Printf("Markdown summary report: %s\n", mdPath)
			}
		}
		if err != nil {
			return err
		}
		printExportDirNotice(cfg.ExportDirectory)
		return nil
	},
}

func init() {
	f := migrateCmd.Flags()
	f.StringP("config", "c", "", "Path to JSON configuration file")
	f.String(flagTargetToken, "", "SonarQube Cloud authentication token")
	f.String("enterprise_key", "", "SonarQube Cloud enterprise key")
	f.String("edition", "", "SonarQube Cloud license edition")
	f.String(flagTargetURL, "", "URL of SonarQube Cloud")
	// Deprecated aliases (#406): kept so existing scripts keep working.
	f.String("url", "", "")
	f.String("token", "", "")
	_ = f.MarkDeprecated("url", "use --target_url instead")
	_ = f.MarkDeprecated("token", "use --target_token instead")
	f.String("run_id", "", "ID of a run to resume in case of failures")
	f.Int("concurrency", 0, "Starting number of concurrent requests. Deprecated (#573): "+
		"only seeds the initial value now — concurrency is always dynamically re-evaluated every 30s from observed SonarQube Cloud API latency. "+
		"Use --"+flagAPIMaxRatePerMin+" instead to control the target rate.")
	f.Int(flagAPIMaxRatePerMin, 0, fmt.Sprintf(
		"Max sustained SonarQube Cloud API calls/min, as a sliding window (default: 1500, valid range [%d,%d]). "+
			"Concurrency is dynamically adjusted to approach this rate without exceeding it (#573).",
		minAPIMaxRatePerMin, maxAPIMaxRatePerMin))
	f.Int("project_data_build_concurrency", 0, "Maximum number of scanner reports built at once during project-data migration (default: adaptive to memory available to this process, floor 4, cap 20; falls back to 4 when memory can't be detected, e.g. non-Linux). Set explicitly to override — lower it if the migration runs out of memory; raise it toward --concurrency if report building is the bottleneck.")
	f.Int("timeout", 0, "Per-HTTP-request timeout in seconds (default: 60). The project lookup and profile comparison, which page through results, wait up to twice this. Maps to the top-level timeout config field.")
	f.String("export_directory", "", "Root directory containing all SonarQube exports")
	f.String("target_task", "", "Name of a specific migration task to complete")
	f.Bool("skip_profiles", false, "Deprecated and ignored (#399): profile creation is sequential now. Remove this option.")
	_ = f.MarkHidden("skip_profiles")
	f.Bool(flagSkipIssueSync, false, "Skip the final per-issue and per-hotspot metadata sync (#299). Same semantics as the skip_issue_sync config-file field — defaults to false (sync happens); pass the flag to skip.")
	f.Bool(flagSkipProjectDataMigration, false, "Skip the entire project-data migration: importProjectData and the trailing per-issue/per-hotspot sync (#303). Defaults to false (data is migrated); pass the flag to skip.")
	f.Bool(flagFastSync, false, "Sync only the hotspots that are not in TO_REVIEW state. Defaults to false, which also syncs TO_REVIEW hotspots that carry a user comment (SonarQube's own technical comments do not count). A TO_REVIEW hotspot that is not selected is not visited at all: no lookup on the target, no tag, no back-link. #527, #699.")
	f.Bool(flagUseSLBForReferenceBranchNewCode, false, useSLBFlagUsage+" (maps to use_slb_for_reference_branch_new_code)")
	f.Bool(flagMigrateHistory, false, "PoC: replay each project's extracted historical analysis snapshots as separate, backdated analyses on the target, per migrated branch (every branch, not just main — #625), before that branch's regular current-snapshot import (#554). Defaults to false; requires extract to have run with --migrate_history too.")
	f.String("default_organization", "", "SonarQube Cloud organization to migrate every project into when organizations.csv has no mapping defined. Ignored if any mapping is present.")
	f.String("project_key_pattern", "", "Template for target project keys, built from <ORIGINAL_PROJECT_KEY> and <ORGANIZATION_KEY> (default: <ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>). #138")
	f.StringSlice("exclude_branches", nil, "Glob patterns for non-main branches to skip during project data import (e.g. feature/*,bugfix/*)")
	registerPortfolioFlags(migrateCmd, "migrate")
	f.String(flagGroupNameRegexp, "", "Regexp pattern of user group names to migrate, applied on top of whatever the extract phase already limited getGroups to, to migrate groups in slices. Always compiled as a full-match regex implicitly anchored with ^ and $. Empty means every extracted group is migrated (default). #669.")
	f.String(flagBranchRegexp, "", "Regexp pattern of branch names to migrate, applied on top of whatever the extract phase already limited getBranches to. Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"(main|master)\" matches only branches literally named main or master. The project's main branch is always migrated regardless of match. Empty means every extracted branch is migrated (default). #582.")
	f.String("objects", "", "Comma-separated list of object categories to migrate: "+strings.Join(common.AllObjects, ", ")+" (aliases: qp, qg, pt, lp). Omit to migrate everything (default). #536")
	f.Bool(flagForce, false, "Also migrate the objects of the selected --objects categories that the mapping CSVs leave out because nothing uses them, e.g. groups with no permission. Requires --objects; supported: "+strings.Join(migrate.ForceSupportedObjects, ", ")+". Adds objects only: it never overwrites an existing object, grants no permission or membership, and skips an object with no single destination organization. #739")
	registerProjectKeyFlags(f, "Regexp pattern of source project keys to migrate (only applies when the projects category is selected via --objects). Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"BANKING_.+\" matches every key starting with BANKING_, not just a key containing that substring. A plain key like \"my-project\" matches only itself. #536, #592")
	f.Int(flagMaxNumberOfBranches, 0, fmt.Sprintf(maxNumberOfBranchesUsage, common.DefaultMaxNumberOfBranches))
	f.Int(flagMaxIssueComments, 0, fmt.Sprintf("Max most-recent source comments replayed onto each migrated issue/hotspot (default %d, max %d) — reduces SonarQube Cloud API pressure on long comment threads (#571).", migrate.DefaultMaxIssueComments, migrate.MaxAllowedIssueComments))
	registerPermissionTemplateFlags(f, "Regexp pattern of permission template names to migrate (only applies when the permission_templates category is selected), to migrate templates in slices. Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"Team-A.*\" matches every template whose name starts with Team-A. Empty means every extracted template is migrated (default). #665.")
	f.String(flagBranchAnalyzedAfter, "", "Only select branches analyzed on or after this date (YYYY-MM-DD) during migrate. The project's main branch is always selected, even when it doesn't meet this date. Omit to select all branches (default). #583")
}

func buildMigrateConfig(cmd *cobra.Command, args []string) (migrate.MigrateConfig, error) {
	var cfg migrate.MigrateConfig

	// Load config file if specified. Supports flat, command-sectioned, and
	// side-sectioned shapes (issue #176).
	configFile, _ := cmd.Flags().GetString("config")
	if configFile != "" {
		loaded, err := migrate.LoadMigrateConfigFile(configFile)
		if err != nil {
			return cfg, err
		}
		cfg = loaded
	}

	// Flags override config file. Apply the deprecated --url/--token
	// aliases first so the primary --target_url/--target_token wins when
	// both are passed (#406).
	overrideString(cmd, "token", &cfg.Token)
	overrideString(cmd, "url", &cfg.URL)
	overrideString(cmd, flagTargetToken, &cfg.Token)
	overrideString(cmd, flagTargetURL, &cfg.URL)
	overrideString(cmd, "enterprise_key", &cfg.EnterpriseKey)
	overrideString(cmd, "edition", &cfg.Edition)
	overrideString(cmd, "run_id", &cfg.RunID)
	overrideString(cmd, "export_directory", &cfg.ExportDirectory)
	overrideString(cmd, "target_task", &cfg.TargetTask)
	overrideString(cmd, "default_organization", &cfg.DefaultOrganization)
	overrideString(cmd, "project_key_pattern", &cfg.ProjectKeyPattern)
	overrideInt(cmd, "concurrency", &cfg.Concurrency)
	overrideInt(cmd, flagAPIMaxRatePerMin, &cfg.APIMaxRatePerMin)
	overrideInt(cmd, "project_data_build_concurrency", &cfg.BuildConcurrency)
	overrideInt(cmd, "timeout", &cfg.Timeout)
	overrideInt(cmd, flagMaxIssueComments, &cfg.MaxIssueComments)
	overrideInt(cmd, flagMaxNumberOfBranches, &cfg.MaxNumberOfBranches)
	if cmd.Flags().Changed("skip_profiles") {
		cfg.SkipProfilesSet = true
	}
	if cfg.SkipProfilesSet {
		slog.Warn("skip_profiles is deprecated and ignored, whatever its value (quality profiles are now always created, sequentially); please remove it from the config file / command line (#399)")
	}
	// --skip_issue_sync explicitly turns off the trailing sync. The
	// flag always wins over the config-file skip_issue_sync field.
	// One-way: --skip_issue_sync=false on the CLI does NOT undo a
	// config-file skip_issue_sync: true.
	applyOneWayBoolFlag(cmd, flagSkipIssueSync, &cfg.SkipIssueSync)
	// --skip_project_data_migration is the wider opt-out: it covers
	// importProjectData AND the trailing sync pair. Same one-way
	// override semantics. #303.
	applyOneWayBoolFlag(cmd, flagSkipProjectDataMigration, &cfg.SkipProjectDataMigration)
	if cmd.Flags().Changed("debug") {
		cfg.Debug, _ = cmd.Flags().GetBool("debug")
	}
	if cmd.Flags().Changed("exclude_branches") {
		cfg.ExcludeBranches, _ = cmd.Flags().GetStringSlice("exclude_branches")
	}
	overrideString(cmd, flagBranchRegexp, &cfg.BranchRegexp)
	overrideString(cmd, flagGroupNameRegexp, &cfg.GroupNameRegexp)
	if cfg.GroupNameRegexp != "" {
		if _, err := extract.CompileProjectKeyPattern(cfg.GroupNameRegexp); err != nil {
			return cfg, fmt.Errorf("invalid group name regexp pattern %q: %w", cfg.GroupNameRegexp, err)
		}
	}
	// #582 — reject an invalid --branch_regexp pattern up front, mirroring
	// applyMigrateProjectKeyFlag above and the equivalent checks already
	// present in extract's RunE and transfer's validateTransferConfig.
	// Without this, migrate was the only one of the three commands that
	// deferred the check to RunMigrate's own defensive compile — same
	// fail-fast outcome, but only by accident, and RunMigrate's comment
	// claiming this cmd-side validation already existed was not true.
	if cfg.BranchRegexp != "" {
		if _, err := extract.CompileProjectKeyPattern(cfg.BranchRegexp); err != nil {
			return cfg, fmt.Errorf("invalid branch regexp pattern %q: %w", cfg.BranchRegexp, err)
		}
	}
	// #666 — portfolio slice. A flag overrides the config file for the same
	// option; when the CLI sets one of the mutually exclusive pair, the
	// other (possibly from the config file) is cleared so a key flag over a
	// config-file name regexp (or vice versa) is not a false conflict.
	if cmd.Flags().Changed(flagPortfolioKeyRegexp) {
		cfg.PortfolioNameRegexp = ""
	}
	if cmd.Flags().Changed(flagPortfolioNameRegexp) {
		cfg.PortfolioKeyRegexp = ""
	}
	overrideString(cmd, flagPortfolioKeyRegexp, &cfg.PortfolioKeyRegexp)
	overrideString(cmd, flagPortfolioNameRegexp, &cfg.PortfolioNameRegexp)
	if _, err := common.NewPortfolioFilter(cfg.PortfolioKeyRegexp, cfg.PortfolioNameRegexp); err != nil {
		return cfg, err
	}
	resolvePermissionTemplateFlagsInto(cmd, &cfg.PermissionTemplateRegexp)
	// #665 — reject an invalid permission template pattern up front.
	if cfg.PermissionTemplateRegexp != "" {
		if _, err := extract.CompileProjectKeyPattern(cfg.PermissionTemplateRegexp); err != nil {
			return cfg, fmt.Errorf("invalid permission template regexp pattern %q: %w", cfg.PermissionTemplateRegexp, err)
		}
	}
	applyFlagBool(cmd, flagFastSync, &cfg.FastSync)
	// --migrate_history is one-way, same as extract and transfer:
	// --migrate_history=false does NOT undo a config file that opted in.
	// #554, #607.
	applyOneWayBoolFlag(cmd, flagMigrateHistory, &cfg.MigrateHistory)
	// One-way as well (#655).
	applyOneWayBoolFlag(cmd, flagUseSLBForReferenceBranchNewCode, &cfg.UseSLBForReferenceBranchNewCode)
	applyFlagInt(cmd, flagMaxIssueComments, &cfg.MaxIssueComments)
	applyFlagInt(cmd, flagMaxNumberOfBranches, &cfg.MaxNumberOfBranches)

	if err := applyObjectsFlag(cmd, &cfg.Objects); err != nil {
		return cfg, err
	}
	warnIfLicenseProfilesSelected(cfg.Objects)
	// #739 — --force needs an explicit --objects selection (CLI or config
	// file "objects"). It is CLI-only: forcing must be asked for per run.
	applyFlagBool(cmd, flagForce, &cfg.Force)
	unforced, err := migrate.ValidateForce(cfg.Force, cfg.Objects)
	if err != nil {
		return cfg, err
	}
	if len(unforced) > 0 {
		slog.Warn("--force has no effect yet on some selected --objects categories; they migrate as without --force",
			"objects", strings.Join(unforced, ","), "supported", strings.Join(migrate.ForceSupportedObjects, ","))
	}
	if err := applyMigrateProjectKeyFlag(cmd, &cfg); err != nil {
		return cfg, err
	}
	// #571 — reject an out-of-range cap up front rather than silently
	// clamping it deep inside the issue/hotspot sync.
	if err := migrate.ValidateMaxIssueComments(cfg.MaxIssueComments); err != nil {
		return cfg, fmt.Errorf("--%s: %w", flagMaxIssueComments, err)
	}
	if err := migrate.ValidateMaxNumberOfBranches(cfg.MaxNumberOfBranches); err != nil {
		return cfg, fmt.Errorf("--%s: %w", flagMaxNumberOfBranches, err)
	}
	overrideString(cmd, flagBranchAnalyzedAfter, &cfg.BranchAnalyzedAfter)
	if err := validateBranchAnalyzedAfter(cfg.BranchAnalyzedAfter); err != nil {
		return cfg, fmt.Errorf("--%s: %w", flagBranchAnalyzedAfter, err)
	}

	// Default the export directory when neither config nor flag supplied
	// one (issue #247).
	if cfg.ExportDirectory == "" {
		cfg.ExportDirectory = DefaultExportDirectory
	}

	// Project-data migration is on by default; the only opt-out is
	// SkipProjectDataMigration. Derive the internal IncludeProjectData
	// field so the planner's existing project-data gate keeps working
	// without forcing every caller to set both fields.
	cfg.IncludeProjectData = !cfg.SkipProjectDataMigration

	return cfg, nil
}

// applyMigrateProjectKeyFlag validates and applies --project_key_regexp
// (or the deprecated --project_key) for migrate: unlike extract, migrate
// never calls the source API to resolve it — createProjects filters the
// records it already read locally from generateProjectMappings — so
// this only validates the pattern compiles (aborting before any API
// call) and passes it straight through as cfg.ProjectKeyFilter. Only
// takes effect when the "projects" category is selected (or objects is
// unset); otherwise the pattern is harmless but unused, matching the
// issue's checklist for --objects+--project_key (#536, mirrors #529's
// transfer-side flag — not to be confused with --project_key_pattern,
// the target-key rendering template). #592 added the project_key_regexp
// rename/precedence.
func applyMigrateProjectKeyFlag(cmd *cobra.Command, cfg *migrate.MigrateConfig) error {
	raw := resolveProjectKeyFlags(cmd)
	if raw == "" {
		return nil
	}
	if _, err := extract.CompileProjectKeyPattern(raw); err != nil {
		return fmt.Errorf("invalid --%s/--%s pattern %q: %w", flagProjectKeyRegexp, flagProjectKey, raw, err)
	}
	if cfg.Objects == nil || cfg.Objects[common.ObjectProjects] {
		cfg.ProjectKeyFilter = raw
	}
	return nil
}
