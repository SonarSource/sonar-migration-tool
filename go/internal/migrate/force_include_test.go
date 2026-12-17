// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

const (
	forceServerURL = "https://sq.example.invalid"
	forceExtractID = "extract-01"
)

// oneTargetOrgCSV maps two source organizations to the same SonarQube Cloud
// organization, as --default_organization does: an unambiguous destination.
const oneTargetOrgCSV = `sonarqube_org_key,sonarcloud_org_key
https://sq.example.invalid,cloud-org
gitlab.com/acme,cloud-org
`

// twoTargetOrgCSV maps two SonarQube Cloud organizations: ambiguous.
const twoTargetOrgCSV = `sonarqube_org_key,sonarcloud_org_key
https://sq.example.invalid,cloud-org
gitlab.com/acme,other-org
`

// forceFixture writes organizations.csv and the given mapping CSV into a new
// export directory and returns an Executor for a --force run of objects.
func forceFixture(t *testing.T, orgCSV, csvName, csvBody string, objects ...string) (*Executor, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	writeOrgCSV(t, dir, orgCSV)
	if err := os.WriteFile(filepath.Join(dir, csvName), []byte(csvBody), 0o644); err != nil {
		t.Fatal(err)
	}
	runDir := filepath.Join(dir, "run-01")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	selected := make(map[string]bool, len(objects))
	for _, o := range objects {
		selected[o] = true
	}
	var logs bytes.Buffer
	return &Executor{
		Store:     common.NewDataStore(runDir),
		ExportDir: dir,
		Mapping:   structure.ExtractMapping{forceServerURL: {forceExtractID}},
		Logger:    slog.New(slog.NewTextHandler(&logs, nil)),
		Force:     true,
		Objects:   selected,
	}, &logs
}

func writeForceExtract(e *Executor, task string, items []map[string]any) {
	writeJSONL(filepath.Join(e.ExportDir, forceExtractID, task), items)
}

// readMappingRows returns a generate*Mappings task's output keyed by field.
func readMappingRows(t *testing.T, e *Executor, task, field string) map[string]map[string]any {
	t.Helper()
	items, err := e.Store.ReadAll(task)
	if err != nil {
		t.Fatalf("reading %s: %v", task, err)
	}
	out := make(map[string]map[string]any, len(items))
	for _, raw := range items {
		var row map[string]any
		if err := json.Unmarshal(raw, &row); err != nil {
			t.Fatal(err)
		}
		out[rowString(row, field)] = row
	}
	return out
}

// groupInventory is a group list holding the two unused custom groups of
// the issue, a group groups.csv already lists, and the built-ins.
var groupInventory = []map[string]any{
	{"id": "g1", "name": "team-gh-dev", "description": "GitHub devs", "serverUrl": forceServerURL},
	{"id": "g2", "name": "team-gl-dev", "description": "GitLab devs", "serverUrl": forceServerURL},
	{"id": "g3", "name": "admins", "serverUrl": forceServerURL},
	{"id": "g4", "name": "sonar-users", "default": true, "serverUrl": forceServerURL},
	{"id": "g5", "name": "Anyone", "serverUrl": forceServerURL},
	{"id": "g6", "name": "renamed-default", "default": true, "serverUrl": forceServerURL},
}

const groupsCSVWithAdmins = "name,server_url,description,sonarqube_org_key\nadmins,https://sq.example.invalid,,https://sq.example.invalid\n"

func TestValidateForce(t *testing.T) {
	tests := []struct {
		name            string
		force           bool
		objects         map[string]bool
		wantErr         bool
		wantUnsupported []string
	}{
		{"off without objects", false, nil, false, nil},
		{"on without objects", true, nil, true, nil},
		{"on with empty selection", true, map[string]bool{}, true, nil},
		{"groups", true, map[string]bool{common.ObjectGroups: true}, false, nil},
		{"groups and pt", true, map[string]bool{common.ObjectGroups: true, common.ObjectPermissionTemplates: true}, false, nil},
		{"unsupported reported in order", true,
			map[string]bool{common.ObjectGroups: true, common.ObjectQualityGates: true, common.ObjectSettings: true},
			false, []string{common.ObjectSettings, common.ObjectQualityGates}},
		{"license_profiles not reported", true, map[string]bool{common.ObjectLicenseProfiles: true}, false, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ValidateForce(tc.force, tc.objects)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !reflect.DeepEqual(got, tc.wantUnsupported) {
				t.Errorf("unsupported = %v, want %v", got, tc.wantUnsupported)
			}
		})
	}
}

func TestForceDestination(t *testing.T) {
	tests := []struct {
		name        string
		lookup      map[string]string
		wantSQ      string
		wantSC      string
		wantTargets []string
	}{
		{"one target from two orgs", map[string]string{"b": "cloud", "a": "cloud"}, "a", "cloud", []string{"cloud"}},
		{"skipped and unmapped are not targets", map[string]string{"a": "cloud", "b": "", "c": skippedOrgSentinel}, "a", "cloud", []string{"cloud"}},
		{"two targets", map[string]string{"a": "one", "b": "two"}, "", "", []string{"one", "two"}},
		{"no target", map[string]string{"a": ""}, "", "", nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			sq, sc, targets := forceDestination(tc.lookup)
			if sq != tc.wantSQ || sc != tc.wantSC || !reflect.DeepEqual(targets, tc.wantTargets) {
				t.Errorf("got (%q, %q, %v), want (%q, %q, %v)", sq, sc, targets, tc.wantSQ, tc.wantSC, tc.wantTargets)
			}
		})
	}
}

// #739 acceptance: the two unused custom groups are created in the single
// destination organization; built-ins and default groups never are.
func TestForceAddsUnusedGroups(t *testing.T) {
	e, _ := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
	writeForceExtract(e, "getGroupInventory", groupInventory)

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	rows := readMappingRows(t, e, "generateGroupMappings", "name")
	if len(rows) != 3 {
		t.Fatalf("got rows %v, want admins, team-gh-dev and team-gl-dev", forcedRowKeys(rows))
	}
	if _, forced := rows["admins"][forcedInclusionField]; forced {
		t.Error("the groups.csv row must not be marked forced")
	}
	for _, name := range []string{"team-gh-dev", "team-gl-dev"} {
		row, ok := rows[name]
		if !ok {
			t.Fatalf("missing forced group %q", name)
		}
		if row[forcedInclusionField] != true {
			t.Errorf("%s: %s = %v, want true", name, forcedInclusionField, row[forcedInclusionField])
		}
		if got := rowString(row, "sonarcloud_org_key"); got != "cloud-org" {
			t.Errorf("%s: sonarcloud_org_key = %q, want cloud-org", name, got)
		}
	}
	if got := rowString(rows["team-gh-dev"], "description"); got != "GitHub devs" {
		t.Errorf("description = %q, want the inventory's", got)
	}
	// The row keeps its own server's organization when that one maps to the
	// destination, rather than an unrelated representative key.
	if got := rowString(rows["team-gh-dev"], "sonarqube_org_key"); got != forceServerURL {
		t.Errorf("sonarqube_org_key = %q, want %q", got, forceServerURL)
	}
}

// A server whose extract has no group inventory is named in the WARN; the
// groups of the servers that have one are still added.
func TestForceGroupsServerWithoutInventoryNamed(t *testing.T) {
	e, logs := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
	const oldServer = "https://old.example.invalid"
	e.Mapping[oldServer] = []string{"extract-02"}
	writeForceExtract(e, "getGroupInventory", groupInventory)

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	if rows := readMappingRows(t, e, "generateGroupMappings", "name"); len(rows) != 3 {
		t.Errorf("got rows %v, want admins, team-gh-dev and team-gl-dev", forcedRowKeys(rows))
	}
	out := logs.String()
	if !strings.Contains(out, "servers="+oldServer) || strings.Contains(out, forceServerURL+",") {
		t.Errorf("WARN must name only %s, got:\n%s", oldServer, out)
	}
}

// --group_name_regexp still applies to the forced groups.
func TestForceGroupsRespectGroupNameRegexp(t *testing.T) {
	e, _ := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
	e.GroupRe = regexp.MustCompile("^(?:.*-gh-.*)$")
	writeForceExtract(e, "getGroupInventory", groupInventory)

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	rows := readMappingRows(t, e, "generateGroupMappings", "name")
	if _, ok := rows["team-gh-dev"]; !ok {
		t.Error("team-gh-dev matches the pattern and must be added")
	}
	if _, ok := rows["team-gl-dev"]; ok {
		t.Error("team-gl-dev does not match the pattern and must not be added")
	}
}

// Without --force, or without groups selected, groups.csv is loaded as is.
func TestForceGroupsOnlyWhenForcedAndSelected(t *testing.T) {
	for name, setup := range map[string]func(e *Executor){
		"no --force":          func(e *Executor) { e.Force = false },
		"groups not selected": func(e *Executor) { e.Objects = map[string]bool{common.ObjectQualityGates: true} },
	} {
		t.Run(name, func(t *testing.T) {
			e, _ := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
			setup(e)
			writeForceExtract(e, "getGroupInventory", groupInventory)
			if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
				t.Fatalf("loadCSVToJSONL: %v", err)
			}
			if rows := readMappingRows(t, e, "generateGroupMappings", "name"); len(rows) != 1 {
				t.Errorf("got rows %v, want only admins", forcedRowKeys(rows))
			}
		})
	}
}

// An unused group has no unambiguous destination when several SonarQube
// Cloud organizations are mapped: it is reported, not copied everywhere.
func TestForceGroupsAmbiguousDestinationReported(t *testing.T) {
	e, logs := forceFixture(t, twoTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
	writeForceExtract(e, "getGroupInventory", groupInventory)

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	if rows := readMappingRows(t, e, "generateGroupMappings", "name"); len(rows) != 1 {
		t.Errorf("got rows %v, want only admins", forcedRowKeys(rows))
	}
	out := logs.String()
	for _, want := range []string{"level=WARN", "not adding 2 groups", "team-gh-dev", "cloud-org,other-org"} {
		if !strings.Contains(out, want) {
			t.Errorf("log does not contain %q:\n%s", want, out)
		}
	}
}

// An extract without the group inventory (made before #739, or not
// covering groups) tells the operator how to re-extract.
func TestForceGroupsMissingInventoryExplainsReextract(t *testing.T) {
	e, logs := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	if rows := readMappingRows(t, e, "generateGroupMappings", "name"); len(rows) != 1 {
		t.Errorf("got rows %v, want only admins", forcedRowKeys(rows))
	}
	if out := logs.String(); !strings.Contains(out, "run extract again with --objects groups") {
		t.Errorf("expected re-extract guidance, got:\n%s", out)
	}
}

// The same group name on two servers yields one row: groups are created by
// name in the organization.
func TestForceGroupsDeduplicatedAcrossServers(t *testing.T) {
	e, _ := forceFixture(t, oneTargetOrgCSV, "groups.csv", groupsCSVWithAdmins, common.ObjectGroups)
	const otherServer = "https://sq2.example.invalid"
	e.Mapping[otherServer] = []string{"extract-02"}
	writeForceExtract(e, "getGroupInventory", []map[string]any{{"id": "g1", "name": "shared", "serverUrl": forceServerURL}})
	writeJSONL(filepath.Join(e.ExportDir, "extract-02", "getGroupInventory"),
		[]map[string]any{{"id": "x1", "name": "shared", "serverUrl": otherServer}})

	if err := loadCSVToJSONL(e, "generateGroupMappings", "groups.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	items, err := e.Store.ReadAll("generateGroupMappings")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 { // admins + one "shared"
		t.Errorf("got %d rows, want 2", len(items))
	}
}

const templatesCSVWithUsed = "unique_key,source_template_key,name,description,project_key_pattern,server_url,is_default,sonarqube_org_key\n" +
	"https://sq.example.invalidt-used,t-used,Used,,used-.*,https://sq.example.invalid,false,https://sq.example.invalid\n"

var templateExtract = []map[string]any{
	{"id": "t-used", "name": "Used", "projectKeyPattern": "used-.*", "serverUrl": forceServerURL},
	{"id": "t-unused", "name": "Team-A unused", "description": "no project matches", "projectKeyPattern": "nomatch-.*", "serverUrl": forceServerURL},
	{"id": "t-other", "name": "Other unused", "projectKeyPattern": "other-.*", "serverUrl": forceServerURL},
}

// Templates whose pattern matches no mapped project are added, never as a
// default template, and --permission_template_regexp applies.
func TestForceAddsUnusedTemplates(t *testing.T) {
	e, _ := forceFixture(t, oneTargetOrgCSV, "templates.csv", templatesCSVWithUsed, common.ObjectPermissionTemplates)
	writeForceExtract(e, "getTemplates", templateExtract)

	if err := loadCSVToJSONL(e, "generateTemplateMappings", "templates.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	rows := readMappingRows(t, e, "generateTemplateMappings", "source_template_key")
	if len(rows) != 3 {
		t.Fatalf("got rows %v, want t-used, t-unused and t-other", forcedRowKeys(rows))
	}
	row := rows["t-unused"]
	if row[forcedInclusionField] != true || row["is_default"] != false {
		t.Errorf("t-unused: forced=%v is_default=%v, want true/false", row[forcedInclusionField], row["is_default"])
	}
	if got := rowString(row, "project_key_pattern"); got != "nomatch-.*" {
		t.Errorf("project_key_pattern = %q, want the source pattern", got)
	}
	if got := rowString(row, "sonarcloud_org_key"); got != "cloud-org" {
		t.Errorf("sonarcloud_org_key = %q, want cloud-org", got)
	}
}

func TestForceTemplatesRespectRegexp(t *testing.T) {
	e, _ := forceFixture(t, oneTargetOrgCSV, "templates.csv", templatesCSVWithUsed, common.ObjectPermissionTemplates)
	e.PermissionTemplateRe = regexp.MustCompile("^(?:Team-A.*)$")
	writeForceExtract(e, "getTemplates", templateExtract)

	if err := loadCSVToJSONL(e, "generateTemplateMappings", "templates.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	rows := readMappingRows(t, e, "generateTemplateMappings", "source_template_key")
	if _, ok := rows["t-unused"]; !ok {
		t.Error("t-unused matches the pattern and must be added")
	}
	if _, ok := rows["t-other"]; ok {
		t.Error("t-other does not match the pattern and must not be added")
	}
}

func TestForceTemplatesAmbiguousDestinationReported(t *testing.T) {
	e, logs := forceFixture(t, twoTargetOrgCSV, "templates.csv", templatesCSVWithUsed, common.ObjectPermissionTemplates)
	writeForceExtract(e, "getTemplates", templateExtract)

	if err := loadCSVToJSONL(e, "generateTemplateMappings", "templates.csv"); err != nil {
		t.Fatalf("loadCSVToJSONL: %v", err)
	}
	if rows := readMappingRows(t, e, "generateTemplateMappings", "source_template_key"); len(rows) != 1 {
		t.Errorf("got rows %v, want only t-used", forcedRowKeys(rows))
	}
	if out := logs.String(); !strings.Contains(out, "not adding 2 permission templates") {
		t.Errorf("expected the unplaced templates to be reported, got:\n%s", out)
	}
}

func TestSampleNamesCaps(t *testing.T) {
	names := make([]string, maxLoggedForcedNames+3)
	for i := range names {
		names[i] = "g"
	}
	if got := sampleNames(names); !strings.HasSuffix(got, "(3 more)") {
		t.Errorf("sampleNames = %q, want a (3 more) suffix", got)
	}
}

func forcedRowKeys(m map[string]map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
