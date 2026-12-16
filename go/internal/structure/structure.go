// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package structure

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
)

// RunStructure groups projects into organizations based on DevOps Bindings
// and Server URLs. Outputs organizations.csv and projects.csv.
// When defaultOrgKey is non-empty and only one SonarCloud org is configured,
// it pre-populates the sonarcloud_org_key column in organizations.csv.
func RunStructure(exportDirectory string, defaultOrgKey ...string) error {
	_, err := RunStructureCarryOver(exportDirectory, nil, defaultOrgKey...)
	return err
}

// RunStructureCarryOver is RunStructure that first copies the operator's
// sonarcloud_org_key values from carry (read with ReadCarriedKeys before the
// CSVs are regenerated) into the new rows, and returns what that achieved.
// A nil carry carries nothing.
func RunStructureCarryOver(exportDirectory string, carry *CarriedKeys, defaultOrgKey ...string) (CarryStats, error) {
	return runStructure(exportDirectory, carry, nil, defaultOrgKey...)
}

// RunStructureFiltered is RunStructure limited to the projects keep accepts.
// Project-scoped migrations (transfer) use it so organizations.csv and
// projects.csv — and, through projects.csv, every mapping RunMappings
// derives from it (gates, profiles, templates, groups) — describe only the
// projects being migrated. Without it, an export directory reused across
// runs contributes every project from its earlier extracts: structure reads
// the merged extract view (the latest full extract plus every newer partial
// one), not just the latest run.
func RunStructureFiltered(exportDirectory string, keep ProjectFilter, defaultOrgKey ...string) error {
	_, err := runStructure(exportDirectory, nil, keep, defaultOrgKey...)
	return err
}

func runStructure(exportDirectory string, carry *CarriedKeys, keep ProjectFilter, defaultOrgKey ...string) (CarryStats, error) {
	mapping, err := GetUniqueExtracts(exportDirectory)
	if err != nil {
		return CarryStats{}, fmt.Errorf("scanning extracts: %w", err)
	}
	if len(mapping) == 0 {
		return CarryStats{}, fmt.Errorf("no extracts found in %s", exportDirectory)
	}

	bindings, projects := MapProjectStructureFiltered(exportDirectory, mapping, keep)
	organizations := MapOrganizationStructure(bindings, defaultOrgKey...)
	stats := carry.Apply(organizations, projects)
	organizations = carry.ExtendOrganizations(organizations, &stats)

	if err := ExportCSV(exportDirectory, "organizations", organizations); err != nil {
		return stats, fmt.Errorf("exporting organizations.csv: %w", err)
	}
	if err := ExportCSV(exportDirectory, "projects", projects); err != nil {
		return stats, fmt.Errorf("exporting projects.csv: %w", err)
	}

	shared := 0
	for _, p := range projects {
		if p.SharedRepoBinding {
			shared++
		}
	}

	if shared > 0 {
		fmt.Printf("Structure complete: %d organizations, %d projects (%d share a repo binding without monorepo enabled — see shared_repo_binding column in projects.csv)\n",
			len(organizations), len(projects), shared)
	} else {
		fmt.Printf("Structure complete: %d organizations, %d projects\n", len(organizations), len(projects))
	}
	return stats, nil
}

// RunMappings maps groups, permission templates, quality profiles, quality gates,
// and portfolios to relevant organizations. Outputs CSVs for each entity type.
func RunMappings(exportDirectory string) error {
	return runMappings(exportDirectory, true)
}

// RunMappingsRegenerate is RunMappings that always rewrites every mapping
// CSV, even when the regenerated list is empty. RunMappings keeps a
// non-empty CSV whose regenerated list is empty (#664), because after an
// extract limited by --objects the data lives in an earlier extract outside
// the merged set. A run that extracts every category, like transfer, has no
// such gap — an empty list is the real answer — and keeping the old file
// would carry an earlier run's gates, profiles, templates or groups into
// this one.
//
// Only call it from a flow that extracts every category. It applies to all
// mapping CSVs at once, so a flow that extracts only some categories would
// lose the #664 protection for the others.
func RunMappingsRegenerate(exportDirectory string) error {
	return runMappings(exportDirectory, false)
}

func runMappings(exportDirectory string, keepEmptyExisting bool) error {
	mapping, err := GetUniqueExtracts(exportDirectory)
	if err != nil {
		return fmt.Errorf("scanning extracts: %w", err)
	}
	if len(mapping) == 0 {
		return fmt.Errorf("no extracts found in %s", exportDirectory)
	}

	// Load projects from CSV (output of structure command).
	projectRows, err := LoadCSV(exportDirectory, "projects.csv")
	if err != nil {
		return fmt.Errorf("loading projects.csv: %w", err)
	}
	if len(projectRows) == 0 {
		return fmt.Errorf("no projects found — run 'structure' command first")
	}

	// Build project → org mapping.
	projectOrgMapping := make(map[string]string, len(projectRows))
	for _, p := range projectRows {
		serverURL, _ := p["server_url"].(string)
		key, _ := p["key"].(string)
		orgKey, _ := p["sonarqube_org_key"].(string)
		if serverURL != "" && key != "" && orgKey != "" {
			projectOrgMapping[serverURL+key] = orgKey
		}
	}

	templates := MapTemplates(projectOrgMapping, mapping, exportDirectory)
	profiles := MapProfiles(projectOrgMapping, mapping, exportDirectory)
	gates := MapGates(projectOrgMapping, mapping, exportDirectory)
	portfolios := MapPortfolios(exportDirectory, mapping)
	groups := MapGroups(projectOrgMapping, mapping, profiles, templates, exportDirectory)

	exports := map[string]any{
		"templates":  templates,
		"profiles":   profiles,
		"gates":      gates,
		"portfolios": portfolios,
		"groups":     groups,
	}
	for name, data := range exports {
		if keepEmptyExisting && keepExistingCSV(exportDirectory, name, data) {
			continue
		}
		if err := ExportCSV(exportDirectory, name, data); err != nil {
			return fmt.Errorf("exporting %s.csv: %w", name, err)
		}
	}

	fmt.Printf("Mappings complete: %d templates, %d profiles, %d gates, %d portfolios, %d groups\n",
		len(templates), len(profiles), len(gates), len(portfolios), len(groups))
	return nil
}

// keepExistingCSV reports whether the CSV for name must be left alone: the
// regenerated list is empty (the data lives in an earlier extract that is
// not part of the merged set, e.g. after a projects-only extract) while the
// file on disk already has content (#664). Overwriting it would erase it.
func keepExistingCSV(dir, name string, data any) bool {
	if rv := reflect.ValueOf(data); rv.Kind() != reflect.Slice || rv.Len() != 0 {
		return false
	}
	path := filepath.Join(dir, name+".csv")
	info, err := os.Stat(path)
	if err != nil || info.Size() == 0 {
		return false
	}
	slog.Info("nothing extracted for this mapping; keeping the existing CSV", "file", path)
	return true
}
