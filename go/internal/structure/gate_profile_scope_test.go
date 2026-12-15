// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package structure

import (
	"path/filepath"
	"sort"
	"testing"
)

// Gate and profile scoping for project-scoped migrations (transfer, or
// extract --project_key_regexp). An extract limited to some projects still
// extracts every gate and profile on the server, so it is structure's
// mapping step that decides which ones reach gates.csv / profiles.csv — and
// therefore which ones migrate creates on SonarQube Cloud.

const (
	scopeGateUsed    = "Gate Used"
	scopeGateUnused  = "Gate Unused"
	scopeGateDefault = "Gate Default"
	scopeGateOther   = "Gate Other Project"

	scopeProfUsed    = "Java Used"
	scopeProfParent  = "Java Parent"
	scopeProfUnused  = "Java Unused"
	scopeProfDefault = "Python Default"
	scopeProfOther   = "Java Other Project"
)

// scopeProject is one project in a scoping fixture: its key, the gate it
// uses, and the profile keys it uses.
type scopeProject struct {
	key      string
	gate     string
	profiles []string
}

// writeScopeExtract writes one extract run holding the given projects plus
// the server's full gate and profile inventory, the way a project-filtered
// extract does: projects are filtered, gates and profiles are not.
func writeScopeExtract(t *testing.T, dir, id string, meta map[string]any, projects []scopeProject) {
	t.Helper()
	run := filepath.Join(dir, id)
	meta["url"] = testSQURL
	meta["edition"] = "enterprise"
	writeTestJSON(t, filepath.Join(run, "extract.json"), meta)

	var details []map[string]any
	for _, p := range projects {
		var profs []map[string]any
		for _, k := range p.profiles {
			profs = append(profs, map[string]any{"key": k, "language": "java"})
		}
		details = append(details, map[string]any{
			"key": p.key, "name": p.key, "projectKey": p.key, "branch": "main",
			"qualityGate": map[string]any{"name": p.gate}, "qualityProfiles": profs,
			"serverUrl": testSQURL,
		})
	}
	writeTestJSONL(t, filepath.Join(run, "getProjectDetails"), details)

	writeTestJSONL(t, filepath.Join(run, "getGates"), []map[string]any{
		{"name": testSonarWay, "isBuiltIn": true, "isDefault": false, "serverUrl": testSQURL},
		{"name": scopeGateUsed, "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
		{"name": scopeGateUnused, "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
		{"name": scopeGateDefault, "isBuiltIn": false, "isDefault": true, "serverUrl": testSQURL},
		{"name": scopeGateOther, "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
	})
	writeTestJSONL(t, filepath.Join(run, "getProfiles"), []map[string]any{
		{"key": "java-way", "name": testSonarWay, "language": "java", "isBuiltIn": true, "isDefault": true, "serverUrl": testSQURL},
		{"key": "java-parent", "name": scopeProfParent, "language": "java", "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
		{"key": "java-used", "name": scopeProfUsed, "language": "java", "isBuiltIn": false, "isDefault": false, "parentKey": "java-parent", "serverUrl": testSQURL},
		{"key": "java-unused", "name": scopeProfUnused, "language": "java", "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
		{"key": "java-other", "name": scopeProfOther, "language": "java", "isBuiltIn": false, "isDefault": false, "serverUrl": testSQURL},
		{"key": "py-default", "name": scopeProfDefault, "language": "py", "isBuiltIn": false, "isDefault": true, "serverUrl": testSQURL},
	})
	for _, task := range []string{"getBindings", "getProjectBindings", "getNewCodePeriods", "getGroups", "getTemplates",
		"getDefaultTemplates", "getProjectGroupsPermissions", "getTemplateGroupsScanners", "getTemplateGroupsViewers",
		"getProfileGroups", "getPortfolioProjects"} {
		writeTestJSONL(t, filepath.Join(run, task), nil)
	}
}

// runScope runs the real structure + mappings steps and returns the sorted
// gate and profile names that reached gates.csv / profiles.csv.
func runScope(t *testing.T, dir string) (gates, profiles []string) {
	t.Helper()
	if err := RunStructure(dir); err != nil {
		t.Fatalf("RunStructure: %v", err)
	}
	if err := RunMappings(dir); err != nil {
		t.Fatalf("RunMappings: %v", err)
	}
	return csvColumn(t, dir, "gates.csv", "name"), csvColumn(t, dir, "profiles.csv", "name")
}

func csvColumn(t *testing.T, dir, file, col string) []string {
	t.Helper()
	rows, err := LoadCSV(dir, file)
	if err != nil {
		t.Fatalf("loading %s: %v", file, err)
	}
	seen := map[string]bool{}
	var out []string
	for _, r := range rows {
		if v, _ := r[col].(string); v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}

func assertNames(t *testing.T, what string, got, want []string) {
	t.Helper()
	sort.Strings(want)
	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", what, got, want)
		return
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("%s = %v, want %v", what, got, want)
			return
		}
	}
}

// A one-project extract maps only the gate and profiles the project uses
// (plus each used profile's parent chain), and the server's default custom
// gate and default custom profiles — not every gate and profile on the
// server. Unused, non-default gates and profiles are left out.
func TestGateProfileScope_OneProjectExtract(t *testing.T) {
	dir := t.TempDir()
	writeScopeExtract(t, dir, "2026-12-10-0001",
		map[string]any{"partial": true, "project_keys": []string{"app"}},
		[]scopeProject{{key: "app", gate: scopeGateUsed, profiles: []string{"java-used"}}})

	gates, profiles := runScope(t, dir)
	assertNames(t, "gates.csv", gates, []string{scopeGateUsed, scopeGateDefault})
	assertNames(t, "profiles.csv", profiles, []string{scopeProfUsed, scopeProfParent, scopeProfDefault})
}

// Unfiltered structure (the multi-step extract -> structure -> mappings
// flow) maps every project in the merged extract view, and so every one of
// their gates and profiles. That is intended there: the operator chose what
// to extract into the directory and edits the CSVs before migrating.
func TestGateProfileScope_UnfilteredStructureMapsEveryExtractedProject(t *testing.T) {
	dir := writeReusedDir(t)
	gates, profiles := runScope(t, dir)
	assertNames(t, "gates.csv", gates, []string{scopeGateUsed, scopeGateDefault, scopeGateOther})
	assertNames(t, "profiles.csv", profiles, []string{scopeProfUsed, scopeProfParent, scopeProfDefault, scopeProfOther})
}

// transfer's filtered structure keeps only the transferred project, so a
// reused export directory that still holds another project's extract no
// longer contributes that project — nor, through projects.csv, its gate
// and profiles.
func TestGateProfileScope_FilteredStructureIgnoresOtherProjects(t *testing.T) {
	dir := writeReusedDir(t)
	keep := func(_, key string) bool { return key == "app" }
	if err := RunStructureFiltered(dir, keep); err != nil {
		t.Fatalf("RunStructureFiltered: %v", err)
	}
	if err := RunMappingsRegenerate(dir); err != nil {
		t.Fatalf("RunMappingsRegenerate: %v", err)
	}
	assertNames(t, "projects.csv", csvColumn(t, dir, "projects.csv", "key"), []string{"app"})
	assertNames(t, "gates.csv", csvColumn(t, dir, "gates.csv", "name"), []string{scopeGateUsed, scopeGateDefault})
	assertNames(t, "profiles.csv", csvColumn(t, dir, "profiles.csv", "name"), []string{scopeProfUsed, scopeProfParent, scopeProfDefault})
}

// writeReusedDir lays out an export directory reused across two
// project-scoped runs: an older extract of "other", then one of "app".
func writeReusedDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	writeScopeExtract(t, dir, "2026-12-01-0001",
		map[string]any{"partial": true, "project_keys": []string{"other"}},
		[]scopeProject{{key: "other", gate: scopeGateOther, profiles: []string{"java-other"}}})
	writeScopeExtract(t, dir, "2026-12-10-0001",
		map[string]any{"partial": true, "project_keys": []string{"app"}},
		[]scopeProject{{key: "app", gate: scopeGateUsed, profiles: []string{"java-used"}}})
	return dir
}

// RunMappings keeps a non-empty CSV whose regenerated list is empty (#664);
// RunMappingsRegenerate, used by transfer, replaces it. Here the earlier run
// left a gate in gates.csv and the new extract has no custom gate at all.
func TestRunMappingsRegenerateReplacesStaleCSV(t *testing.T) {
	for _, tc := range []struct {
		name      string
		run       func(string) error
		wantGates []string
	}{
		{"RunMappings keeps the earlier CSV", RunMappings, []string{"Stale Gate"}},
		{"RunMappingsRegenerate replaces it", RunMappingsRegenerate, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			run := filepath.Join(dir, "2026-12-10-0001")
			writeTestJSON(t, filepath.Join(run, "extract.json"), map[string]any{"url": testSQURL, "edition": "enterprise"})
			writeTestJSONL(t, filepath.Join(run, "getProjectDetails"), []map[string]any{{
				"key": "app", "name": "app", "projectKey": "app", "branch": "main",
				"qualityGate": map[string]any{"name": testSonarWay}, "serverUrl": testSQURL,
			}})
			writeTestJSONL(t, filepath.Join(run, "getGates"), []map[string]any{
				{"name": testSonarWay, "isBuiltIn": true, "isDefault": true, "serverUrl": testSQURL},
			})
			for _, task := range []string{"getProfiles", "getBindings", "getProjectBindings", "getNewCodePeriods",
				"getGroups", "getTemplates", "getDefaultTemplates", "getProjectGroupsPermissions",
				"getTemplateGroupsScanners", "getTemplateGroupsViewers", "getProfileGroups", "getPortfolioProjects"} {
				writeTestJSONL(t, filepath.Join(run, task), nil)
			}
			if err := RunStructure(dir); err != nil {
				t.Fatalf("RunStructure: %v", err)
			}
			if err := ExportCSV(dir, "gates", []Gate{{Name: "Stale Gate", ServerURL: testSQURL, SourceGateKey: "Stale Gate", SonarQubeOrgKey: "old"}}); err != nil {
				t.Fatal(err)
			}
			if err := tc.run(dir); err != nil {
				t.Fatalf("mappings: %v", err)
			}
			assertNames(t, "gates.csv", csvColumn(t, dir, "gates.csv", "name"), tc.wantGates)
		})
	}
}

// Filtering happens before bindings and the shared-repo flag are derived:
// an organization whose only projects are filtered out disappears from
// organizations.csv, and a kept project no longer reads as sharing its repo
// binding with a filtered-out one.
func TestMapProjectStructureFiltered_OrganizationsAndSharedFlag(t *testing.T) {
	dir := t.TempDir()
	run := filepath.Join(dir, "2026-12-10-0001")
	writeTestJSON(t, filepath.Join(run, "extract.json"), map[string]any{"url": testSQURL, "edition": "enterprise"})
	writeTestJSONL(t, filepath.Join(run, "getBindings"), []map[string]any{
		{"key": "gh", "alm": "github", "url": "https://api.github.com/orgs/acme", "serverUrl": testSQURL},
	})
	// app and twin are bound to the same repository (shared); loner has no
	// binding, so it lands in the server-level organization.
	writeTestJSONL(t, filepath.Join(run, "getProjectBindings"), []map[string]any{
		{"key": "gh", "alm": "github", "repository": "acme/repo", "projectKey": "app", "serverUrl": testSQURL},
		{"key": "gh", "alm": "github", "repository": "acme/repo", "projectKey": "twin", "serverUrl": testSQURL},
	})
	writeTestJSONL(t, filepath.Join(run, "getProjectDetails"), []map[string]any{
		{"key": "app", "name": "app", "projectKey": "app", "branch": "main", "serverUrl": testSQURL},
		{"key": "twin", "name": "twin", "projectKey": "twin", "branch": "main", "serverUrl": testSQURL},
		{"key": "loner", "name": "loner", "projectKey": "loner", "branch": "main", "serverUrl": testSQURL},
	})
	mapping := ExtractMapping{testSQURL: {"2026-12-10-0001"}}

	shared := func(projects []Project, key string) bool {
		for _, p := range projects {
			if p.Key == key {
				return p.SharedRepoBinding
			}
		}
		t.Fatalf("project %q missing", key)
		return false
	}

	bindings, projects := MapProjectStructure(dir, mapping)
	if got := len(MapOrganizationStructure(bindings)); got != 2 {
		t.Errorf("unfiltered: %d organizations, want 2 (the GitHub one and the server-level one)", got)
	}
	if !shared(projects, "app") {
		t.Errorf("unfiltered: app should share its repo binding with twin")
	}

	bindings, projects = MapProjectStructureFiltered(dir, mapping, func(_, key string) bool { return key == "app" })
	if len(projects) != 1 {
		t.Fatalf("filtered: %d projects, want only app", len(projects))
	}
	if got := len(MapOrganizationStructure(bindings)); got != 1 {
		t.Errorf("filtered: %d organizations, want 1 — loner's server-level organization must drop out", got)
	}
	if shared(projects, "app") {
		t.Errorf("filtered: app must not be flagged as sharing its repo with the filtered-out twin")
	}
}
