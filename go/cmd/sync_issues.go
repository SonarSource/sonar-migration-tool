// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
	"github.com/spf13/cobra"
)

// flagProjectKeys is sync-issues's own, deprecated selection mechanism: a
// repeatable literal key list (#592 superseded it with the anchored-regex
// --project_key_regexp shared by every other command — see
// go/cmd/project_key_flags.go). Kept under its own name/type (StringSlice,
// not a String) rather than folded into registerProjectKeyFlags, since
// pflag cannot register two different types under the same flag name.
const flagProjectKeys = "project_key"

var syncIssuesCmd = &cobra.Command{
	Use:   "sync-issues",
	Short: "Sync issue/hotspot triage state from " + sqServerName + " to " + scCloudName,
	Long: `sync-issues synchronises issue and Security Hotspot triage state (status,
comments, tags) from a ` + sqServerName + ` instance to already-migrated ` + scCloudName + `
projects, without running a full migrate/transfer.

Use it after a migrate/transfer run with --skip_project_data_migration, once
a real ` + scCloudName + ` scan has populated the project's issues, or as a
standalone periodic re-sync of triage state.

It runs its own lightweight extract from the source (issues and hotspots
carrying any manual triage signal: non-default status, custom tags, manual
severity, or comments) — no prior extract is required.

By default every project visible on the source is synced; pass
--project_key_regexp to narrow the scope to every source project whose key
fully matches the pattern (implicitly anchored with ^ and $, same mechanism
as extract/migrate/transfer/regtest — a plain key matches only itself).
The deprecated, repeatable --project_key (explicit literal keys) still
works but logs a warning; --project_key_regexp takes precedence if both
are set (#592). Target project keys are resolved via the same
project_key_pattern + organizations.csv convention migrate/transfer use.

--default_organization is only needed when organizations.csv carries no
sonarcloud_org_key mapping yet. When the mapping is already defined (for
example by the migrate run being re-synced), every project is synced into its
own organization and the mapping is kept as is (#701).

Example (flags):
  sonar-migration-tool sync-issues \
    --source_url https://sonarqube.example.com \
    --source_token sqp_xxx \
    --target_token squ_xxx \
    --default_organization my-org

Example (config file):
  sonar-migration-tool sync-issues -c config.json

config.json uses the common unified shape (same loader as extract / migrate /
transfer):
  {
    "export_directory": "./migration-files",
    "concurrency": 10,
    "timeout": 60,
    "source": {
      "url": "https://sonarqube.example.com",
      "token": "sqp_xxx"
    },
    "target": {
      "url": "https://sonarcloud.io/",
      "token": "squ_xxx",
      "default_organization": "my-org"
    }
  }

CLI flags always take precedence over values from the config file.`,
	RunE: runSyncIssuesCmd,
}

func init() {
	f := syncIssuesCmd.Flags()
	f.StringP(flagConfig, "c", "", "Path to JSON configuration file (common shape with source / target sections)")
	f.String(flagSourceURL, "", sqServerName+" URL (maps to source.url)")
	f.String(flagSourceToken, "", sqServerName+" token (maps to source.token)")
	// Deprecated (#592): use --project_key_regexp instead. Usage text left
	// empty since MarkDeprecated hides this from --help and carries its
	// own message instead — same convention as the other deprecated
	// aliases (e.g. --url/--token, go/cmd/extract.go's init()).
	f.StringSlice(flagProjectKeys, nil, "")
	_ = f.MarkDeprecated(flagProjectKeys, "use --"+flagProjectKeyRegexp+" instead")
	f.String(flagProjectKeyRegexp, "", "Regexp pattern of project keys to sync, implicitly anchored (^...$) — a plain key matches only itself. Omit to sync every project visible to the source token. #592.")
	f.String(flagTargetURL, "", scCloudName+" URL (maps to target.url, default: https://sonarcloud.io/)")
	f.String(flagTargetToken, "", scCloudName+" token (maps to target.token)")
	f.String(flagDefaultOrg, "", scCloudName+" organization key (maps to target.default_organization). Optional: only used when organizations.csv has no sonarcloud_org_key mapping yet (#701)")
	f.String(flagProjectKeyPattern, "", "Template used to resolve each project's already-migrated target key, built from <ORIGINAL_PROJECT_KEY> and <ORGANIZATION_KEY> (maps to target.project_key_pattern; default: <ORGANIZATION_KEY>_<ORIGINAL_PROJECT_KEY>) — must match the pattern used when the projects were created")
	f.String(flagEnterpriseKey, "", scCloudName+" enterprise key (maps to target.enterprise_key, defaults to --"+flagDefaultOrg+")")
	f.String(flagExportDir, "./migration-files/", "Working directory for intermediate files (maps to export_directory)")
	f.Int(flagConcurrency, 0, "Max concurrent requests, applied to both source and target (default: 25). Deprecated for the "+scCloudName+" target (#573): "+
		"only seeds the target side's starting value now — it is always dynamically re-evaluated every 30s from observed API latency. "+
		"Use --"+flagAPIMaxRatePerMin+" instead to control the target rate. "+
		"Use source.concurrency / target.concurrency in the config file to set them independently.")
	f.Int(flagAPIMaxRatePerMin, 0, fmt.Sprintf(
		"Max sustained %s API calls/min for the target side, as a sliding window (default: 1500, valid range [%d,%d]). "+
			"Concurrency on the target side is dynamically adjusted to approach this rate without exceeding it (#573).",
		scCloudName, minAPIMaxRatePerMin, maxAPIMaxRatePerMin))
	f.Int(flagTimeout, 0, "HTTP request timeout in seconds, applied to both source and target (default: 60). Paginated reads from SonarQube Server (the extract step) wait up to twice this. Use source.timeout / target.timeout in the config file to set them independently.")
	f.String(flagPEMFilePath, "", "Path to client mTLS PEM file for the source server (maps to source.pem_file_path)")
	f.String(flagKeyFilePath, "", "Path to client mTLS key file for the source server (maps to source.key_file_path)")
	f.String(flagCertPassword, "", "Password for the source server mTLS client certificate (maps to source.cert_password)")
	f.Bool(flagInsecure, false, insecureFlagHelp)
	f.Bool(flagFastSync, false, "Sync only the hotspots that are not in TO_REVIEW state. Defaults to false, which also syncs TO_REVIEW hotspots that carry a user comment (SonarQube's own technical comments do not count). A TO_REVIEW hotspot that is not selected is not visited at all: no lookup on the target, no tag, no back-link. #527, #699.")
	f.Int(flagMaxIssueComments, 0, fmt.Sprintf("Max most-recent source comments replayed onto each synced issue/hotspot (default %d, max %d) — reduces "+scCloudName+" API pressure on long comment threads (#571). (maps to max_issue_comments)", migrate.DefaultMaxIssueComments, migrate.MaxAllowedIssueComments))
	// --debug is inherited from the persistent root flag; see cmd/root.go.
}

// syncIssuesConfig holds the resolved configuration after merging file and
// flag values. Mirrors transferConfig, minus the skip-flags (this command's
// entire job is the sync) and the mandatory single-project requirement.
type syncIssuesConfig struct {
	// sourceOrganization / repositoryOwnerMap come from the config file's
	// source.organization_key / source.repository_owner_map: a SonarQube
	// Cloud organization as the source (#552).
	sourceOrganization string
	repositoryOwnerMap map[string]string
	sourceURL          string
	sourceToken        string
	projectKeys        []string
	// projectKeyRegexp is the replacement for the deprecated, repeatable
	// projectKeys above (#592): a single anchored-regex pattern, resolved
	// against the source project list by resolveSyncIssuesProjectKeyRegexp
	// into projectKeys before the extract phase runs.
	projectKeyRegexp    string
	targetURL           string
	targetToken         string
	defaultOrganization string
	projectKeyPattern   string
	enterpriseKey       string
	exportDir           string
	sourceConcurrency   int
	targetConcurrency   int
	// targetAPIMaxRatePerMin — see MigrateConfig.APIMaxRatePerMin (#573).
	targetAPIMaxRatePerMin int
	sourceTimeout          int
	targetTimeout          int
	pemFilePath            string
	keyFilePath            string
	certPassword           string
	insecure               bool
	debug                  bool
	fastSync               bool
	maxIssueComments       int
}

// loadSyncIssuesFileDefaults reads the shared --config file via the same
// loaders extract / migrate use, so sync-issues accepts every supported
// config shape.
func loadSyncIssuesFileDefaults(path string) (syncIssuesConfig, error) {
	var cfg syncIssuesConfig
	extractCfg, err := extract.LoadExtractConfigFile(path)
	if err != nil {
		return cfg, err
	}
	migrateCfg, err := migrate.LoadMigrateConfigFile(path)
	if err != nil {
		return cfg, err
	}

	cfg.sourceURL = extractCfg.URL
	cfg.sourceToken = extractCfg.Token
	cfg.sourceOrganization = extractCfg.SourceOrganization
	cfg.repositoryOwnerMap = extractCfg.RepositoryOwnerMap
	// extractCfg.ProjectKey already resolved the config file's top-level /
	// source.project_key_regexp (and the deprecated project_key) via
	// extract.LoadExtractConfigFile — inherit it directly rather than
	// re-implementing that resolution here (#592).
	cfg.projectKeyRegexp = extractCfg.ProjectKey
	cfg.targetURL = migrateCfg.URL
	cfg.targetToken = migrateCfg.Token
	cfg.enterpriseKey = migrateCfg.EnterpriseKey
	cfg.defaultOrganization = migrateCfg.DefaultOrganization
	cfg.projectKeyPattern = migrateCfg.ProjectKeyPattern

	cfg.exportDir = extractCfg.ExportDirectory
	if cfg.exportDir == "" {
		cfg.exportDir = migrateCfg.ExportDirectory
	}

	// #528 — see resolveSourceTargetRates's doc in cmd/transfer.go.
	cfg.sourceConcurrency, cfg.targetConcurrency, cfg.sourceTimeout, cfg.targetTimeout =
		resolveSourceTargetRates(extractCfg, migrateCfg)
	cfg.pemFilePath = extractCfg.PEMFilePath
	cfg.keyFilePath = extractCfg.KeyFilePath
	cfg.certPassword = extractCfg.CertPassword
	cfg.insecure = extractCfg.Insecure

	cfg.debug = migrateCfg.Debug
	cfg.fastSync = migrateCfg.FastSync
	cfg.maxIssueComments = migrateCfg.MaxIssueComments
	return cfg, nil
}

func resolveSyncIssuesConfig(cmd *cobra.Command) (syncIssuesConfig, error) {
	var cfg syncIssuesConfig

	configFile, _ := cmd.Flags().GetString(flagConfig)
	if configFile != "" {
		loaded, err := loadSyncIssuesFileDefaults(configFile)
		if err != nil {
			return syncIssuesConfig{}, err
		}
		cfg = loaded
	}

	applyFlagString(cmd, flagSourceURL, &cfg.sourceURL)
	applyFlagString(cmd, flagSourceToken, &cfg.sourceToken)
	if cmd.Flags().Changed(flagProjectKeys) {
		cfg.projectKeys, _ = cmd.Flags().GetStringSlice(flagProjectKeys)
	}
	applyFlagString(cmd, flagProjectKeyRegexp, &cfg.projectKeyRegexp)
	applyFlagString(cmd, flagTargetURL, &cfg.targetURL)
	applyFlagString(cmd, flagTargetToken, &cfg.targetToken)
	applyFlagString(cmd, flagDefaultOrg, &cfg.defaultOrganization)
	applyFlagString(cmd, flagProjectKeyPattern, &cfg.projectKeyPattern)
	applyFlagString(cmd, flagEnterpriseKey, &cfg.enterpriseKey)
	applyFlagString(cmd, flagExportDir, &cfg.exportDir)
	applyFlagIntBothSides(cmd, flagConcurrency, &cfg.sourceConcurrency, &cfg.targetConcurrency)
	applyFlagInt(cmd, flagAPIMaxRatePerMin, &cfg.targetAPIMaxRatePerMin)
	applyFlagIntBothSides(cmd, flagTimeout, &cfg.sourceTimeout, &cfg.targetTimeout)
	applyFlagString(cmd, flagPEMFilePath, &cfg.pemFilePath)
	applyFlagString(cmd, flagKeyFilePath, &cfg.keyFilePath)
	applyFlagString(cmd, flagCertPassword, &cfg.certPassword)
	applyFlagBool(cmd, flagInsecure, &cfg.insecure)
	applyFlagBool(cmd, flagDebug, &cfg.debug)
	applyFlagBool(cmd, flagFastSync, &cfg.fastSync)
	applyFlagInt(cmd, flagMaxIssueComments, &cfg.maxIssueComments)

	if cfg.exportDir == "" {
		cfg.exportDir = "./migration-files/"
	}
	if cfg.enterpriseKey == "" {
		cfg.enterpriseKey = cfg.defaultOrganization
	}

	return cfg, nil
}

func validateSyncIssuesConfig(cfg syncIssuesConfig) error {
	if cfg.sourceURL == "" || cfg.sourceToken == "" {
		return fmt.Errorf("%s URL and token are required (--%s / --%s or source.url / source.token in config file)", sqServerName, flagSourceURL, flagSourceToken)
	}
	// default_organization is NOT required here (#701): it is only a fallback
	// for an organizations.csv that carries no mapping, which
	// requireOrgMappingOrDefault checks against the export directory.
	if cfg.targetToken == "" {
		return fmt.Errorf("%s token is required (--%s or target.token in config file)", scCloudName, flagTargetToken)
	}
	// #571 — reject an out-of-range cap up front rather than silently
	// clamping it deep inside the issue/hotspot sync.
	if err := migrate.ValidateMaxIssueComments(cfg.maxIssueComments); err != nil {
		return fmt.Errorf("--%s: %w", flagMaxIssueComments, err)
	}
	if err := validateAPIMaxRatePerMin(cfg.targetAPIMaxRatePerMin); err != nil {
		return err
	}
	return nil
}

// resolveSyncIssuesProjectKeyRegexp resolves cfg.projectKeyRegexp (if set)
// against the source project list into a concrete key list — the same
// anchored-regex mechanism extract/migrate/transfer/regtest already use
// (extract.ResolveProjectKeys), applied here since sync-issues builds its
// own extract.ExtractConfig with ProjectKeys already resolved rather than
// a pattern RunExtract would resolve itself. Takes precedence over the
// deprecated, repeatable --project_key when both are set, with a WARN
// (#592) — mirroring common.ResolveDeprecatedProjectKey's rule, adapted
// here since the deprecated side is a []string, not a string.
func resolveSyncIssuesProjectKeyRegexp(ctx context.Context, cfg *syncIssuesConfig) error {
	if cfg.projectKeyRegexp == "" {
		return nil
	}
	if len(cfg.projectKeys) > 0 {
		slog.Default().Warn("both the deprecated --project_key and --project_key_regexp are set; --project_key_regexp takes precedence",
			"project_key", cfg.projectKeys, "project_key_regexp", cfg.projectKeyRegexp)
	}
	matched, err := extract.ResolveProjectKeys(ctx, extract.ExtractConfig{
		SourceOrganization: cfg.sourceOrganization,
		RepositoryOwnerMap: cfg.repositoryOwnerMap,
		URL:                cfg.sourceURL,
		Token:              cfg.sourceToken,
		Timeout:            cfg.sourceTimeout,
		PEMFilePath:        cfg.pemFilePath,
		KeyFilePath:        cfg.keyFilePath,
		CertPassword:       cfg.certPassword,
		Insecure:           cfg.insecure,
		Debug:              cfg.debug,
	}, cfg.projectKeyRegexp)
	if err != nil {
		return err
	}
	cfg.projectKeys = matched
	return nil
}

// requireOrgMappingOrDefault fails fast, before the (possibly long) extract,
// when sync-issues would have no organization to sync into: no
// --default_organization and no sonarcloud_org_key mapping already present in
// the export directory's organizations.csv (#701). With a mapping defined,
// every project is synced into its own organization and no default is needed.
// The same condition is re-checked after the extract by RunSyncIssues, since
// a fresh export directory only gets its organizations.csv from that extract.
func requireOrgMappingOrDefault(exportDir, defaultOrg string) error {
	if defaultOrg != "" {
		return nil
	}
	rows, err := structure.LoadCSV(exportDir, structure.OrganizationsCSVFileName)
	if err == nil {
		for _, row := range rows {
			if v, _ := row["sonarcloud_org_key"].(string); strings.TrimSpace(v) != "" {
				return nil
			}
		}
	}
	return common.NewExitError(2, fmt.Errorf(
		"no %s organization mapping found in %s: pass --%s (or target.default_organization in the config file), or fill in the sonarcloud_org_key column of %s",
		scCloudName, exportDir, flagDefaultOrg, structure.OrganizationsCSVFileName))
}

func runSyncIssuesCmd(cmd *cobra.Command, _ []string) error {
	defer common.LogCommandDuration(slog.Default(), "sync-issues", time.Now())

	cfg, err := resolveSyncIssuesConfig(cmd)
	if err != nil {
		return err
	}
	if err := validateSyncIssuesConfig(cfg); err != nil {
		return err
	}
	// #592: resolve --project_key_regexp now that source URL/token are
	// known to be valid, same ordering cmd/extract.go uses for its own
	// --project_key_regexp.
	if err := resolveSyncIssuesProjectKeyRegexp(cmd.Context(), &cfg); err != nil {
		return err
	}
	warnIfInsecure(cfg.insecure)
	// sync-issues's target is always SonarQube Cloud (#573).
	warnIfConcurrencyDeprecated(cfg.targetConcurrency)

	ctx := cmd.Context()

	if err := requireOrgMappingOrDefault(cfg.exportDir, cfg.defaultOrganization); err != nil {
		return err
	}

	printPhase(1, 3, "Extracting from "+sqServerName+"...")
	skipped, err := extract.RunExtract(ctx, extract.ExtractConfig{
		SourceOrganization: cfg.sourceOrganization,
		RepositoryOwnerMap: cfg.repositoryOwnerMap,
		URL:                cfg.sourceURL,
		Token:              cfg.sourceToken,
		ExportDirectory:    cfg.exportDir,
		ProjectKeys:        cfg.projectKeys,
		Concurrency:        cfg.sourceConcurrency,
		Timeout:            cfg.sourceTimeout,
		PEMFilePath:        cfg.pemFilePath,
		KeyFilePath:        cfg.keyFilePath,
		CertPassword:       cfg.certPassword,
		Insecure:           cfg.insecure,
		IncludeProjectData: true,
		Debug:              cfg.debug,
	})
	if err != nil {
		return fmt.Errorf("extract failed: %w", err)
	}
	warnSkippedProjects(skipped)

	printPhase(2, 3, "Building organization structure...")
	// regenerateStructure carries the operator's existing sonarcloud_org_key
	// mapping over (#664) instead of overwriting it, which is what lets a
	// sync-issues run reuse the mapping a previous migrate ran with (#701).
	if err := regenerateStructure(cfg.exportDir, cfg.defaultOrganization, time.Now()); err != nil {
		return fmt.Errorf("structure failed: %w", err)
	}

	printPhase(3, 3, "Syncing issues and hotspots to "+scCloudName+"...")
	summary, err := migrate.RunSyncIssues(ctx, migrate.SyncIssuesConfig{
		URL:                 cfg.targetURL,
		Token:               cfg.targetToken,
		EnterpriseKey:       cfg.enterpriseKey,
		ExportDirectory:     cfg.exportDir,
		Concurrency:         cfg.targetConcurrency,
		APIMaxRatePerMin:    cfg.targetAPIMaxRatePerMin,
		Timeout:             cfg.targetTimeout,
		ProjectKeyPattern:   cfg.projectKeyPattern,
		DefaultOrganization: cfg.defaultOrganization,
		ProjectKeys:         cfg.projectKeys,
		Debug:               cfg.debug,
		FastSync:            cfg.fastSync,
		MaxIssueComments:    cfg.maxIssueComments,
	})
	if err != nil {
		return fmt.Errorf("sync-issues failed: %w", err)
	}

	fmt.Printf("Projects synced: %d\n", summary.ProjectsSynced)
	fmt.Printf("Issues:   %d actionable, %d synced, %d skipped (ambiguous or not found)\n",
		summary.IssuesActionable, summary.IssuesSynced, summary.IssuesLineMismatch+summary.IssuesNotFound)
	fmt.Printf("Hotspots: %d actionable, %d synced, %d acknowledged (not state-synced), %d skipped (ambiguous or not found)\n",
		summary.HotspotsActionable, summary.HotspotsSynced, summary.HotspotsAckDemoted, summary.HotspotsLineMismatch+summary.HotspotsNotFound)
	fmt.Println("Sync complete.")
	return nil
}
