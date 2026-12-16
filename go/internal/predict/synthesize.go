// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

// Package predict produces a migration summary PDF before any migrate
// step has run. It synthesises the JSONL outputs the summary pipeline
// expects (generate*Mappings + create* + addGateConditions.notes) from
// the user-edited mapping CSVs and the extract data, then hands the
// resulting "predictive" run directory to summary.RenderPDF.
//
// Two classes of outcomes from a real migrate run cannot be predicted
// and are excluded from the predictive report (#235):
//   - SQC API errors / rate-limiting (no requests.log → no Failed bucket).
//   - Global settings — discovery of SQC-supported settings is dynamic.
package predict

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// skippedOrgSentinel mirrors migrate.skippedOrgSentinel: a row whose
// sonarcloud_org_key is empty or "SKIPPED" is excluded from the
// synthesized create-task outputs (same rule the real migrate uses).
const skippedOrgSentinel = "SKIPPED"

func shouldSkipOrg(orgKey string) bool {
	return orgKey == "" || orgKey == skippedOrgSentinel
}

// createTaskDef describes how to synthesise one create* task output
// from its upstream mapping task.
type createTaskDef struct {
	MappingsTask string // generate*Mappings task
	CSVFile      string // CSV at exportDir root that the mappings task converts
	OutputTask   string // create* task whose JSONL we synthesise
	IDField      string // synthetic id field name (cloud_gate_id, cloud_project_key, ...)
	NameField    string // entity name field on the mapping row (default "name")

	// PerProjectOrg marks the one CSV whose rows may override the
	// organizations.csv join with their own sonarcloud_org_key cell
	// (#612). Only projects.csv carries that column.
	PerProjectOrg bool
}

// createTasks mirrors the relevant rows from summary.sectionDefs but in
// the predict-package perspective: each entry describes the upstream
// mapping JSONL and the create-task JSONL to fabricate. Global Settings
// is omitted on purpose (#235).
var createTasks = []createTaskDef{
	{MappingsTask: "generateGateMappings", CSVFile: "gates.csv", OutputTask: "createGates", IDField: "cloud_gate_id"},
	{MappingsTask: "generateProfileMappings", CSVFile: "profiles.csv", OutputTask: "createProfiles", IDField: "cloud_profile_key"},
	{MappingsTask: "generateTemplateMappings", CSVFile: "templates.csv", OutputTask: "createPermissionTemplates", IDField: "cloud_template_id"},
	{MappingsTask: "generateGroupMappings", CSVFile: "groups.csv", OutputTask: "createGroups", IDField: "cloud_group_id"},
	{MappingsTask: "generatePortfolioMappings", CSVFile: "portfolios.csv", OutputTask: "createPortfolios", IDField: "cloud_portfolio_id"},
	{MappingsTask: "generateProjectMappings", CSVFile: structure.ProjectsCSVFileName, OutputTask: "createProjects", IDField: "cloud_project_key", NameField: "key", PerProjectOrg: true},
}

// BuildPredictiveRun synthesizes a predictive run directory under
// exportDir and returns its path. The directory contains:
//   - generate*Mappings JSONL (CSV → JSONL, joined to organizations.csv)
//   - create* JSONL with one synthetic row per non-skipped mapping
//   - addGateConditions.notes/ from the extract's getGateConditions data
//     run through the migrate metric-mapping table
//
// No HTTP calls are made; this is purely a local file synthesis. The
// caller hands the returned runDir to summary.GeneratePDFReport.
func BuildPredictiveRun(exportDir string) (string, error) {
	return BuildPredictiveRunWithOptions(exportDir, Options{})
}

// BuildPredictiveRunWithOptions is BuildPredictiveRun for a migration run with
// the given migrate settings. With UseSLB off (#655) the projects with
// reference-branch new code are tagged so the report suggests it; FastSync
// (#699) decides which hotspots count as synced.
func BuildPredictiveRunWithOptions(exportDir string, opts Options) (string, error) {
	if exportDir == "" {
		return "", fmt.Errorf("export directory is required")
	}

	// Sanity-check: at least one of the mapping CSVs must exist. Otherwise
	// the user hasn't run `structure` yet and a predictive report would
	// just be empty noise.
	atLeastOneCSV := false
	for _, ct := range createTasks {
		if _, err := os.Stat(filepath.Join(exportDir, ct.CSVFile)); err == nil {
			atLeastOneCSV = true
			break
		}
	}
	if !atLeastOneCSV {
		return "", fmt.Errorf("no mapping CSVs found under %s — run `extract` and `structure` first", exportDir)
	}

	runID := "predictive-" + time.Now().UTC().Format("2006-01-02T150405Z")
	runDir := filepath.Join(exportDir, runID)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return "", fmt.Errorf("creating predictive run directory: %w", err)
	}

	orgLookup, err := buildOrgKeyLookup(exportDir)
	if err != nil {
		return "", fmt.Errorf("loading organizations.csv: %w", err)
	}

	store := common.NewDataStore(runDir)

	if err := synthesizeMappingTasks(exportDir, store, orgLookup); err != nil {
		return "", err
	}

	// Extract-data-driven synthesizers all need the extract mapping. No
	// extract is not an error: the mapping CSVs above already carry a
	// usable report on their own.
	extractMapping, err := structure.GetUniqueExtracts(exportDir)
	if err == nil && len(extractMapping) > 0 {
		if err := synthesizeExtractDriven(exportDir, runDir, extractMapping, orgLookup, opts); err != nil {
			return "", err
		}
	}

	return runDir, nil
}

// synthesizeMappingTasks converts each mapping CSV to its generate*Mappings
// JSONL and synthesizes the matching create* task output. A missing CSV is
// tolerated: an operator need not populate every section of their migration.
func synthesizeMappingTasks(exportDir string, store *common.DataStore, orgLookup map[string]string) error {
	for _, ct := range createTasks {
		rows, err := structure.LoadCSV(exportDir, ct.CSVFile)
		if err != nil {
			return fmt.Errorf("loading %s: %w", ct.CSVFile, err)
		}
		if len(rows) == 0 {
			continue
		}
		// Predict-side dedup (#240): if the same entity (e.g. a QG
		// named "Backend QG" or a QP "Sonar way / Java" or a group
		// "developers") is mapped from several SonarQube Server orgs,
		// the predictive report should list it once with the
		// outcome for its non-skipped occurrence (Perfect, Near
		// Perfect, Partial, ...). Without this dedup, collectSkipped
		// would emit a Skipped row for every skipped-org occurrence
		// even when the entity already appears in Succeeded.
		rows = dedupeMappingRows(rows, ct, orgLookup)
		if err := writeMappingJSONL(store, ct.MappingsTask, rows, orgLookup, ct.PerProjectOrg); err != nil {
			return fmt.Errorf("synthesizing %s: %w", ct.MappingsTask, err)
		}
		if err := writeCreateJSONL(store, ct, rows, orgLookup); err != nil {
			return fmt.Errorf("synthesizing %s: %w", ct.OutputTask, err)
		}
	}
	return nil
}

// synthesizeExtractDriven runs the synthesizers that read the extract itself
// rather than a mapping CSV. Order matters for the last one only.
func synthesizeExtractDriven(exportDir, runDir string, extractMapping structure.ExtractMapping, orgLookup map[string]string, opts Options) error {
	if err := synthesizeAddGateConditionsNotes(exportDir, runDir, extractMapping, orgLookup); err != nil {
		return fmt.Errorf("synthesizing addGateConditions.notes: %w", err)
	}
	if err := synthesizeSetGlobalSettings(exportDir, runDir, extractMapping, orgLookup); err != nil {
		return fmt.Errorf("synthesizing setGlobalSettings: %w", err)
	}
	if err := synthesizeSetNewCodePeriods(exportDir, runDir, extractMapping, opts.UseSLB); err != nil {
		return fmt.Errorf("synthesizing setNewCodePeriods: %w", err)
	}
	if err := synthesizeAnalyzeProfileRulesNotes(exportDir, runDir, extractMapping); err != nil {
		return fmt.Errorf("synthesizing analyzeProfileRules: %w", err)
	}
	if err := synthesizeSyncHotspotMetadata(exportDir, runDir, extractMapping, opts.FastSync); err != nil {
		return fmt.Errorf("synthesizing syncHotspotMetadata: %w", err)
	}
	if err := synthesizeSyncIssueMetadata(exportDir, runDir, extractMapping); err != nil {
		return fmt.Errorf("synthesizing syncIssueMetadata: %w", err)
	}
	// #425 — predict which branches will migrate without their source
	// (purged on the source server). Must run after the createProjects
	// synthesis in synthesizeMappingTasks so it can join on the synthetic
	// cloud_project_key.
	if err := synthesizeBranchSourcePurged(exportDir, runDir, extractMapping); err != nil {
		return fmt.Errorf("synthesizing branch source-purged: %w", err)
	}
	return nil
}

// buildOrgKeyLookup reads organizations.csv and returns a map from
// sonarqube_org_key → sonarcloud_org_key. Mirrors what migrate does in
// helpers.go.
func buildOrgKeyLookup(exportDir string) (map[string]string, error) {
	rows, err := structure.LoadCSV(exportDir, orgCSVFileName)
	if err != nil {
		return nil, err
	}
	out := make(map[string]string, len(rows))
	for _, row := range rows {
		sqKey, _ := row["sonarqube_org_key"].(string)
		scKey, _ := row["sonarcloud_org_key"].(string)
		if sqKey != "" {
			out[sqKey] = scKey
		}
	}
	return out, nil
}

// enrichRowOrg sets a mapping row's sonarcloud_org_key from the
// organizations.csv lookup, mirroring migrate.loadCSVToJSONL so the
// predictive report lands each entity in the organization a real migrate
// would.
//
// perProjectOrg additionally honours the row's own sonarcloud_org_key cell
// as an override (#612). Unlike migrate, an override refused because the
// project is DevOps-bound is dropped without a WARN: BuildPredictiveRun has
// no logger and predictive-report makes no Cloud calls, so migrate and
// transfer remain the only places that log it. The resulting organization is
// identical either way.
func enrichRowOrg(row map[string]any, orgLookup map[string]string, perProjectOrg bool) {
	mapped, mappedFound := "", false
	if sqKey, ok := row["sonarqube_org_key"].(string); ok && sqKey != "" {
		mapped, mappedFound = orgLookup[sqKey]
	}
	if perProjectOrg {
		org, _ := structure.ResolveProjectOrg(row, mapped)
		row[structure.ProjectOrgColumn] = org
		return
	}
	if mappedFound {
		row["sonarcloud_org_key"] = mapped
	}
}

// dedupeMappingRows collapses CSV rows that describe the same entity
// across multiple source orgs into a single row per identity. When
// the same entity is mapped from N orgs and at least one of those orgs
// is non-skipped, the non-skipped row wins — that way the predictive
// report shows the entity once with its real outcome (Perfect, Near
// Perfect, Partial, ...) rather than also reporting it as Skipped for
// every other source org. If every occurrence is skipped, the first
// row wins and the entity surfaces once in the Skipped bucket.
//
// Identity is the value of ct.NameField (default "name"), plus the
// language field for Quality Profiles where "Sonar way" in Java vs JS
// are distinct entities. Rows missing the name/key field pass through
// unchanged so any quirks in upstream CSVs don't silently drop data.
func dedupeMappingRows(rows []map[string]any, ct createTaskDef, orgLookup map[string]string) []map[string]any {
	nameField := ct.NameField
	if nameField == "" {
		nameField = "name"
	}
	enrich := func(row map[string]any) {
		enrichRowOrg(row, orgLookup, ct.PerProjectOrg)
	}

	out := make([]map[string]any, 0, len(rows))
	indexByKey := make(map[string]int, len(rows))
	for _, row := range rows {
		enrich(row)
		name, _ := row[nameField].(string)
		if name == "" {
			out = append(out, row)
			continue
		}
		key := name
		if lang, ok := row["language"].(string); ok && lang != "" {
			key = lang + "/" + name
		}
		orgKey, _ := row["sonarcloud_org_key"].(string)
		skipped := shouldSkipOrg(orgKey)

		if idx, ok := indexByKey[key]; ok {
			existing, _ := out[idx]["sonarcloud_org_key"].(string)
			if shouldSkipOrg(existing) && !skipped {
				out[idx] = row
			}
			continue
		}
		indexByKey[key] = len(out)
		out = append(out, row)
	}
	return out
}

// writeMappingJSONL writes one JSONL row per CSV row, enriched with the
// sonarcloud_org_key looked up from organizations.csv. Mirrors
// migrate.loadCSVToJSONL.
func writeMappingJSONL(store *common.DataStore, taskName string, rows []map[string]any, orgLookup map[string]string, perProjectOrg bool) error {
	w, err := store.Writer(taskName)
	if err != nil {
		return err
	}
	out := make([]json.RawMessage, 0, len(rows))
	for _, row := range rows {
		enrichRowOrg(row, orgLookup, perProjectOrg)
		b, err := json.Marshal(row)
		if err != nil {
			continue
		}
		out = append(out, b)
	}
	return w.WriteChunk(out)
}

// writeCreateJSONL writes one synthetic create-task row per UNIQUE
// entity identity. #240 calls for "report the object only once for all
// organizations" — so even if a quality gate is migrated to N
// SonarQube Cloud orgs, the predictive report shows one row for it.
// The identity is the entity name (plus language for Quality Profiles,
// where two profiles can legitimately share a name across languages).
//
// The row carries:
//   - every field from the first mapping row encountered for that identity
//   - the synthetic cloud id (predict:<task>:<org>:<name>) under IDField
//     — the predictive renderer suppresses it (#240) but it stays in
//     the JSONL so summary's collectSucceeded dedup-by-composite-key
//     still has something stable to key on
//   - was_preexisting=false (a real migrate would discover this at runtime)
func writeCreateJSONL(store *common.DataStore, ct createTaskDef, rows []map[string]any, orgLookup map[string]string) error {
	w, err := store.Writer(ct.OutputTask)
	if err != nil {
		return err
	}
	nameField := ct.NameField
	if nameField == "" {
		nameField = "name"
	}
	out := make([]json.RawMessage, 0, len(rows))
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		// Enrich with sonarcloud_org_key (mirrors migrate behaviour).
		enrichRowOrg(row, orgLookup, ct.PerProjectOrg)
		orgKey, _ := row["sonarcloud_org_key"].(string)
		// Portfolios are enterprise-level on SQC — the mapping CSV has
		// no organization column, so the per-org skip check doesn't
		// apply. Every other section is org-scoped and we still need
		// to drop rows that map to a skipped/empty SQC org.
		if ct.OutputTask != "createPortfolios" && shouldSkipOrg(orgKey) {
			continue
		}
		name, _ := row[nameField].(string)
		if name == "" {
			continue
		}
		// Built-in groups (e.g. "sonar-users", replaced by SQC's
		// implicit "Members") are surfaced as Skipped by the summary
		// collector, not as Succeeded — leave them out of the
		// synthetic create-task output.
		if ct.OutputTask == "createGroups" && migrate.IsBuiltInGroup(name) {
			continue
		}
		// Dedup across SQC orgs by entity identity (#240). For Quality
		// Profiles, identity includes the language since "Sonar way"
		// in Java and "Sonar way" in JS are different profiles.
		dedupKey := name
		if lang, ok := row["language"].(string); ok && lang != "" {
			dedupKey = lang + "/" + name
		}
		if seen[dedupKey] {
			continue
		}
		seen[dedupKey] = true

		enriched := make(map[string]any, len(row)+2)
		for k, v := range row {
			enriched[k] = v
		}
		enriched[ct.IDField] = syntheticCloudID(ct.OutputTask, name, orgKey)
		enriched["was_preexisting"] = false
		b, err := json.Marshal(enriched)
		if err != nil {
			continue
		}
		out = append(out, b)
	}
	return w.WriteChunk(out)
}

// syntheticCloudID returns a stable placeholder cloud-side identifier
// for a predicted entity. The format is "predict:<task>:<org>:<name>"
// — distinguishable from a real cloud id at a glance, deterministic so
// the summary collector dedupes the same entity across source orgs.
func syntheticCloudID(outputTask, name, orgKey string) string {
	return "predict:" + outputTask + ":" + orgKey + ":" + name
}
