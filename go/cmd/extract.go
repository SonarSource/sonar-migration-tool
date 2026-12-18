// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
	"github.com/spf13/cobra"
)

var extractCmd = &cobra.Command{
	Use:   "extract",
	Short: "Extract data from a SonarQube Server instance and build the mapping CSVs",
	Long: `Extracts data from a SonarQube Server instance and stores it in the export directory as new line delimited json files.

It then groups the projects into organizations and maps groups, permission
templates, quality profiles, quality gates, and portfolios to them, which
the structure and mappings commands used to do (issue #503). Edit
organizations.csv, then run migrate. Every extract in the export directory
is included, so extracting a second server updates the CSVs for both. An
existing organizations.csv or projects.csv is first saved as
<name>.csv.bak-<timestamp>.`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := buildExtractConfig(cmd, args)
		if err != nil {
			return err
		}
		extract.RestoreResumeScope(&cfg)
		if cfg.URL == "" || cfg.Token == "" {
			return fmt.Errorf("URL and TOKEN are required (--source_url/--source_token flags or in config file)")
		}
		warnIfInsecure(cfg.Insecure)
		// #503 — resolved before any network call, so a config file that
		// names its target org in an unreadable way fails fast.
		orgKey, err := resolveStructureOrgKey(cmd)
		if err != nil {
			return err
		}
		// #582 — reject an invalid --branch_regexp pattern up front, before
		// any network call, rather than failing deep inside RunExtract (which
		// still compiles it defensively for callers that skip this RunE,
		// e.g. the GUI wizard).
		if cfg.BranchRegexp != "" {
			if _, err := extract.CompileProjectKeyPattern(cfg.BranchRegexp); err != nil {
				return fmt.Errorf("invalid branch regexp pattern %q: %w", cfg.BranchRegexp, err)
			}
		}
		// #666 — reject a conflicting or invalid portfolio regexp pair up
		// front too (RunExtract re-validates for callers that skip this).
		if _, err := common.NewPortfolioFilter(cfg.PortfolioKeyRegexp, cfg.PortfolioNameRegexp); err != nil {
			return err
		}
		// #669 — same up-front validation for --group_name_regexp.
		if cfg.GroupNameRegexp != "" {
			if _, err := extract.CompileProjectKeyPattern(cfg.GroupNameRegexp); err != nil {
				return fmt.Errorf("invalid group name regexp pattern %q: %w", cfg.GroupNameRegexp, err)
			}
		}
		// #665 — reject an invalid permission template pattern up front too.
		if cfg.PermissionTemplateRegexp != "" {
			if _, err := extract.CompileProjectKeyPattern(cfg.PermissionTemplateRegexp); err != nil {
				return fmt.Errorf("invalid permission template regexp pattern %q: %w", cfg.PermissionTemplateRegexp, err)
			}
		}
		// #536, #592, #688: resolve --project_key_regexp (or the deprecated
		// --project_key, or either one's config-file equivalent) into concrete
		// ProjectKeys now that URL/Token are known to be set. The DevOps
		// platform project tasks run for every --objects selection, so this
		// slice always applies.
		if err := resolveExtractProjectKeys(cmd.Context(), &cfg); err != nil {
			return err
		}
		skipped, err := extract.RunExtract(cmd.Context(), cfg)
		if err != nil {
			return err
		}
		if len(skipped) > 0 {
			fmt.Fprintf(os.Stderr, "\n%d project(s) skipped (insufficient privileges):\n", len(skipped))
			for _, key := range skipped {
				fmt.Fprintf(os.Stderr, "  - %s\n", key)
			}
		}
		if err := runExtractStructure(cfg.ExportDirectory, orgKey, time.Now()); err != nil {
			return err
		}
		printExportDirNotice(cfg.ExportDirectory)
		return nil
	},
}

func resolveExtractProjectKeys(ctx context.Context, cfg *extract.ExtractConfig) error {
	if cfg.ProjectKey == "" {
		return nil
	}
	keys, err := extract.ResolveProjectKeys(ctx, *cfg, cfg.ProjectKey)
	if err != nil {
		return err
	}
	cfg.ProjectKeys = keys
	return nil
}

func init() {
	f := extractCmd.Flags()
	f.String("config", "", "Path to JSON configuration file")
	f.String(flagSourceURL, "", "URL of the SonarQube Server")
	f.String(flagSourceToken, "", "Authentication token for the SonarQube Server")
	// Deprecated aliases (#406): kept so existing scripts keep working.
	// MarkDeprecated hides the flag from --help and prints a warning when used.
	f.String("url", "", "")
	f.String("token", "", "")
	_ = f.MarkDeprecated("url", "use --source_url instead")
	_ = f.MarkDeprecated("token", "use --source_token instead")
	f.String("pem_file_path", "", "Path to client certificate pem file")
	f.String("key_file_path", "", "Path to client certificate key file")
	f.String("cert_password", "", "Password for client certificate")
	f.Bool(flagInsecure, false, insecureFlagHelp)
	f.String("export_directory", DefaultExportDirectory, "Root directory to output the export")
	f.String("extract_type", "", "Type of extract to run")
	f.Int("concurrency", 0, "Maximum number of concurrent requests")
	f.Int("timeout", 0, "HTTP request timeout in seconds (default: 60). A paginated request waits up to twice this.")
	f.String("extract_id", "", "ID of an extract to resume in case of failures")
	f.String("target_task", "", "Target task to complete; all dependent tasks will be included")
	f.Bool(flagSkipProjectDataMigration, false, "Skip extracting project data (issues, hotspots, source code, SCM blame) and the per-project issue-count queries. Defaults to false — project data is extracted by default. #303, #365.")
	f.Bool(flagSkipIssueSync, false, "Skip extracting per-issue and per-hotspot sync metadata (comments, changelog, hotspot detail) and the per-project issue-count queries. Pair with migrate-side --skip_issue_sync. Defaults to false. #398, #365.")
	f.Bool(flagMigrateHistory, false, "PoC: also extract a bounded set of historical analysis snapshots (date + project-level measures) per project+branch, for --migrate_history on the migrate/transfer side (#554). Defaults to false — no extra API calls unless set.")
	f.Int(flagHistoryMaxPoints, 0, "Max historical snapshots selected per project+branch when --migrate_history is set (default: no cap, every analysis is a candidate). Pass a positive number to bound it.")
	f.Int(flagHistoryMinIntervalDays, extract.HistoryUnset, "Minimum spacing, in days, enforced between two selected historical snapshots of the same project+branch when --migrate_history is set (default 0 — no spacing rule, every analysis in the source history becomes a candidate).")
	f.String("objects", "", "Comma-separated list of object categories to extract: "+strings.Join(common.AllObjects, ", ")+" (aliases: qp, qg, pt, lp). Omit to extract everything (default).")
	registerProjectKeyFlags(f, "Regexp pattern of project keys to extract. A plain key matches only itself. Applies even when --objects leaves out projects, because the DevOps-binding projects are always extracted for organizations.csv. #592, #688.")
	f.String(flagGroupNameRegexp, "", "Regexp pattern of user group names to extract, to extract groups in slices on instances with a large number of them. Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"team-a-.+\" matches every group named team-a-*, not just a name containing that substring. Empty means every group is extracted (default). #669.")
	f.String(flagBranchRegexp, "", "Regexp pattern of branch names to extract, applied to each project's own branches (also filters the getBranches task's own written records, so downstream migrate runs only see what matched here). Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"(main|master)\" matches only branches literally named main or master. The project's main branch is always extracted regardless of match. Empty means every branch is extracted (default). #582.")
	registerPortfolioFlags(extractCmd, "extract")
	registerPermissionTemplateFlags(f, "Regexp pattern of permission template names to extract (only applies when the permission_templates category is selected), to extract templates in slices. Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"Team-A.*\" matches every template whose name starts with Team-A. Empty means every template is extracted (default). #665.")
	f.Int(flagMaxNumberOfBranches, 0, fmt.Sprintf(maxNumberOfBranchesUsage, common.DefaultMaxNumberOfBranches)+" Use the same value as migrate's.")
	f.StringSlice(flagExcludeBranches, nil, "Glob patterns for non-main branches to skip during extract (e.g. feature/*,bugfix/*). Use the same patterns as migrate's --exclude_branches: extract applies migrate's per-project branch cap (max_number_of_branches), and the cap has to see the same branches migrate does. Branches are still listed by getBranches; only their per-branch data (issues, hotspots, source, SCM, versions, history) is skipped.")
	f.String(flagBranchAnalyzedAfter, "", "Only select branches analyzed on or after this date (YYYY-MM-DD) during extract. The project's main branch is always selected, even when it doesn't meet this date. Omit to select all branches (default). #583")
}

// overridePortfolioRegexps applies --portfolio_key_regexp / --portfolio_name_regexp
// over the config-file values. The two are mutually exclusive, so when the CLI
// sets only one of them it replaces the pair: the other (config-file) value is
// cleared rather than left to falsely conflict. Passing both flags is left
// as-is for the conflict check to reject. #666.
func overridePortfolioRegexps(cmd *cobra.Command, key, name *string) {
	keyChanged := cmd.Flags().Changed(flagPortfolioKeyRegexp)
	nameChanged := cmd.Flags().Changed(flagPortfolioNameRegexp)
	if keyChanged && !nameChanged {
		*name = ""
	}
	if nameChanged && !keyChanged {
		*key = ""
	}
	overrideString(cmd, flagPortfolioKeyRegexp, key)
	overrideString(cmd, flagPortfolioNameRegexp, name)
}

func buildExtractConfig(cmd *cobra.Command, args []string) (extract.ExtractConfig, error) {
	var cfg extract.ExtractConfig
	// #554 — "caller said nothing" for the history spacing, so that an
	// explicit 0 ("no spacing rule") is distinguishable from an unset value
	// and survives applyDefaults. LoadExtractConfigFile sets the same
	// sentinel, so this only matters on the no-config-file path.
	cfg.HistoryMinIntervalDays = extract.HistoryUnset

	// Load config file if specified. Supports flat, command-sectioned,
	// and side-sectioned shapes — issue #158.
	configFile, _ := cmd.Flags().GetString("config")
	if configFile != "" {
		loaded, err := extract.LoadExtractConfigFile(configFile)
		if err != nil {
			return cfg, err
		}
		cfg = loaded
	}

	// Flags override config file. Apply the deprecated --url/--token
	// aliases first so the primary --source_url/--source_token wins when
	// both are passed (#406).
	overrideString(cmd, "url", &cfg.URL)
	overrideString(cmd, "token", &cfg.Token)
	overrideString(cmd, flagSourceURL, &cfg.URL)
	overrideString(cmd, flagSourceToken, &cfg.Token)
	overrideString(cmd, "pem_file_path", &cfg.PEMFilePath)
	overrideString(cmd, "key_file_path", &cfg.KeyFilePath)
	overrideString(cmd, "cert_password", &cfg.CertPassword)
	// #586 — a plain two-way override, unlike the one-way skip_* flags:
	// --insecure is a connection setting, so an explicit --insecure=false
	// must be able to switch off a config-file "insecure": true.
	applyFlagBool(cmd, flagInsecure, &cfg.Insecure)
	overrideString(cmd, "export_directory", &cfg.ExportDirectory)
	overrideString(cmd, "extract_type", &cfg.ExtractType)
	overrideString(cmd, "extract_id", &cfg.ExtractID)
	overrideString(cmd, "target_task", &cfg.TargetTask)
	overrideInt(cmd, "concurrency", &cfg.Concurrency)
	overrideInt(cmd, "timeout", &cfg.Timeout)
	// Project data is extracted by default. The only opt-out is
	// SkipProjectDataMigration (CLI --skip_project_data_migration or
	// config "skip_project_data_migration": true). CLI flag wins over
	// config; one-way (passing the flag forces opt-out).
	applyOneWayBoolFlag(cmd, flagSkipProjectDataMigration, &cfg.SkipProjectDataMigration)
	// --skip_issue_sync is one-way: passing the flag forces opt-out,
	// CLI false does NOT undo a config-file skip_issue_sync: true. #398.
	applyOneWayBoolFlag(cmd, flagSkipIssueSync, &cfg.SkipIssueSync)
	// --migrate_history is one-way, same semantics as --skip_issue_sync. #554.
	applyOneWayBoolFlag(cmd, flagMigrateHistory, &cfg.MigrateHistory)
	overrideInt(cmd, flagHistoryMaxPoints, &cfg.HistoryMaxPoints)
	overrideInt(cmd, flagHistoryMinIntervalDays, &cfg.HistoryMinIntervalDays)
	cfg.IncludeProjectData = !cfg.SkipProjectDataMigration
	// --debug is a persistent flag on rootCmd; pick it up here so the
	// SDK can install the HTTP request/response logger.
	if cmd.Flags().Changed("debug") {
		cfg.Debug, _ = cmd.Flags().GetBool("debug")
	}

	if err := applyObjectsFlag(cmd, &cfg.Objects); err != nil {
		return cfg, err
	}
	warnIfLicenseProfilesSelected(cfg.Objects)
	// --project_key_regexp (or the deprecated --project_key) is resolved
	// into cfg.ProjectKeys by the caller (RunE), once URL/Token are known
	// to be valid — see extractCmd.RunE. Just capture the pattern here,
	// same precedence as every other flag (CLI overrides config file).
	resolveProjectKeyFlagsInto(cmd, &cfg.ProjectKey)
	overrideString(cmd, flagBranchRegexp, &cfg.BranchRegexp)
	if cmd.Flags().Changed(flagExcludeBranches) {
		cfg.ExcludeBranches, _ = cmd.Flags().GetStringSlice(flagExcludeBranches)
	}
	overrideInt(cmd, flagMaxNumberOfBranches, &cfg.MaxNumberOfBranches)
	if err := common.ValidateMaxNumberOfBranches(cfg.MaxNumberOfBranches); err != nil {
		return cfg, fmt.Errorf("--%s: %w", flagMaxNumberOfBranches, err)
	}
	overridePortfolioRegexps(cmd, &cfg.PortfolioKeyRegexp, &cfg.PortfolioNameRegexp)
	overrideString(cmd, flagGroupNameRegexp, &cfg.GroupNameRegexp)
	resolvePermissionTemplateFlagsInto(cmd, &cfg.PermissionTemplateRegexp)
	overrideString(cmd, flagBranchAnalyzedAfter, &cfg.BranchAnalyzedAfter)
	if err := validateBranchAnalyzedAfter(cfg.BranchAnalyzedAfter); err != nil {
		return cfg, fmt.Errorf("--%s: %w", flagBranchAnalyzedAfter, err)
	}

	// Default the export directory when neither config nor flag supplied
	// one (issue #247).
	if cfg.ExportDirectory == "" {
		cfg.ExportDirectory = DefaultExportDirectory
	}

	return cfg, nil
}

func overrideString(cmd *cobra.Command, flag string, target *string) {
	if cmd.Flags().Changed(flag) {
		val, _ := cmd.Flags().GetString(flag)
		*target = val
	}
}

func overrideInt(cmd *cobra.Command, flag string, target *int) {
	if cmd.Flags().Changed(flag) {
		val, _ := cmd.Flags().GetInt(flag)
		*target = val
	}
}

// applyOneWayBoolFlag sets *target true when flag was passed with value
// true. Passing the flag with a false value, or not passing it at all,
// never turns an already-true *target back off — this backs one-way
// CLI opt-outs like --skip_project_data_migration/--skip_issue_sync,
// shared by cmd/extract.go and cmd/migrate.go.
func applyOneWayBoolFlag(cmd *cobra.Command, flag string, target *bool) {
	if cmd.Flags().Changed(flag) {
		v, _ := cmd.Flags().GetBool(flag)
		if v {
			*target = true
		}
	}
}

// applyObjectsFlag parses --objects into *objects when the flag was
// passed, overriding whatever the config file resolved (CLI wins).
// Shared by cmd/extract.go and cmd/migrate.go (#536).
func applyObjectsFlag(cmd *cobra.Command, objects *map[string]bool) error {
	if !cmd.Flags().Changed("objects") {
		return nil
	}
	raw, _ := cmd.Flags().GetString("objects")
	parsed, err := common.ParseObjects(common.SplitObjectsCSV(raw))
	if err != nil {
		return err
	}
	*objects = parsed
	return nil
}

// warnIfLicenseProfilesSelected logs a one-time warning when the
// resolved objects selection includes license_profiles — accepted as a
// valid --objects value but not yet implemented on either extract or
// migrate (#536).
func warnIfLicenseProfilesSelected(objects map[string]bool) {
	if objects != nil && objects[common.ObjectLicenseProfiles] {
		slog.Default().Warn("license_profiles migration is not yet supported; ignoring")
	}
}
