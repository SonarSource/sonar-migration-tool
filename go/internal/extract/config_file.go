// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"fmt"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// configFileShape is the union of the four documented config-file
// formats for the extract command (issue #158, #266):
//
//   - examples/config-extract.example.json — flat top-level keys
//   - examples/config.example.json         — "extract" sub-object
//   - examples/migration-config.example.json — "sonarqube" + "settings"
//     sub-objects (the SonarCloud-side blocks are ignored by extract)
//   - examples/config.unified.example.json — top-level
//     concurrency/timeout/export_directory + "source"/"target"
//     sub-objects (#266 unified shape)
//
// Detection at parse time:
//   - source or target present -> shape 4 (unified)
//   - sonarqube present        -> shape 3 (side-sectioned)
//   - extract present          -> shape 2 (command-sectioned)
//   - else                     -> shape 1 (flat)
type configFileShape struct {
	// Shape 1 (flat) fields. Reused inside Shape 2's "extract" object.
	URL                      string `json:"url"`
	Token                    string `json:"token"`
	ExportDirectory          string `json:"export_directory"`
	ExtractType              string `json:"extract_type"`
	PEMFilePath              string `json:"pem_file_path"`
	KeyFilePath              string `json:"key_file_path"`
	CertPassword             string `json:"cert_password"`
	Insecure                 bool   `json:"insecure"` // #586
	Concurrency              int    `json:"concurrency"`
	Timeout                  int    `json:"timeout"`
	ExtractID                string `json:"extract_id"`
	TargetTask               string `json:"target_task"`
	SkipProjectDataMigration bool   `json:"skip_project_data_migration"`
	SkipIssueSync            bool   `json:"skip_issue_sync"` // #398
	// Objects and ProjectKey are always read from the top level of the
	// config file regardless of shape (#536: the issue documents "objects"
	// as settable "at global level"). For shape 2 (command-sectioned),
	// toExtractConfig recurses into s.Extract.toExtractConfig() for
	// everything else, which would only see a NESTED "extract.objects" /
	// "extract.project_key" (same struct type, reused) — so that branch
	// explicitly re-applies the outer-level values afterward, letting the
	// global value win but still falling back to the command-scoped one.
	Objects    []string `json:"objects"`
	ProjectKey string   `json:"project_key"`
	// ProjectKeyRegexp is the top-level "project_key_regexp" value, the
	// replacement for the deprecated ProjectKey/"project_key" (#592) — it
	// was always a regexp, never a literal single key. In the unified
	// shape (4), source.project_key_regexp wins when both are set — see
	// unifiedSourceBlock. common.ResolveDeprecatedProjectKey combines
	// this with ProjectKey wherever both are read.
	ProjectKeyRegexp string `json:"project_key_regexp"`
	// BranchRegexp is the top-level "branch_regexp" value. In the unified
	// shape (4), source.branch_regexp wins when both are set — see
	// unifiedSourceBlock. #582.
	BranchRegexp string `json:"branch_regexp"`
	// ExcludeBranches is the top-level "exclude_branches" value, the same field
	// migrate reads: glob patterns for non-main branches that get no per-branch
	// data. In the unified shape (4), source.exclude_branches wins when both
	// are set.
	ExcludeBranches []string `json:"exclude_branches"`
	// MaxNumberOfBranches is the top-level "max_number_of_branches" value, the
	// same field migrate reads (#716). In the unified shape (4), target, else
	// source, else this value wins.
	MaxNumberOfBranches int `json:"max_number_of_branches"`
	// PortfolioKeyRegexp / PortfolioNameRegexp are the top-level
	// "portfolio_key_regexp" / "portfolio_name_regexp" values. In the unified
	// shape (4), the source.* equivalents win when set — see
	// unifiedSourceBlock. Mutually exclusive on the final resolved pair
	// (checked by the caller after CLI flags are applied). #666.
	PortfolioKeyRegexp  string `json:"portfolio_key_regexp"`
	PortfolioNameRegexp string `json:"portfolio_name_regexp"`
	// GroupNameRegexp is the top-level "group_name_regexp" value. In the
	// unified shape (4), source.group_name_regexp wins when both are set.
	// #669.
	GroupNameRegexp string `json:"group_name_regexp"`
	// PermissionTemplateRegexp is the top-level "permission_template_regexp"
	// value (alias "pt_regexp"). In the unified shape,
	// source.permission_template_regexp wins when both are set. #665.
	PermissionTemplateRegexp string `json:"permission_template_regexp"`
	PTRegexp                 string `json:"pt_regexp"`
	// MigrateHistory / HistoryMaxPoints / HistoryMinIntervalDays — see
	// ExtractConfig doc comments. #554. Top-level only: like
	// skip_project_data_migration / skip_issue_sync, this is a plain bool
	// with no per-shape nesting.
	MigrateHistory   bool `json:"migrate_history"`
	HistoryMaxPoints int  `json:"history_max_points"`
	// Pointer, unlike HistoryMaxPoints: 0 is a legal explicit value here
	// ("no spacing rule"), so absent and 0 must stay distinguishable.
	HistoryMinIntervalDays *int `json:"history_min_interval_days"`
	// BranchAnalyzedAfter is the top-level branch_analyzed_after value
	// (#583). In the unified shape it's the fallback used when the
	// "source" block doesn't override it (see unifiedSourceBlock).
	BranchAnalyzedAfter string `json:"branch_analyzed_after"`

	// Shape 2 (command-sectioned).
	Extract *configFileShape `json:"extract"`
	// Migrate is read only for its max_number_of_branches: in a
	// command-sectioned config it applies to extract too when the "extract"
	// section sets none, so both commands use the same limit (#716).
	Migrate *struct {
		MaxNumberOfBranches int `json:"max_number_of_branches"`
	} `json:"migrate"`

	// Shape 3 (side-sectioned). The SonarCloud side of
	// migration-config.example.json is ignored — extract only consumes
	// the SonarQube-side credentials and shared settings block.
	SonarQube *sonarQubeBlock `json:"sonarqube"`
	Settings  *settingsBlock  `json:"settings"`

	// Shape 4 (unified, #266). Extract pulls from the "source" block,
	// with top-level concurrency / timeout / export_directory as
	// defaults. The "target" block exists in this shape for migrate
	// but is ignored by extract.
	Source *unifiedSourceBlock `json:"source"`
	Target *unifiedTargetBlock `json:"target"`
}

// unifiedSourceBlock mirrors the "source" sub-object documented in
// #266. The enterprise_key / organization_key / edition / run_id
// fields are accepted but currently ignored — they're provisional for
// future SQC-to-SQC migration work.
type unifiedSourceBlock struct {
	URL             string `json:"url"`
	Token           string `json:"token"`
	ExtractType     string `json:"extract_type"`
	Concurrency     int    `json:"concurrency"`
	Timeout         int    `json:"timeout"`
	PEMFilePath     string `json:"pem_file_path"`
	KeyFilePath     string `json:"key_file_path"`
	CertPassword    string `json:"cert_password"`
	Insecure        bool   `json:"insecure"` // #586
	TargetTask      string `json:"target_task"`
	ExtractID       string `json:"extract_id"`
	EnterpriseKey   string `json:"enterprise_key"`   // provisional, ignored
	OrganizationKey string `json:"organization_key"` // provisional, ignored
	Edition         string `json:"edition"`          // provisional, ignored
	RunID           string `json:"run_id"`           // ignored by extract
	// BranchRegexp, when set, overrides the top-level "branch_regexp" for
	// this source. #582.
	BranchRegexp string `json:"branch_regexp"`
	// ExcludeBranches, when set, overrides the top-level "exclude_branches" for
	// this source.
	ExcludeBranches []string `json:"exclude_branches"`
	// MaxNumberOfBranches, when set, overrides the top-level value for this
	// source (#716).
	MaxNumberOfBranches int `json:"max_number_of_branches"`
	// PortfolioKeyRegexp / PortfolioNameRegexp, when either is set, override
	// the top-level pair for this source (the pair is taken from here as a
	// whole, so a source key regexp is not falsely in conflict with a
	// top-level name regexp). #666.
	PortfolioKeyRegexp  string `json:"portfolio_key_regexp"`
	PortfolioNameRegexp string `json:"portfolio_name_regexp"`
	// GroupNameRegexp, when set, overrides the top-level
	// "group_name_regexp" for this source. #669.
	GroupNameRegexp string `json:"group_name_regexp"`
	// ProjectKeyRegexp, when set, overrides the top-level
	// "project_key_regexp" for this source. #592.
	ProjectKeyRegexp string `json:"project_key_regexp"`
	// PermissionTemplateRegexp (alias PTRegexp), when set, overrides the
	// top-level "permission_template_regexp" for this source. #665.
	PermissionTemplateRegexp string `json:"permission_template_regexp"`
	PTRegexp                 string `json:"pt_regexp"`
	// BranchAnalyzedAfter, when present (even as an explicit empty string),
	// overrides the top-level branch_analyzed_after for extract only
	// (#583). nil means "not set here" — fall through to the top-level
	// value. This is why it's a pointer, unlike the plain-string fields
	// above: a phase must be able to explicitly clear a top-level filter.
	BranchAnalyzedAfter *string `json:"branch_analyzed_after"`
}

// unifiedTargetBlock mirrors the "target" sub-object documented in
// #266. Lives here so the unified shape parses successfully for the
// extract command. Extract ignores the block, except exclude_branches.
type unifiedTargetBlock struct {
	URL             string `json:"url"`
	Token           string `json:"token"`
	EnterpriseKey   string `json:"enterprise_key"`
	Edition         string `json:"edition"`
	Concurrency     int    `json:"concurrency"`
	Timeout         int    `json:"timeout"`
	RunID           string `json:"run_id"`
	TargetTask      string `json:"target_task"`
	OrganizationKey string `json:"organization_key"` // provisional, ignored
	// ExcludeBranches is read by extract too: extract applies migrate's
	// branch cap after the exclusions, so it has to see the patterns migrate
	// uses. See common.ResolveExcludeBranches.
	ExcludeBranches []string `json:"exclude_branches"`
	// MaxNumberOfBranches is read by extract too: it applies migrate's branch
	// limit. See common.ResolveMaxNumberOfBranchesConfig (#716).
	MaxNumberOfBranches int `json:"max_number_of_branches"`
}

type sonarQubeBlock struct {
	URL   string `json:"url"`
	Token string `json:"token"`
}

type settingsBlock struct {
	ExportDirectory string `json:"export_directory"`
	Concurrency     int    `json:"concurrency"`
	Timeout         int    `json:"timeout"`
	// MaxNumberOfBranches is read by extract too, so a side-sectioned config
	// whose settings block sets the limit gives extract and migrate the same
	// value (#716).
	MaxNumberOfBranches int `json:"max_number_of_branches"`
}

func parseConfigFile(path string) (configFileShape, error) {
	return common.ParseJSONConfigFile[configFileShape](path)
}

// applyHistoryTo copies the three #554 history settings onto cfg. Extracted
// from toExtractConfig because every shape branch needs the identical block,
// and the nil check for HistoryMinIntervalDays — absent must stay
// distinguishable from an explicit 0 — is easy to get subtly wrong three
// times over.
func (s configFileShape) applyHistoryTo(cfg *ExtractConfig) {
	cfg.MigrateHistory = s.MigrateHistory
	cfg.HistoryMaxPoints = s.HistoryMaxPoints
	if s.HistoryMinIntervalDays != nil {
		cfg.HistoryMinIntervalDays = *s.HistoryMinIntervalDays
	}
}

// resolveBranchAnalyzedAfter mirrors resolveMigrateHistory/resolveFastSync
// (in the migrate package) for the branch_analyzed_after string (#583): the
// source block's value wins when explicitly present (even if empty,
// meaning "no filter for extract"), else the top-level value, else "" (no
// filter, current behavior).
func resolveBranchAnalyzedAfter(phase *string, top string) string {
	if phase != nil {
		return *phase
	}
	return top
}

// resolvePortfolioRegexps returns the portfolio key/name regexp pair for the
// unified shape: source.* when it sets either one, else the top-level pair.
// Resolving the pair as a whole keeps a source-level key regexp from being
// falsely in conflict with a top-level name regexp. #666.
func (s configFileShape) resolvePortfolioRegexps() (key, name string) {
	if s.Source != nil && (s.Source.PortfolioKeyRegexp != "" || s.Source.PortfolioNameRegexp != "") {
		return s.Source.PortfolioKeyRegexp, s.Source.PortfolioNameRegexp
	}
	return s.PortfolioKeyRegexp, s.PortfolioNameRegexp
}

func (s configFileShape) toExtractConfig() ExtractConfig {
	var cfg ExtractConfig
	// Start the spacing at the "caller said nothing" sentinel so an absent
	// history_min_interval_days resolves through applyDefaults (now also 0)
	// the same as an explicit 0. Every shape branch below overwrites it only
	// when the key was actually present in the JSON.
	cfg.HistoryMinIntervalDays = HistoryUnset
	switch {
	case s.Source != nil || s.Target != nil:
		s.applyUnifiedShapeTo(&cfg)
	case s.SonarQube != nil:
		s.applyLegacySonarQubeShapeTo(&cfg)
	case s.Extract != nil:
		s.applySectionedShapeTo(&cfg)
	default:
		s.applyFlatShapeTo(&cfg)
	}
	return cfg
}

// applyUnifiedShapeTo populates cfg from the #266 unified "source"/"target"
// shape. Extract pulls from the "source" sub-object; top-level concurrency /
// timeout / export_directory supply defaults. The "target" sub-object is
// ignored.
// unifiedMaxNumberOfBranches returns the source and target
// max_number_of_branches of the unified shape, 0 for an absent block.
func (s configFileShape) unifiedMaxNumberOfBranches() (source, target int) {
	if s.Source != nil {
		source = s.Source.MaxNumberOfBranches
	}
	if s.Target != nil {
		target = s.Target.MaxNumberOfBranches
	}
	return source, target
}

// unifiedExcludeBranches returns the source and target exclude_branches of the
// unified shape, nil for a block that is absent.
func (s configFileShape) unifiedExcludeBranches() (source, target []string) {
	if s.Source != nil {
		source = s.Source.ExcludeBranches
	}
	if s.Target != nil {
		target = s.Target.ExcludeBranches
	}
	return source, target
}

func (s configFileShape) applyUnifiedShapeTo(cfg *ExtractConfig) {
	if s.Source != nil {
		cfg.URL = s.Source.URL
		cfg.Token = s.Source.Token
		cfg.ExtractType = s.Source.ExtractType
		cfg.PEMFilePath = s.Source.PEMFilePath
		cfg.KeyFilePath = s.Source.KeyFilePath
		cfg.CertPassword = s.Source.CertPassword
		cfg.Insecure = s.Source.Insecure
		cfg.TargetTask = s.Source.TargetTask
		cfg.ExtractID = s.Source.ExtractID
		cfg.Concurrency = s.Source.Concurrency
		cfg.Timeout = s.Source.Timeout
	}
	// Fall back to top-level for concurrency / timeout when the
	// source block didn't override.
	if cfg.Concurrency == 0 {
		cfg.Concurrency = s.Concurrency
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = s.Timeout
	}
	cfg.ExportDirectory = s.ExportDirectory
	// #303: top-level skip_project_data_migration drives whether
	// the extract pulls issue / source / SCM-blame data.
	cfg.SkipProjectDataMigration = s.SkipProjectDataMigration
	cfg.SkipIssueSync = s.SkipIssueSync
	cfg.objectsRaw = s.Objects
	// #592: source.project_key_regexp wins over the top-level
	// project_key_regexp, which in turn wins over the deprecated
	// project_key (top-level only — it never had a source override).
	var sourceProjectKeyRegexp string
	if s.Source != nil {
		sourceProjectKeyRegexp = s.Source.ProjectKeyRegexp
	}
	cfg.ProjectKey = common.ResolveDeprecatedProjectKey(s.ProjectKey, common.FirstNonEmpty(sourceProjectKeyRegexp, s.ProjectKeyRegexp))
	// #582: source.branch_regexp wins, else the top-level field.
	var sourceBranchRegexp string
	if s.Source != nil {
		sourceBranchRegexp = s.Source.BranchRegexp
	}
	cfg.BranchRegexp = common.FirstNonEmpty(sourceBranchRegexp, s.BranchRegexp)
	src, tgt := s.unifiedExcludeBranches()
	cfg.ExcludeBranches = common.ResolveExcludeBranches(src, tgt, s.ExcludeBranches)
	srcMax, tgtMax := s.unifiedMaxNumberOfBranches()
	cfg.MaxNumberOfBranches = common.ResolveMaxNumberOfBranchesConfig(srcMax, tgtMax, s.MaxNumberOfBranches)
	// #666: source.portfolio_*_regexp wins over the top-level pair.
	cfg.PortfolioKeyRegexp, cfg.PortfolioNameRegexp = s.resolvePortfolioRegexps()
	// #669: source.group_name_regexp wins, else the top-level field.
	var sourceGroupNameRegexp string
	if s.Source != nil {
		sourceGroupNameRegexp = s.Source.GroupNameRegexp
	}
	cfg.GroupNameRegexp = common.FirstNonEmpty(sourceGroupNameRegexp, s.GroupNameRegexp)
	// #665: source.permission_template_regexp wins, else the top-level field.
	var sourcePT string
	if s.Source != nil {
		sourcePT = s.Source.ptRegexp()
	}
	cfg.PermissionTemplateRegexp = common.FirstNonEmpty(sourcePT, s.ptRegexp())
	var sourceBranchAnalyzedAfter *string
	if s.Source != nil {
		sourceBranchAnalyzedAfter = s.Source.BranchAnalyzedAfter
	}
	cfg.BranchAnalyzedAfter = resolveBranchAnalyzedAfter(sourceBranchAnalyzedAfter, s.BranchAnalyzedAfter)
	s.applyHistoryTo(cfg)
}

// applyLegacySonarQubeShapeTo populates cfg from the legacy "sonarqube"
// sub-object shape.
func (s configFileShape) applyLegacySonarQubeShapeTo(cfg *ExtractConfig) {
	cfg.URL = s.SonarQube.URL
	cfg.Token = s.SonarQube.Token
	if s.Settings != nil {
		cfg.ExportDirectory = s.Settings.ExportDirectory
		cfg.Concurrency = s.Settings.Concurrency
		cfg.Timeout = s.Settings.Timeout
		cfg.MaxNumberOfBranches = s.Settings.MaxNumberOfBranches
	}
	cfg.SkipProjectDataMigration = s.SkipProjectDataMigration
	cfg.SkipIssueSync = s.SkipIssueSync
	cfg.objectsRaw = s.Objects
	cfg.ProjectKey = common.ResolveDeprecatedProjectKey(s.ProjectKey, s.ProjectKeyRegexp)
	cfg.BranchRegexp = s.BranchRegexp
	cfg.ExcludeBranches = s.ExcludeBranches
	if s.MaxNumberOfBranches != 0 {
		cfg.MaxNumberOfBranches = s.MaxNumberOfBranches
	}
	cfg.PortfolioKeyRegexp = s.PortfolioKeyRegexp
	cfg.PortfolioNameRegexp = s.PortfolioNameRegexp
	cfg.GroupNameRegexp = s.GroupNameRegexp
	cfg.PermissionTemplateRegexp = s.ptRegexp()
	cfg.BranchAnalyzedAfter = s.BranchAnalyzedAfter
	s.applyHistoryTo(cfg)
}

// ptRegexp returns the source block's permission_template_regexp value,
// falling back to its pt_regexp alias. #665.
func (b unifiedSourceBlock) ptRegexp() string {
	return common.FirstNonEmpty(b.PermissionTemplateRegexp, b.PTRegexp)
}

// ptRegexp returns the permission_template_regexp value, falling back to its
// pt_regexp alias. #665.
func (s configFileShape) ptRegexp() string {
	return common.FirstNonEmpty(s.PermissionTemplateRegexp, s.PTRegexp)
}

// applySectionedShapeTo populates cfg from the command-sectioned "extract"
// sub-object shape. #536: "objects" / "project_key" set at the outermost
// (global) level of a command-sectioned config win over the same fields
// nested inside "extract" — but fall back to the nested value (already
// captured by the recursive call) when the outer level didn't set them.
func (s configFileShape) applySectionedShapeTo(cfg *ExtractConfig) {
	*cfg = s.Extract.toExtractConfig()
	if len(s.Objects) > 0 {
		cfg.objectsRaw = s.Objects
	}
	if outer := common.ResolveDeprecatedProjectKey(s.ProjectKey, s.ProjectKeyRegexp); outer != "" {
		cfg.ProjectKey = outer
	}
	if s.BranchRegexp != "" {
		cfg.BranchRegexp = s.BranchRegexp
	}
	if len(s.ExcludeBranches) > 0 {
		cfg.ExcludeBranches = s.ExcludeBranches
	}
	if s.MaxNumberOfBranches != 0 {
		cfg.MaxNumberOfBranches = s.MaxNumberOfBranches
	} else if cfg.MaxNumberOfBranches == 0 && s.Migrate != nil {
		cfg.MaxNumberOfBranches = s.Migrate.MaxNumberOfBranches
	}
	// #666: an outer pair wins as a whole over the nested one.
	if s.PortfolioKeyRegexp != "" || s.PortfolioNameRegexp != "" {
		cfg.PortfolioKeyRegexp = s.PortfolioKeyRegexp
		cfg.PortfolioNameRegexp = s.PortfolioNameRegexp
	}
	if s.GroupNameRegexp != "" {
		cfg.GroupNameRegexp = s.GroupNameRegexp
	}
	if pt := s.ptRegexp(); pt != "" {
		cfg.PermissionTemplateRegexp = pt
	}
	if s.BranchAnalyzedAfter != "" {
		cfg.BranchAnalyzedAfter = s.BranchAnalyzedAfter
	}
}

// applyFlatShapeTo populates cfg from the original flat (pre-#266) shape.
func (s configFileShape) applyFlatShapeTo(cfg *ExtractConfig) {
	cfg.URL = s.URL
	cfg.Token = s.Token
	cfg.ExportDirectory = s.ExportDirectory
	cfg.ExtractType = s.ExtractType
	cfg.PEMFilePath = s.PEMFilePath
	cfg.KeyFilePath = s.KeyFilePath
	cfg.CertPassword = s.CertPassword
	cfg.Insecure = s.Insecure
	cfg.Concurrency = s.Concurrency
	cfg.Timeout = s.Timeout
	cfg.ExtractID = s.ExtractID
	cfg.TargetTask = s.TargetTask
	cfg.SkipProjectDataMigration = s.SkipProjectDataMigration
	cfg.SkipIssueSync = s.SkipIssueSync
	cfg.objectsRaw = s.Objects
	cfg.ProjectKey = common.ResolveDeprecatedProjectKey(s.ProjectKey, s.ProjectKeyRegexp)
	cfg.BranchRegexp = s.BranchRegexp
	cfg.ExcludeBranches = s.ExcludeBranches
	cfg.MaxNumberOfBranches = s.MaxNumberOfBranches
	cfg.PortfolioKeyRegexp = s.PortfolioKeyRegexp
	cfg.PortfolioNameRegexp = s.PortfolioNameRegexp
	cfg.GroupNameRegexp = s.GroupNameRegexp
	cfg.PermissionTemplateRegexp = s.ptRegexp()
	cfg.BranchAnalyzedAfter = s.BranchAnalyzedAfter
	s.applyHistoryTo(cfg)
}

// LoadExtractConfigFile parses a JSON config file in any of the four
// documented shapes and returns the populated ExtractConfig. The
// config-file "objects" array (any shape) is validated and resolved into
// ExtractConfig.Objects here — the single place --objects values get
// parsed, whether they come from this file or, via cmd/extract.go, the
// --objects CLI flag (#536).
func LoadExtractConfigFile(path string) (ExtractConfig, error) {
	return LoadExtractConfigFileOverridingBranchLimit(path, false)
}

// LoadExtractConfigFileOverridingBranchLimit is LoadExtractConfigFile for a
// caller whose command line sets --max_number_of_branches: that flag decides
// the limit, so differing source/target values in the file are not a conflict
// (#716).
func LoadExtractConfigFileOverridingBranchLimit(path string, limitOverridden bool) (ExtractConfig, error) {
	shape, err := parseConfigFile(path)
	if err != nil {
		return ExtractConfig{}, err
	}
	if err := common.ExcludeBranchesConflict(shape.unifiedExcludeBranches()); err != nil {
		return ExtractConfig{}, fmt.Errorf("config file %s: %w", path, err)
	}
	if err := common.MaxNumberOfBranchesConflict(shape.unifiedMaxNumberOfBranches()); err != nil && !limitOverridden {
		return ExtractConfig{}, fmt.Errorf("config file %s: %w", path, err)
	}
	cfg := shape.toExtractConfig()
	objects, err := common.ParseObjects(cfg.objectsRaw)
	if err != nil {
		return ExtractConfig{}, fmt.Errorf("config file %s: %w", path, err)
	}
	cfg.Objects = objects
	cfg.objectsRaw = nil
	return cfg, nil
}
