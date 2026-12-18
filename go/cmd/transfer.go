// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/report/summary"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
	"github.com/spf13/cobra"
)

const (
	// Display names used throughout the transfer command's help text and
	// error messages. Defining them once keeps user-facing wording in sync.
	sqServerName = "SonarQube Server"
	scCloudName  = "SonarQube Cloud"

	flagConfig      = "config"
	flagSourceURL   = "source_url"
	flagSourceToken = "source_token"
	// flagProjectKey / flagProjectKeyRegexp live in project_key_flags.go,
	// shared by every command that accepts this parameter (#592).
	flagTargetURL                = "target_url"
	flagTargetToken              = "target_token"
	flagEnterpriseKey            = "enterprise_key"
	flagDefaultOrg               = "default_organization"
	flagProjectKeyPattern        = "project_key_pattern"
	flagEdition                  = "edition"
	flagExportDir                = "export_dir"
	flagSkipIssueSync            = "skip_issue_sync"
	flagSkipProjectDataMigration = "skip_project_data_migration"
	flagFastSync                 = "fast_sync"
	flagConcurrency              = "concurrency"
	flagAPIMaxRatePerMin         = "api_max_rate_per_min"
	flagTimeout                  = "timeout"
	flagPEMFilePath              = "pem_file_path"
	flagKeyFilePath              = "key_file_path"
	flagCertPassword             = "cert_password"
	flagInsecure                 = "insecure"
	flagDebug                    = "debug"
	flagExcludeBranches          = "exclude_branches"
	// flagBranchRegexp — #582: regexp of branch names to extract/migrate.
	flagBranchRegexp         = "branch_regexp"
	flagUnsupportedLanguages = "unsupported_languages"
	flagMaxIssueComments     = "max_issue_comments"
	// flagMaxNumberOfBranches — #716: per-project cap on extracted and migrated branches.
	flagMaxNumberOfBranches = "max_number_of_branches"
	// #554 — PoC project-history migration flags.
	flagMigrateHistory = "migrate_history"
	// flagUseSLBForReferenceBranchNewCode — #655.
	flagUseSLBForReferenceBranchNewCode = "use_slb_for_reference_branch_new_code"
	flagHistoryMaxPoints                = "history_max_points"
	flagHistoryMinIntervalDays          = "history_min_interval_days"
	flagBranchAnalyzedAfter             = "branch_analyzed_after"

	// #573 — SonarQube Cloud API rate limiting. minAPIMaxRatePerMin /
	// maxAPIMaxRatePerMin bound --api_max_rate_per_min; out-of-range
	// values abort the command (validateAPIMaxRatePerMin) rather than
	// being clamped.
	minAPIMaxRatePerMin = 100
	maxAPIMaxRatePerMin = 1500
)

// insecureFlagHelp is shared by extract, transfer and sync-issues so the
// wording of this security-relevant flag stays identical on all three.
const insecureFlagHelp = "Skip TLS certificate verification when connecting to the source " + sqServerName +
	". Only for a trusted internal server whose certificate is self-signed or not signed by a trusted CA — " +
	"it leaves the connection open to man-in-the-middle interception. Defaults to false. " +
	"(maps to source.insecure) #586"

// insecureWarning is printed once per run when --insecure is in effect, so
// an operator who set it in a config file months ago still sees it.
const insecureWarning = "--" + flagInsecure + " is set: TLS certificate verification is disabled for the source " +
	sqServerName + " connection, which is vulnerable to man-in-the-middle interception"

// warnIfInsecure emits insecureWarning when insecure is set. Called from
// each command's run function rather than from the SDK option builder,
// which runs more than once per command (the version-detection client is
// built separately) and would repeat the line.
func warnIfInsecure(insecure bool) {
	if insecure {
		slog.Default().Warn(insecureWarning)
	}
}

// transferTargetTasks is the explicit set of project-scoped "leaf" migrate
// tasks the transfer command runs. Their transitive dependencies — creating
// the project, its quality gate and quality profiles, the groups its
// permissions reference, and granting the migration user access — are
// resolved automatically by the migrate planner, so only the leaves are
// listed here.
//
// Global entities the full `migrate` command would otherwise touch are
// intentionally omitted so a transfer only affects the specified project:
// portfolios, global settings/webhooks/new-code-period, permission
// templates, org-level and profile-level group permissions, default
// gate/profile selection, rule tag/description updates, and
// migration-group provisioning.
//
// The project's DevOps platform (ALM) binding IS included (issue #122):
// it is strictly project-scoped — it binds only the transferred project
// to its repository and never mutates the organization's own DevOps
// platform binding, which is read-only input here.
//
// Project data import plus issue and hotspot metadata sync are always
// included so every SonarQube issue (native and externally imported) and
// every Security Hotspot is carried over with its triage state. restoreProfiles
// and addGateConditions run before importProjectData (the planner orders them
// in an earlier phase) so the quality profiles and gate are fully configured
// before the scan report is replayed and issues are reproduced.
var transferTargetTasks = []string{
	// Project configuration (each is scoped to the migrated project).
	"setProjectProfiles", "setProjectGates", "setProjectGroupPermissions",
	"setProjectSettings", "setProjectTags", "setProjectLinks", "setProjectSourceLink",
	"setProjectWebhooks", "setNewCodePeriods",
	// Project DevOps platform binding (issue #122). Project-scoped: it
	// binds the transferred project to the repository of the DevOps
	// organization the target org is bound to.
	"setProjectBinding",
	// Quality profile rules + quality gate conditions.
	"restoreProfiles", "addGateConditions",
	// Local quality-profile rule analysis (no API calls); feeds the PDF
	// summary so profiles with rule-level caveats are reported accurately.
	"analyzeProfileRules",
	// Project data import + issue/hotspot metadata (status, resolution,
	// assignee, comments, tags) sync.
	"importProjectData", "syncIssueMetadata", "syncHotspotMetadata",
}

var transferCmd = &cobra.Command{
	Use:   "transfer",
	Short: "Transfer one or more projects from " + sqServerName + " to " + scCloudName,
	Long: `Transfer migrates one or more ` + sqServerName + ` projects to ` + scCloudName + ` in one command.

It chains extract → structure → mappings → migrate automatically, eliminating
the manual CSV-editing step. Credentials for both sides are required.

Transfer is project-scoped. --project_key_regexp (the deprecated --project_key
still works) is always compiled as a full-match regex, implicitly anchored
with ^ and $ (#529) — a plain key like "my-project" matches only itself,
while a pattern like "BANKING_.+" transfers every source project whose key
starts with "BANKING_" (not just one containing that
substring). Every matched project migrates together with the quality gate and
quality profiles it uses, its permissions and project settings, and its full
issue and Security Hotspot history — including externally imported issues —
with triage state preserved. Global entities such as portfolios, global
settings, permission templates, and default gate/profile selection are not
modified; use the migrate command for a full instance migration.

Issue and hotspot project data is always extracted and imported for transfer
unless --skip_project_data_migration is passed.

Example (flags, single project):
  sonar-migration-tool transfer \
    --source_url https://sonarqube.example.com \
    --source_token sqp_xxx \
    --project_key_regexp my-project \
    --target_token squ_xxx \
    --default_organization my-org

Example (flags, every project matching a pattern):
  sonar-migration-tool transfer \
    --source_url https://sonarqube.example.com \
    --source_token sqp_xxx \
    --project_key_regexp "BANKING_.+" \
    --target_token squ_xxx \
    --default_organization my-org

Example (config file):
  sonar-migration-tool transfer -c config.json

config.json uses the common unified shape (same loader as extract /
migrate), so every shared setting carries over — including
concurrency, timeout, export_directory, pem_file_path, key_file_path,
and cert_password:
  {
    "export_directory": "./migration-files",
    "concurrency": 10,
    "timeout": 60,
    "project_key_regexp": "my-project",
    "source": {
      "url": "https://sonarqube.example.com",
      "token": "sqp_xxx",
      "pem_file_path": "...", "key_file_path": "...", "cert_password": "..."
    },
    "target": {
      "url": "https://sonarcloud.io/",
      "token": "squ_xxx",
      "default_organization": "my-org",
      "enterprise_key": "my-org"
    }
  }

The target.url defaults to https://sonarcloud.io/ when omitted.

The target.enterprise_key is required for portfolio migration; for
projects/gates/profiles it can be omitted and defaults to the
default_organization value.

CLI flags always take precedence over values from the config file.`,
	RunE: runTransfer,
}

func init() {
	f := transferCmd.Flags()
	f.StringP(flagConfig, "c", "", "Path to JSON configuration file (common shape with source / target sections)")
	f.String(flagSourceURL, "", sqServerName+" URL (maps to source.url)")
	f.String(flagSourceToken, "", sqServerName+" token (maps to source.token)")
	registerProjectKeyFlags(f, "Regexp pattern of the project key to transfer (required; transfer is project-scoped — also accepts top-level project_key_regexp in the config file). Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"BANKING_.+\" matches every key starting with BANKING_, not just a key containing that substring. #529, #592.")
	f.String(flagTargetURL, "", scCloudName+" URL (maps to target.url, default: https://sonarcloud.io/)")
	f.String(flagTargetToken, "", scCloudName+" token (maps to target.token)")
	f.String(flagDefaultOrg, "", scCloudName+" organization key (maps to target.default_organization)")
	f.String(flagProjectKeyPattern, "", "Template for target project keys, built from <ORIGINAL_PROJECT_KEY> and <ORGANIZATION_KEY> (maps to target.project_key_pattern; default: <ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>)")
	f.String(flagEnterpriseKey, "", scCloudName+" enterprise key (maps to target.enterprise_key, defaults to --"+flagDefaultOrg+")")
	f.String(flagEdition, "", scCloudName+" license edition (maps to target.edition; defaults to enterprise)")
	f.String(flagExportDir, "./migration-files/", "Working directory for intermediate files (maps to export_directory)")
	f.Bool(flagSkipIssueSync, false, "Skip the final per-issue and per-hotspot metadata sync (#299). Same semantics as the skip_issue_sync config-file field — defaults to false (sync happens); pass the flag to skip.")
	f.Bool(flagSkipProjectDataMigration, false, "Skip the entire project-data migration: importProjectData and the trailing per-issue/per-hotspot sync (#303). Defaults to false (data is migrated); pass the flag to skip.")
	f.Bool(flagFastSync, false, "Sync only the hotspots that are not in TO_REVIEW state. Defaults to false, which also syncs TO_REVIEW hotspots that carry a user comment (SonarQube's own technical comments do not count). A TO_REVIEW hotspot that is not selected is not visited at all: no lookup on the target, no tag, no back-link. #527, #699.")
	f.Int(flagConcurrency, 0, "Max concurrent requests, applied to both source and target (default: 25). Deprecated for the "+scCloudName+" target (#573): "+
		"only seeds the target side's starting value now — it is always dynamically re-evaluated every 30s from observed API latency. "+
		"Use --"+flagAPIMaxRatePerMin+" instead to control the target rate. "+
		"Use source.concurrency / target.concurrency in the config file to set them independently.")
	f.Int(flagAPIMaxRatePerMin, 0, fmt.Sprintf(
		"Max sustained %s API calls/min for the target side, as a sliding window (default: 1500, valid range [%d,%d]). "+
			"Concurrency on the target side is dynamically adjusted to approach this rate without exceeding it (#573).",
		scCloudName, minAPIMaxRatePerMin, maxAPIMaxRatePerMin))
	f.Int(flagTimeout, 0, "HTTP request timeout in seconds, applied to both source and target (default: 60). Paginated reads from SonarQube Server (the extract step), and the migrate step's project lookup and profile comparison, wait up to twice this. Use source.timeout / target.timeout in the config file to set them independently.")
	f.String(flagPEMFilePath, "", "Path to client mTLS PEM file for the source server (maps to source.pem_file_path)")
	f.String(flagKeyFilePath, "", "Path to client mTLS key file for the source server (maps to source.key_file_path)")
	f.String(flagCertPassword, "", "Password for the source server mTLS client certificate (maps to source.cert_password)")
	f.Bool(flagInsecure, false, insecureFlagHelp)
	// --debug is inherited from the persistent root flag; see cmd/root.go.
	f.StringSlice(flagExcludeBranches, nil, "Glob patterns for non-main branches to skip during project data import (e.g. feature/*,bugfix/*)")
	f.String(flagBranchRegexp, "", "Regexp of branch names to extract and migrate (maps to source.branch_regexp / target.branch_regexp, or the top-level branch_regexp). Always compiled as a full-match regex implicitly anchored with ^ and $, e.g. \"(main|master)\" matches only branches literally named main or master. The project's main branch is always included regardless of match. Applied to both the extract and migrate phases. #582.")
	f.String(flagUnsupportedLanguages, "", "How to handle files whose language has no quality profile on the target — typically a language from a 3rd-party "+sqServerName+" plugin (#474). "+
		"\"exclude\" (default) drops those files from the analysis report so the rest of the project still migrates; "+
		"\"skip\" does not migrate the project's issues/branches at all; "+
		"\"warn\" submits the report unchanged and lets "+scCloudName+" reject it. (maps to unsupported_languages)")
	f.Bool(flagMigrateHistory, false, "PoC: also migrate a bounded set of historical analysis snapshots (date + project-level measures) per migrated branch (every branch, not just main — #625), backdated on "+scCloudName+" (#554). Defaults to false — no change to existing single-snapshot behavior unless set. (maps to migrate_history)")
	f.Bool(flagUseSLBForReferenceBranchNewCode, false, useSLBFlagUsage+" (maps to use_slb_for_reference_branch_new_code)")
	f.Int(flagHistoryMaxPoints, 0, "Max historical snapshots migrated per branch (not per project — each migrated branch gets its own cap) when --"+flagMigrateHistory+" is set (default: no cap, every analysis is a candidate). Pass a positive number to bound it. (maps to history_max_points)")
	f.Int(flagHistoryMinIntervalDays, extract.HistoryUnset, "Minimum spacing, in days, enforced between two migrated historical snapshots of the same branch when --"+flagMigrateHistory+" is set (default 0 — no spacing rule, every analysis in the source history becomes a candidate). (maps to history_min_interval_days)")
	f.Int(flagMaxNumberOfBranches, 0, fmt.Sprintf(maxNumberOfBranchesUsage, common.DefaultMaxNumberOfBranches))
	f.Int(flagMaxIssueComments, 0, fmt.Sprintf("Max most-recent source comments replayed onto each migrated issue/hotspot (default %d, max %d) — reduces "+scCloudName+" API pressure on long comment threads (#571). (maps to max_issue_comments)", migrate.DefaultMaxIssueComments, migrate.MaxAllowedIssueComments))
	f.String(flagBranchAnalyzedAfter, "", "Only select branches analyzed on or after this date (YYYY-MM-DD), applied to both source (extract) and target (migrate) phases at once (maps to both source.branch_analyzed_after and target.branch_analyzed_after; use the config file to set them independently). The project's main branch is always selected, even when it doesn't meet this date. #583")
}

// transferConfig holds the resolved configuration after merging file and flag values.
type transferConfig struct {
	sourceURL           string
	sourceToken         string
	projectKey          string
	targetURL           string
	targetToken         string
	defaultOrganization string
	projectKeyPattern   string
	enterpriseKey       string
	edition             string
	exportDir           string
	sourceConcurrency   int
	targetConcurrency   int
	// targetAPIMaxRatePerMin — see MigrateConfig.APIMaxRatePerMin (#573).
	// Only the target side is Cloud-facing; the source (extract) side has
	// no equivalent.
	targetAPIMaxRatePerMin   int
	sourceTimeout            int
	targetTimeout            int
	pemFilePath              string
	keyFilePath              string
	certPassword             string
	insecure                 bool
	skipIssueSync            bool
	skipProjectDataMigration bool
	debug                    bool
	excludeBranches          []string
	// sourceBranchRegexp / targetBranchRegexp — #582. A single --branch_regexp
	// CLI flag sets both at once (transfer runs extract then migrate for one
	// project in a single invocation), but the config file can still set
	// source.branch_regexp / target.branch_regexp independently, mirroring
	// how extract and migrate resolve the field on their own.
	sourceBranchRegexp   string
	targetBranchRegexp   string
	unsupportedLanguages string
	fastSync             bool
	maxIssueComments     int
	maxNumberOfBranches  int
	// #554 — PoC project-history migration.
	migrateHistory bool
	// useSLBForReferenceBranchNewCode — #655.
	useSLBForReferenceBranchNewCode bool
	historyMaxPoints                int
	historyMinIntervalDays          int
	// #583 — independently resolved per phase; deliberately not merged or
	// OR'd across sides like migrateHistory (see loadTransferFileDefaults).
	branchAnalyzedAfterSource string
	branchAnalyzedAfterTarget string
}

func applyFlagString(cmd *cobra.Command, name string, target *string) {
	if cmd.Flags().Changed(name) {
		*target, _ = cmd.Flags().GetString(name)
	}
}

func applyFlagInt(cmd *cobra.Command, name string, target *int) {
	if cmd.Flags().Changed(name) {
		*target, _ = cmd.Flags().GetInt(name)
	}
}

// applyFlagIntBothSides sets both source and target to the CLI flag's value
// when it was passed — used by transfer/sync-issues for --concurrency and
// --timeout, which apply to both sides at once since each command talks to
// source and target in one invocation (#528). The config file remains the
// only way to give the two sides different values.
func applyFlagIntBothSides(cmd *cobra.Command, name string, source, target *int) {
	if cmd.Flags().Changed(name) {
		v, _ := cmd.Flags().GetInt(name)
		*source, *target = v, v
	}
}

// applyFlagStringBothSides sets both source and target to the CLI flag's
// value when it was passed — the string-flag counterpart of
// applyFlagIntBothSides. Used for --branch_regexp (#582) and
// --branch_analyzed_after (#583), both of which transfer applies to the
// extract and migrate phases of its single invocation at once. The config
// file's source/target sections remain the only way to give the two
// phases different values, exactly like --concurrency / --timeout.
func applyFlagStringBothSides(cmd *cobra.Command, name string, source, target *string) {
	if cmd.Flags().Changed(name) {
		v, _ := cmd.Flags().GetString(name)
		*source, *target = v, v
	}
}

// fallbackToOtherSide sets *a to *b when *a is zero, and *b to *a when *b is
// zero — used by transfer/sync-issues after resolving concurrency/timeout
// from the config file so that a value set on only one side (e.g. only
// target.concurrency, no source.concurrency and no top-level default) still
// reaches both sides instead of falling through to the hardcoded package
// default on the unset side (#528). Has no effect once both are already
// non-zero, so two genuinely different explicit values are left alone.
func fallbackToOtherSide(a, b *int) {
	if *a == 0 {
		*a = *b
	}
	if *b == 0 {
		*b = *a
	}
}

// resolveSourceTargetRates resolves concurrency and timeout for both
// source and target from their independently-loaded configs (each
// already applies its own "nested block overrides top-level default"
// rule), then applies the single-side fallback so a value set on only
// one side still reaches both instead of the unset side falling
// through to the hardcoded package default. Shared by transfer and
// sync-issues, which both talk to source and target in one invocation
// (#528).
func resolveSourceTargetRates(extractCfg extract.ExtractConfig, migrateCfg migrate.MigrateConfig) (sourceConcurrency, targetConcurrency, sourceTimeout, targetTimeout int) {
	sourceConcurrency, targetConcurrency = extractCfg.Concurrency, migrateCfg.Concurrency
	fallbackToOtherSide(&sourceConcurrency, &targetConcurrency)
	sourceTimeout, targetTimeout = extractCfg.Timeout, migrateCfg.Timeout
	fallbackToOtherSide(&sourceTimeout, &targetTimeout)
	return
}

func applyFlagBool(cmd *cobra.Command, name string, target *bool) {
	if cmd.Flags().Changed(name) {
		*target, _ = cmd.Flags().GetBool(name)
	}
}

// useSLBFlagUsage is the shared help text of --use_slb_for_reference_branch_new_code (#655).
const useSLBFlagUsage = "Migrate SonarQube Server branches whose new code is based on a reference branch as short-lived branches on " + scCloudName +
	", which has no reference-branch new code definition. The project's long-lived branch pattern is temporarily adjusted while those branches are migrated, then restored. Defaults to false."

// validateAPIMaxRatePerMin enforces #573's [minAPIMaxRatePerMin,
// maxAPIMaxRatePerMin] bound on --api_max_rate_per_min. 0 means "unset" —
// migrate.MigrateConfig.applyDefaults (and its ResetConfig/SyncIssuesConfig
// counterparts) fill in 1500 — and is not an error. An out-of-range value
// aborts the command outright, matching the issue's "trigger a warning and
// abort" requirement, rather than silently clamping to the nearest bound.
func validateAPIMaxRatePerMin(v int) error {
	if v == 0 {
		return nil
	}
	if v < minAPIMaxRatePerMin || v > maxAPIMaxRatePerMin {
		return fmt.Errorf("--%s must be between %d and %d (got %d)", flagAPIMaxRatePerMin, minAPIMaxRatePerMin, maxAPIMaxRatePerMin, v)
	}
	return nil
}

// warnIfConcurrencyDeprecated logs once when a concurrency value is in
// effect for a SonarQube Cloud target (#573: migrate, transfer,
// sync-issues, reset all target Cloud) — whether it came from --concurrency
// on the CLI or from a config file's "concurrency" field. A set value no
// longer pins concurrency: it only seeds the ConcurrencyLimiter's starting
// point, which is dynamically re-evaluated every 30s from the moment the
// run starts regardless (newConcurrencyLimiter is always dynamic). This
// still warns because --api_max_rate_per_min, not --concurrency, is now
// the supported way to influence the target throughput.
//
// concurrency is the resolved value (config file merged with any CLI
// override) BEFORE applyDefaults fills in the 25 default, so 0 here means
// "genuinely unset by the caller."
func warnIfConcurrencyDeprecated(concurrency int) {
	if concurrency > 0 {
		slog.Default().Warn("a concurrency value (--" + flagConcurrency + " or the config file's \"concurrency\" field) is deprecated for SonarQube Cloud targets; use --" + flagAPIMaxRatePerMin +
			" instead to control the target API rate. The value is now only used as the starting concurrency — it is dynamically re-evaluated every 30s based on observed API latency regardless.")
	}
}

// transferConfigOverlay holds transfer-specific fields that only live
// in the config file and are not part of extract or migrate configs.
type transferConfigOverlay struct {
	ProjectKey string `json:"project_key"`
	// ProjectKeyRegexp is the replacement for ProjectKey (#592) — kept
	// as a separate JSON field, not a second name for the same one,
	// so common.ResolveDeprecatedProjectKey can tell whether the
	// (deprecated) old name or the new one was actually set in the file.
	ProjectKeyRegexp string `json:"project_key_regexp"`
}

func loadTransferOverlay(path string) (transferConfigOverlay, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return transferConfigOverlay{}, err
	}
	var overlay transferConfigOverlay
	if err := json.Unmarshal(data, &overlay); err != nil {
		return transferConfigOverlay{}, err
	}
	return overlay, nil
}

// loadTransferFileDefaults reads the shared --config file via the same
// loaders extract / migrate use, so transfer accepts every supported
// shape (flat, command-sectioned, side-sectioned, and the unified
// source/target shape — #266). The transfer-specific dedicated shape
// from earlier releases has been retired (#295). limitOverridden is true when
// --max_number_of_branches is on the command line: it then decides the limit,
// so a source/target mismatch in the file is not an error (#716).
func loadTransferFileDefaults(path string, limitOverridden bool) (transferConfig, error) {
	var cfg transferConfig
	extractCfg, err := extract.LoadExtractConfigFileOverridingBranchLimit(path, limitOverridden)
	if err != nil {
		return cfg, err
	}
	migrateCfg, err := migrate.LoadMigrateConfigFileOverridingBranchLimit(path, limitOverridden)
	if err != nil {
		return cfg, err
	}
	overlay, err := loadTransferOverlay(path)
	if err != nil {
		return cfg, err
	}

	cfg.sourceURL = extractCfg.URL
	cfg.sourceToken = extractCfg.Token
	cfg.projectKey = common.ResolveDeprecatedProjectKey(overlay.ProjectKey, overlay.ProjectKeyRegexp)
	cfg.targetURL = migrateCfg.URL
	cfg.targetToken = migrateCfg.Token
	cfg.enterpriseKey = migrateCfg.EnterpriseKey
	cfg.edition = migrateCfg.Edition
	cfg.defaultOrganization = migrateCfg.DefaultOrganization
	cfg.projectKeyPattern = migrateCfg.ProjectKeyPattern

	cfg.exportDir = extractCfg.ExportDirectory
	if cfg.exportDir == "" {
		cfg.exportDir = migrateCfg.ExportDirectory
	}

	cfg.sourceConcurrency, cfg.targetConcurrency, cfg.sourceTimeout, cfg.targetTimeout =
		resolveSourceTargetRates(extractCfg, migrateCfg)
	cfg.pemFilePath = extractCfg.PEMFilePath
	cfg.keyFilePath = extractCfg.KeyFilePath
	cfg.certPassword = extractCfg.CertPassword
	cfg.insecure = extractCfg.Insecure

	cfg.skipIssueSync = migrateCfg.SkipIssueSync
	cfg.skipProjectDataMigration = migrateCfg.SkipProjectDataMigration
	cfg.debug = migrateCfg.Debug
	cfg.excludeBranches = migrateCfg.ExcludeBranches
	if len(cfg.excludeBranches) == 0 {
		// A source.exclude_branches value given only for extract still has to
		// reach migrate's cap, and the other way round (see extract's
		// ExcludeBranches): both phases must filter the same branches.
		cfg.excludeBranches = extractCfg.ExcludeBranches
	}
	// #582 — each side keeps its own independently-resolved config-file
	// value (extractCfg.BranchRegexp already applied source.branch_regexp
	// vs top-level precedence; migrateCfg.BranchRegexp did the same for
	// target.branch_regexp). --branch_regexp on the CLI overrides both at
	// once via applyFlagStringBothSides in resolveTransferConfig.
	cfg.sourceBranchRegexp = extractCfg.BranchRegexp
	cfg.targetBranchRegexp = migrateCfg.BranchRegexp
	cfg.unsupportedLanguages = migrateCfg.UnsupportedLanguages
	cfg.fastSync = migrateCfg.FastSync
	cfg.maxIssueComments = migrateCfg.MaxIssueComments
	// #716 — one limit for both phases, so extract never skips a branch
	// migrate would keep (nor extracts one migrate would drop).
	cfg.maxNumberOfBranches = migrateCfg.MaxNumberOfBranches
	if cfg.maxNumberOfBranches == 0 {
		cfg.maxNumberOfBranches = extractCfg.MaxNumberOfBranches
	}
	// #554 — the two bounds exist only on the extract side (they bound the
	// source-side API calls extract makes). migrate_history, though, can be
	// set in two places: the top-level plain bool the extract loader reads,
	// or under "target", which only the migrate loader resolves (its
	// tri-state gives the target block precedence). Taking the extract value
	// alone would make a config that sets only target.migrate_history — which
	// the schema and ADVANCED-CONFIG both advertise — silently do nothing on
	// transfer: no history extracted, none replayed, no warning. Accept
	// either.
	cfg.migrateHistory = extractCfg.MigrateHistory || migrateCfg.MigrateHistory
	// #655 — migrate-side only; the loader already resolved target-vs-top-level.
	cfg.useSLBForReferenceBranchNewCode = migrateCfg.UseSLBForReferenceBranchNewCode
	cfg.historyMaxPoints = extractCfg.HistoryMaxPoints
	cfg.historyMinIntervalDays = extractCfg.HistoryMinIntervalDays
	// #583 — unlike migrateHistory, branch_analyzed_after is NOT merged or
	// OR'd across sides: an unset filter ("select every branch") is itself
	// a meaningful, deliberate value, and the issue's own examples rely on
	// extract and migrate being allowed different cutoffs. Each loader has
	// already resolved its own top-level-vs-section precedence, so take
	// each phase's resolved value independently, with no fallback to the
	// other side.
	cfg.branchAnalyzedAfterSource = extractCfg.BranchAnalyzedAfter
	cfg.branchAnalyzedAfterTarget = migrateCfg.BranchAnalyzedAfter
	return cfg, nil
}

func resolveTransferConfig(cmd *cobra.Command) (transferConfig, error) {
	var cfg transferConfig

	configFile, _ := cmd.Flags().GetString(flagConfig)
	if configFile != "" {
		loaded, err := loadTransferFileDefaults(configFile, cmd.Flags().Changed(flagMaxNumberOfBranches))
		if err != nil {
			return transferConfig{}, err
		}
		cfg = loaded
	}

	applyFlagString(cmd, flagSourceURL, &cfg.sourceURL)
	applyFlagString(cmd, flagSourceToken, &cfg.sourceToken)
	resolveProjectKeyFlagsInto(cmd, &cfg.projectKey)
	applyFlagString(cmd, flagTargetURL, &cfg.targetURL)
	applyFlagString(cmd, flagTargetToken, &cfg.targetToken)
	applyFlagString(cmd, flagDefaultOrg, &cfg.defaultOrganization)
	applyFlagString(cmd, flagProjectKeyPattern, &cfg.projectKeyPattern)
	applyFlagString(cmd, flagEnterpriseKey, &cfg.enterpriseKey)
	applyFlagString(cmd, flagEdition, &cfg.edition)
	applyFlagString(cmd, flagExportDir, &cfg.exportDir)
	applyFlagIntBothSides(cmd, flagConcurrency, &cfg.sourceConcurrency, &cfg.targetConcurrency)
	applyFlagInt(cmd, flagAPIMaxRatePerMin, &cfg.targetAPIMaxRatePerMin)
	applyFlagIntBothSides(cmd, flagTimeout, &cfg.sourceTimeout, &cfg.targetTimeout)
	applyFlagString(cmd, flagPEMFilePath, &cfg.pemFilePath)
	applyFlagString(cmd, flagKeyFilePath, &cfg.keyFilePath)
	applyFlagString(cmd, flagCertPassword, &cfg.certPassword)
	applyFlagBool(cmd, flagInsecure, &cfg.insecure)
	// --skip_issue_sync is one-way: explicit true on the CLI sets
	// skipIssueSync, but the absence of the flag does NOT undo a
	// config-file skip_issue_sync: true.
	if cmd.Flags().Changed(flagSkipIssueSync) {
		v, _ := cmd.Flags().GetBool(flagSkipIssueSync)
		if v {
			cfg.skipIssueSync = true
		}
	}
	// --skip_project_data_migration is the wider opt-out. Same
	// one-way semantics as --skip_issue_sync. #303.
	if cmd.Flags().Changed(flagSkipProjectDataMigration) {
		v, _ := cmd.Flags().GetBool(flagSkipProjectDataMigration)
		if v {
			cfg.skipProjectDataMigration = true
		}
	}
	applyFlagBool(cmd, flagDebug, &cfg.debug)
	if cmd.Flags().Changed(flagExcludeBranches) {
		cfg.excludeBranches, _ = cmd.Flags().GetStringSlice(flagExcludeBranches)
	}
	applyFlagStringBothSides(cmd, flagBranchRegexp, &cfg.sourceBranchRegexp, &cfg.targetBranchRegexp)
	applyFlagString(cmd, flagUnsupportedLanguages, &cfg.unsupportedLanguages)
	applyFlagBool(cmd, flagFastSync, &cfg.fastSync)
	applyFlagInt(cmd, flagMaxIssueComments, &cfg.maxIssueComments)
	applyFlagInt(cmd, flagMaxNumberOfBranches, &cfg.maxNumberOfBranches)
	// --migrate_history is one-way, same semantics as --skip_project_data_migration. #554.
	if cmd.Flags().Changed(flagMigrateHistory) {
		v, _ := cmd.Flags().GetBool(flagMigrateHistory)
		if v {
			cfg.migrateHistory = true
		}
	}
	// --use_slb_for_reference_branch_new_code is one-way, like --migrate_history. #655.
	applyOneWayBoolFlag(cmd, flagUseSLBForReferenceBranchNewCode, &cfg.useSLBForReferenceBranchNewCode)
	applyFlagInt(cmd, flagHistoryMaxPoints, &cfg.historyMaxPoints)
	applyFlagInt(cmd, flagHistoryMinIntervalDays, &cfg.historyMinIntervalDays)
	// #583 — the single transfer flag sets both phases identically when
	// passed; differing per-phase values are only reachable via the config
	// file's source/target sections.
	applyFlagStringBothSides(cmd, flagBranchAnalyzedAfter, &cfg.branchAnalyzedAfterSource, &cfg.branchAnalyzedAfterTarget)

	if cfg.exportDir == "" {
		cfg.exportDir = "./migration-files/"
	}
	if cfg.enterpriseKey == "" {
		cfg.enterpriseKey = cfg.defaultOrganization
	}

	return cfg, nil
}

func validateTransferConfig(cfg transferConfig) error {
	if cfg.sourceURL == "" || cfg.sourceToken == "" {
		return fmt.Errorf("%s URL and token are required (--%s / --%s or source.url / source.token in config file)", sqServerName, flagSourceURL, flagSourceToken)
	}
	if cfg.targetToken == "" || cfg.defaultOrganization == "" {
		return fmt.Errorf("%s token and organization key are required (--%s / --%s or target.token / target.default_organization in config file)", scCloudName, flagTargetToken, flagDefaultOrg)
	}
	// #383: transfer is project-scoped by design (see the command's
	// long help). Without an explicit project key, the extract phase
	// would fan out across every project visible to the source token
	// — surprising the operator and, on most non-admin tokens, ending
	// in a "no projects found" failure after each per-project task
	// gets a 403 / 404 in the deeper API calls. Require the key up
	// front so the failure mode is a clear validation error instead
	// of a downstream cascade.
	if cfg.projectKey == "" {
		return fmt.Errorf("project key is required (--%s, or project_key_regexp in the config file — the deprecated --%s/project_key still work too) — transfer is project-scoped by design", flagProjectKeyRegexp, flagProjectKey)
	}
	// #529 — --project_key is always compiled as an anchored regex (a
	// literal key with no metacharacters matches only itself). Reject an
	// invalid pattern up front rather than failing deep in extract.
	if _, err := anchoredProjectKeyPattern(cfg.projectKey); err != nil {
		return fmt.Errorf("invalid --%s/--%s pattern %q: %w", flagProjectKeyRegexp, flagProjectKey, cfg.projectKey, err)
	}
	// #582 — reject an invalid --branch_regexp pattern up front, same
	// rationale as --project_key above.
	if cfg.sourceBranchRegexp != "" {
		if _, err := anchoredProjectKeyPattern(cfg.sourceBranchRegexp); err != nil {
			return fmt.Errorf("invalid branch regexp pattern %q: %w", cfg.sourceBranchRegexp, err)
		}
	}
	if cfg.targetBranchRegexp != "" && cfg.targetBranchRegexp != cfg.sourceBranchRegexp {
		if _, err := anchoredProjectKeyPattern(cfg.targetBranchRegexp); err != nil {
			return fmt.Errorf("invalid branch regexp pattern %q: %w", cfg.targetBranchRegexp, err)
		}
	}
	// #474 — reject an unknown handling mode up front rather than silently
	// falling back to the default after the extract phase has already run.
	if _, err := migrate.ParseUnsupportedLanguageMode(cfg.unsupportedLanguages); err != nil {
		return fmt.Errorf("--%s: %w", flagUnsupportedLanguages, err)
	}
	// #571 — reject an out-of-range cap up front rather than silently
	// clamping it deep inside the issue/hotspot sync.
	if err := migrate.ValidateMaxIssueComments(cfg.maxIssueComments); err != nil {
		return fmt.Errorf("--%s: %w", flagMaxIssueComments, err)
	}
	if err := common.ValidateMaxNumberOfBranches(cfg.maxNumberOfBranches); err != nil {
		return fmt.Errorf("--%s: %w", flagMaxNumberOfBranches, err)
	}
	if err := validateAPIMaxRatePerMin(cfg.targetAPIMaxRatePerMin); err != nil {
		return err
	}
	// #583 — validate both independently resolved cutoffs; each can carry
	// its own bad-format error or staleness warning. Each side is labeled
	// so the two advisories are distinguishable in the log.
	if err := validateBranchAnalyzedAfterSide(cfg.branchAnalyzedAfterSource, "source"); err != nil {
		return fmt.Errorf("--%s (source): %w", flagBranchAnalyzedAfter, err)
	}
	if err := validateBranchAnalyzedAfterSide(cfg.branchAnalyzedAfterTarget, "target"); err != nil {
		return fmt.Errorf("--%s (target): %w", flagBranchAnalyzedAfter, err)
	}
	return nil
}

// anchoredProjectKeyPattern compiles pattern as a full-match regex,
// implicitly anchored with ^ and $ (#529) — "BANKING_.+" matches only
// keys starting with "BANKING_", never a key with that substring
// somewhere in the middle. A plain literal key with no regex
// metacharacters matches only itself, so single-project usage behaves
// exactly as before.
func anchoredProjectKeyPattern(pattern string) (*regexp.Regexp, error) {
	return regexp.Compile("^(?:" + pattern + ")$")
}

func runTransfer(cmd *cobra.Command, _ []string) error {
	// End-of-command timing line (#311). The four wrapped sub-calls
	// (extract / structure / mappings / migrate) each log their own
	// "Command X" line; this one bookends the whole transfer.
	defer common.LogCommandDuration(slog.Default(), "transfer", time.Now())

	cfg, err := resolveTransferConfig(cmd)
	if err != nil {
		return err
	}
	if err := validateTransferConfig(cfg); err != nil {
		return err
	}
	warnIfInsecure(cfg.insecure)
	// Transfer's target is always SonarQube Cloud (#573).
	warnIfConcurrencyDeprecated(cfg.targetConcurrency)

	ctx := cmd.Context()

	projectKeys, skipped, err := runTransferExtract(ctx, cfg)
	if err != nil {
		return err
	}
	warnSkippedProjects(skipped)

	// Structure and migrate are limited to projectKeys — the exact keys this
	// run matched on the source and extracted — not to the raw pattern: a
	// reused export directory can hold an earlier extract of a project that
	// still matches the pattern but no longer exists on the source.
	if err := runTransferStructure(cfg, projectKeys); err != nil {
		return err
	}
	if err := runTransferMappings(cfg); err != nil {
		return err
	}

	runID, err := runTransferMigrate(ctx, cfg, projectKeys)
	if err != nil {
		return err
	}
	emitReports(cfg.exportDir, runID)

	fmt.Println("Transfer complete.")
	return nil
}

// printPhase writes the "[N/4] <description>" banner used at the start of
// each transfer phase so the literal strings live in one place.
func printPhase(step int, total int, description string) {
	fmt.Printf("[%d/%d] %s\n", step, total, description)
}

// warnSkippedProjects prints a warning listing project keys that the
// extract phase reported as skipped (typically due to insufficient
// permissions) so users notice and can re-run with elevated token.
func warnSkippedProjects(skipped []string) {
	if len(skipped) == 0 {
		return
	}
	fmt.Fprintf(os.Stderr, "Warning: %d project(s) skipped (insufficient privileges):\n", len(skipped))
	for _, k := range skipped {
		fmt.Fprintf(os.Stderr, "  - %s\n", k)
	}
}

// resolveTransferProjectKeys lists every project on the source and
// returns those whose key fully matches cfg.projectKey as an anchored
// regex (#529) — a literal key with no metacharacters matches only
// itself, preserving today's single-project behavior. Prints a one-line
// confirmation of the matched set so a broad pattern's blast radius is
// visible before extraction starts.
func resolveTransferProjectKeys(ctx context.Context, cfg transferConfig) ([]string, error) {
	re, err := anchoredProjectKeyPattern(cfg.projectKey)
	if err != nil {
		// Already validated by validateTransferConfig; defensive only.
		return nil, fmt.Errorf("invalid --%s/--%s pattern %q: %w", flagProjectKeyRegexp, flagProjectKey, cfg.projectKey, err)
	}
	allKeys, err := extract.ListAllProjectKeys(ctx, extract.ExtractConfig{
		URL:          cfg.sourceURL,
		Token:        cfg.sourceToken,
		Timeout:      cfg.sourceTimeout,
		PEMFilePath:  cfg.pemFilePath,
		KeyFilePath:  cfg.keyFilePath,
		CertPassword: cfg.certPassword,
		Insecure:     cfg.insecure,
		Debug:        cfg.debug,
	})
	if err != nil {
		return nil, fmt.Errorf("listing projects on %s: %w", cfg.sourceURL, err)
	}
	var matched []string
	for _, k := range allKeys {
		if re.MatchString(k) {
			matched = append(matched, k)
		}
	}
	if len(matched) == 0 {
		return nil, fmt.Errorf(
			"no project on %s matches --%s %q "+
				"(keys are case-sensitive; verify with GET /api/projects/search)",
			cfg.sourceURL, flagProjectKeyRegexp, cfg.projectKey)
	}
	sort.Strings(matched)
	fmt.Printf("Matched %d project(s) for --%s %q: %s\n", len(matched), flagProjectKeyRegexp, cfg.projectKey, strings.Join(matched, ", "))
	return matched, nil
}

// runTransferExtract extracts the projects matching the transfer's pattern
// and returns their keys alongside the keys extract skipped.
func runTransferExtract(ctx context.Context, cfg transferConfig) (projectKeys, skipped []string, err error) {
	printPhase(1, 4, "Extracting from "+sqServerName+"...")
	projectKeys, err = resolveTransferProjectKeys(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	skipped, err = extract.RunExtract(ctx, extract.ExtractConfig{
		URL:             cfg.sourceURL,
		Token:           cfg.sourceToken,
		ExportDirectory: cfg.exportDir,
		ProjectKeys:     projectKeys,
		Concurrency:     cfg.sourceConcurrency,
		Timeout:         cfg.sourceTimeout,
		PEMFilePath:     cfg.pemFilePath,
		KeyFilePath:     cfg.keyFilePath,
		CertPassword:    cfg.certPassword,
		Insecure:        cfg.insecure,
		BranchRegexp:    cfg.sourceBranchRegexp,
		ExcludeBranches: cfg.excludeBranches,
		// #716 — same branch limit as the migrate phase.
		MaxNumberOfBranches: cfg.maxNumberOfBranches,
		// Transfer extracts the project's issues and hotspots so the
		// downstream migrate phase can replay them. Only skipped when
		// the operator opts out of project-data migration entirely
		// via --skip_project_data_migration.
		IncludeProjectData: !cfg.skipProjectDataMigration,
		// #365 — without this, transfer --skip_issue_sync still extracted
		// the comments, changelog and hotspot detail it then never syncs.
		SkipIssueSync: cfg.skipIssueSync,
		Debug:         cfg.debug,
		// #554 — PoC project-history migration; a no-op unless set.
		MigrateHistory:         cfg.migrateHistory,
		HistoryMaxPoints:       cfg.historyMaxPoints,
		HistoryMinIntervalDays: cfg.historyMinIntervalDays,
		// #583 — a no-op unless set; independent of the target-side cutoff.
		BranchAnalyzedAfter: cfg.branchAnalyzedAfterSource,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("extract failed: %w", err)
	}
	// #383 / #529: validateTransferConfig already required a project key
	// pattern, but resolveTransferProjectKeys and validateTransferConfig
	// don't catch every downstream failure mode — e.g. a matched project
	// deleted or losing permissions between the pre-flight listing and
	// the real extract call. Verify post-extract that every matched
	// project actually surfaced in getProjects; if not, abort with a
	// clear error naming the missing key(s) rather than letting
	// downstream phases fail with a confusing "no projects found".
	if err := ensureTransferProjectExtracted(cfg, projectKeys); err != nil {
		return nil, nil, err
	}
	return projectKeys, skipped, nil
}

// ensureTransferProjectExtracted reads the latest extract's getProjects
// records for the configured source URL and returns an error naming any
// of wantKeys that isn't among them. wantKeys is the project-key set
// resolveTransferProjectKeys already matched against --project_key
// (#529).
func ensureTransferProjectExtracted(cfg transferConfig, wantKeys []string) error {
	mapping, err := structure.GetUniqueExtracts(cfg.exportDir)
	if err != nil {
		return fmt.Errorf("scanning extract directory %s: %w", cfg.exportDir, err)
	}
	items, _ := structure.ReadExtractData(cfg.exportDir, mapping, "getProjects")
	// The extract pipeline normalises URLs with a trailing slash; the
	// config may or may not. Strip slashes on both sides before matching.
	wantURL := strings.TrimRight(cfg.sourceURL, "/")
	extracted := make(map[string]bool, len(items))
	for _, item := range items {
		if strings.TrimRight(item.ServerURL, "/") != wantURL {
			continue
		}
		extracted[common.ExtractField(item.Data, "key")] = true
	}
	var missing []string
	for _, k := range wantKeys {
		if !extracted[k] {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf(
		"project(s) %s matched --%s %q but do not exist on source server %s "+
			"(keys are case-sensitive; verify with GET /api/projects/search?projects=%s)",
		strings.Join(missing, ", "), flagProjectKeyRegexp, cfg.projectKey, cfg.sourceURL, strings.Join(missing, ","))
}

func runTransferStructure(cfg transferConfig, projectKeys []string) error {
	printPhase(2, 4, "Building organization structure...")
	keep := transferProjectFilter(cfg, projectKeys)
	if err := structure.RunStructureFiltered(cfg.exportDir, keep, cfg.defaultOrganization); err != nil {
		return fmt.Errorf("structure failed: %w", err)
	}
	return nil
}

// transferProjectFilter limits transfer's structure step to the projects
// this transfer migrates: projectKeys on the configured source server.
// structure reads every extract in the export directory, so without this a
// reused directory's earlier extracts (another project, a full extract,
// another server) would add their projects to projects.csv — and, through
// it, their quality gates, quality profiles, permission templates and
// groups to the mappings RunMappings derives from projects.csv.
func transferProjectFilter(cfg transferConfig, projectKeys []string) structure.ProjectFilter {
	want := make(map[string]bool, len(projectKeys))
	for _, k := range projectKeys {
		want[k] = true
	}
	// Extract records the server URL normalised with a trailing slash; the
	// configured URL may or may not carry one. Scheme and host are
	// case-insensitive, so compare without regard to case rather than
	// emptying projects.csv over "HTTPS://SQ.example.com".
	wantURL := strings.TrimRight(cfg.sourceURL, "/")
	return func(serverURL, key string) bool {
		return want[key] && strings.EqualFold(strings.TrimRight(serverURL, "/"), wantURL)
	}
}

// matchNoProjectKey never matches, anchored or not: no position is both a
// word boundary (\b) and not one (\B).
const matchNoProjectKey = `\b\B`

// exactProjectKeysPattern returns a pattern that, once migrate anchors it
// as ^(?:...)$, matches exactly the given keys and nothing else. It fails
// closed: an empty list yields a pattern that matches nothing, because an
// empty ProjectKeyFilter means "no filter" and would migrate every project
// in projects.csv. (resolveTransferProjectKeys already errors when nothing
// matches, so this is a guard, not a reachable path today.)
func exactProjectKeysPattern(projectKeys []string) string {
	if len(projectKeys) == 0 {
		return matchNoProjectKey
	}
	quoted := make([]string, len(projectKeys))
	for i, k := range projectKeys {
		quoted[i] = regexp.QuoteMeta(k)
	}
	return strings.Join(quoted, "|")
}

func runTransferMappings(cfg transferConfig) error {
	printPhase(3, 4, "Generating entity mappings...")
	// Regenerate, never keep: transfer extracts every category, so an empty
	// mapping is the real answer and an earlier run's CSV must not survive.
	if err := structure.RunMappingsRegenerate(cfg.exportDir); err != nil {
		return fmt.Errorf("mappings failed: %w", err)
	}
	return nil
}

func runTransferMigrate(ctx context.Context, cfg transferConfig, projectKeys []string) (string, error) {
	printPhase(4, 4, "Migrating to "+scCloudName+"...")
	runID, err := migrate.RunMigrate(ctx, transferMigrateConfig(cfg, projectKeys))
	if err != nil {
		return "", fmt.Errorf("migrate failed: %w", err)
	}
	return runID, nil
}

// transferMigrateConfig builds the migrate phase's config for a transfer.
//
// ProjectKeyFilter limits migrate to projectKeys, the exact keys this
// transfer matched on the source and extracted. Without it, migrate
// migrates every project in projects.csv — and structure builds that file
// from the export directory's merged extract view (the latest full extract
// plus every newer partial one), so a reused export directory holding an
// earlier full extract, or earlier transfers of other projects, would
// migrate all of those projects too. The filter is built from the matched
// keys rather than the raw pattern so a stale project that still matches
// a broad pattern, but was not extracted in this run, is not migrated.
// transferProjectFilter already keeps such projects out of projects.csv;
// this is the second guard, at the step that creates projects.
//
// DefaultOrganization is intentionally left unset: structure has
// already pre-populated sonarcloud_org_key for every row using
// cfg.defaultOrganization, so passing it again would trigger the
// "mapping defined, default ignored" WARN in applyOrgMapping.
func transferMigrateConfig(cfg transferConfig, projectKeys []string) migrate.MigrateConfig {
	return migrate.MigrateConfig{
		ProjectKeyFilter: exactProjectKeysPattern(projectKeys),
		URL:              cfg.targetURL,
		Token:            cfg.targetToken,
		EnterpriseKey:    cfg.enterpriseKey,
		Edition:          cfg.edition,
		ExportDirectory:  cfg.exportDir,
		Concurrency:      cfg.targetConcurrency,
		APIMaxRatePerMin: cfg.targetAPIMaxRatePerMin,
		Timeout:          cfg.targetTimeout,
		// Project-scoped migration: run only the leaf tasks for the project,
		// its quality gate/profiles, permissions, and issue/hotspot history.
		// Their dependencies are resolved automatically.
		TargetTasks:              transferTargetTasks,
		IncludeProjectData:       !cfg.skipProjectDataMigration,
		SkipIssueSync:            cfg.skipIssueSync,
		SkipProjectDataMigration: cfg.skipProjectDataMigration,
		Debug:                    cfg.debug,
		ExcludeBranches:          cfg.excludeBranches,
		BranchRegexp:             cfg.targetBranchRegexp,
		UnsupportedLanguages:     cfg.unsupportedLanguages,
		FastSync:                 cfg.fastSync,
		ProjectKeyPattern:        cfg.projectKeyPattern,
		MigrateHistory:           cfg.migrateHistory,
		MaxIssueComments:         cfg.maxIssueComments,
		MaxNumberOfBranches:      cfg.maxNumberOfBranches,
		// #655
		UseSLBForReferenceBranchNewCode: cfg.useSLBForReferenceBranchNewCode,
		// #583 — a no-op unless set; independent of the source-side cutoff.
		BranchAnalyzedAfter: cfg.branchAnalyzedAfterTarget,
	}
}

func emitReports(exportDir, runID string) {
	runDir := filepath.Join(exportDir, runID)
	pdfPath, mdPath, err := summary.GenerateReports(runDir, exportDir, exportDir)
	if err != nil {
		return
	}
	fmt.Printf("PDF summary report: %s\n", pdfPath)
	fmt.Printf("Markdown summary report: %s\n", mdPath)
}

// maxNumberOfBranchesUsage is the shared --max_number_of_branches help text
// (#716); %d is common.DefaultMaxNumberOfBranches.
const maxNumberOfBranchesUsage = "Max number of long-lived branches extracted and migrated per project (default %d; 0 = default). " +
	"When a project has more, main/master/develop are kept first, then release branches (Release*), then the rest, " +
	"most recently analyzed first within each tier; the others are neither extracted nor migrated. " +
	"Migration time grows roughly linearly with the number of branches. (maps to max_number_of_branches)"
