// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"fmt"
	"sort"
	"strings"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// ForceSupportedObjects lists the --objects categories --force covers (#739).
// For any other selected category, --force has no effect yet.
var ForceSupportedObjects = []string{common.ObjectGroups, common.ObjectPermissionTemplates}

// forcedInclusionField marks a mapping row that --force added, so the task
// output shows which objects came from the extract rather than the CSV.
const forcedInclusionField = "forced_inclusion"

// maxLoggedForcedNames caps how many object names a --force log line lists.
const maxLoggedForcedNames = 20

// ValidateForce rejects --force without an explicit --objects selection
// (#739). Forcing every unused object of every category at once is never
// what an operator means, so the selection must name the categories. It
// returns the selected categories --force does not cover yet, in
// common.AllObjects order, so the caller can warn about them.
// license_profiles is left out: it is not implemented at all and already
// has its own warning.
func ValidateForce(force bool, objects map[string]bool) ([]string, error) {
	if !force {
		return nil, nil
	}
	if len(objects) == 0 {
		return nil, fmt.Errorf("--force requires an explicit --objects selection (supported: %s)",
			strings.Join(ForceSupportedObjects, ", "))
	}
	supported := make(map[string]bool, len(ForceSupportedObjects))
	for _, o := range ForceSupportedObjects {
		supported[o] = true
	}
	var unsupported []string
	for _, o := range common.AllObjects {
		if objects[o] && !supported[o] && o != common.ObjectLicenseProfiles {
			unsupported = append(unsupported, o)
		}
	}
	return unsupported, nil
}

// forcedMappingRows returns the rows --force adds to a mapping CSV: the
// extracted objects of a selected, supported category that the CSV leaves
// out (#739). nil without --force, for any other CSV, or when the category
// is not selected.
func (e *Executor) forcedMappingRows(csvFilename string, rows []map[string]any, orgLookup map[string]string) []map[string]any {
	if !e.Force {
		return nil
	}
	switch csvFilename {
	case "groups.csv":
		if e.Objects[common.ObjectGroups] {
			return e.forcedGroupRows(rows, orgLookup)
		}
	case "templates.csv":
		if e.Objects[common.ObjectPermissionTemplates] {
			return e.forcedTemplateRows(rows, orgLookup)
		}
	}
	return nil
}

// forceDestination returns the organization an unused object goes to. An
// unused object has no project, template or profile tying it to one, so it
// has an unambiguous destination only when organizations.csv maps every
// organization to the same SonarQube Cloud organization (always the case
// with --default_organization). sqKey is a sonarqube_org_key that joins to
// it, for the row. targets lists the distinct SonarQube Cloud organizations
// mapped, sorted; scKey is "" unless there is exactly one. Unmapped and
// SKIPPED organizations are not destinations.
func forceDestination(orgLookup map[string]string) (sqKey, scKey string, targets []string) {
	bySC := make(map[string]string)
	for sq, sc := range orgLookup {
		if shouldSkipOrg(sc) {
			continue
		}
		if cur, ok := bySC[sc]; !ok || sq < cur {
			bySC[sc] = sq
		}
	}
	for sc := range bySC {
		targets = append(targets, sc)
	}
	sort.Strings(targets)
	if len(targets) != 1 {
		return "", "", targets
	}
	return bySC[targets[0]], targets[0], targets
}

// forcedGroup is one group of the inventory that groups.csv leaves out.
type forcedGroup struct{ name, description, serverURL string }

// forcedGroupRows returns a groups.csv row for each group of the extract's
// group inventory that groups.csv leaves out and the run selects: not a
// built-in or default group, and in --group_name_regexp. Only the group is
// created; it receives no permission or membership.
func (e *Executor) forcedGroupRows(rows []map[string]any, orgLookup map[string]string) []map[string]any {
	items, _ := readExtractItems(e, extract.GroupInventoryTask)
	if missing := e.serversWithout(items); len(missing) > 0 {
		e.Logger.Warn("--force: the extract holds no list of every group for some servers, so their groups without permissions or references cannot be added; run extract again with --objects groups (and the same --group_name_regexp, if any) using this version of the tool, then run migrate again",
			"missing_task", extract.GroupInventoryTask, "servers", strings.Join(missing, ","))
	}
	if len(items) == 0 {
		return nil
	}
	known := make(map[string]bool, len(rows))
	for _, row := range rows {
		known[rowString(row, "name")] = true
	}
	var found []forcedGroup
	for _, item := range items {
		name := extractField(item.Data, "name")
		if name == "" || known[name] || !e.forceableGroup(name, extractBool(item.Data, "default")) {
			continue
		}
		known[name] = true // one row per group name, even across servers
		found = append(found, forcedGroup{name, extractField(item.Data, "description"), item.ServerURL})
	}
	if len(found) == 0 {
		e.Logger.Info("--force: groups.csv already lists every selected group of the extract")
		return nil
	}
	sort.Slice(found, func(i, j int) bool { return found[i].name < found[j].name })
	names := make([]string, len(found))
	for i, g := range found {
		names[i] = g.name
	}
	sqKey, scKey, targets := forceDestination(orgLookup)
	if scKey == "" {
		e.warnUnplaced("groups", "groups.csv", names, targets)
		return nil
	}
	out := make([]map[string]any, 0, len(found))
	for _, g := range found {
		out = append(out, map[string]any{
			"name":               g.name,
			"server_url":         g.serverURL,
			"description":        g.description,
			"sonarqube_org_key":  rowOrgKey(orgLookup, sqKey, scKey, g.serverURL),
			forcedInclusionField: true,
		})
	}
	e.Logger.Info("--force: adding groups that groups.csv leaves out",
		"count", len(out), "organization", scKey, "groups", sampleNames(names))
	return out
}

// forceableGroup reports whether --force may add the source group: never the
// "Anyone" pseudo-group, a built-in group (sonar-users is Members on
// SonarQube Cloud) or the server's default group, and only when it is in
// --group_name_regexp.
func (e *Executor) forceableGroup(name string, isDefault bool) bool {
	if name == "Anyone" || IsBuiltInGroup(name) || isDefault {
		return false
	}
	return e.GroupRe == nil || e.GroupRe.MatchString(name)
}

// forcedTemplateRows returns a templates.csv row for each extracted
// permission template that templates.csv leaves out (a template whose
// project key pattern matches no mapped project) and that matches
// --permission_template_regexp. A forced template is never made a default
// template.
func (e *Executor) forcedTemplateRows(rows []map[string]any, orgLookup map[string]string) []map[string]any {
	items, _ := readExtractItems(e, "getTemplates")
	if missing := e.serversWithout(items); len(missing) > 0 && e.PermissionTemplateRe == nil {
		// A server always has a template, so an unfiltered extract without
		// one did not extract templates. A --permission_template_regexp
		// slice may legitimately match none, so it is not warned about.
		e.Logger.Warn("--force: the extract holds no permission templates for some servers; run extract again with --objects permission_templates, then run migrate again",
			"missing_task", "getTemplates", "servers", strings.Join(missing, ","))
	}
	if len(items) == 0 {
		return nil
	}
	known := make(map[string]bool, len(rows))
	for _, row := range rows {
		known[rowString(row, "server_url")+"\x00"+rowString(row, "source_template_key")] = true
	}
	var found []structure.ExtractItem
	for _, item := range items {
		id := extractField(item.Data, "id")
		key := item.ServerURL + "\x00" + id
		if id == "" || known[key] {
			continue
		}
		if e.PermissionTemplateRe != nil && !e.PermissionTemplateRe.MatchString(extractField(item.Data, "name")) {
			continue
		}
		known[key] = true
		found = append(found, item)
	}
	if len(found) == 0 {
		e.Logger.Info("--force: templates.csv already lists every selected permission template of the extract")
		return nil
	}
	sort.Slice(found, func(i, j int) bool {
		return extractField(found[i].Data, "name") < extractField(found[j].Data, "name")
	})
	names := make([]string, len(found))
	for i, item := range found {
		names[i] = extractField(item.Data, "name")
	}
	sqKey, scKey, targets := forceDestination(orgLookup)
	if scKey == "" {
		e.warnUnplaced("permission templates", "templates.csv", names, targets)
		return nil
	}
	out := make([]map[string]any, 0, len(found))
	for _, item := range found {
		id := extractField(item.Data, "id")
		rowSQ := rowOrgKey(orgLookup, sqKey, scKey, item.ServerURL)
		out = append(out, map[string]any{
			"unique_key":          rowSQ + id,
			"source_template_key": id,
			"name":                extractField(item.Data, "name"),
			"description":         extractField(item.Data, "description"),
			"project_key_pattern": extractField(item.Data, "projectKeyPattern"),
			"server_url":          item.ServerURL,
			"is_default":          false,
			"sonarqube_org_key":   rowSQ,
			forcedInclusionField:  true,
		})
	}
	e.Logger.Info("--force: adding permission templates that templates.csv leaves out",
		"count", len(out), "organization", scKey, "templates", sampleNames(names))
	return out
}

// rowOrgKey returns the sonarqube_org_key a forced row of serverURL carries:
// the server's own organization when it maps to the destination scKey (an
// unbound project's organization is its server URL), else the
// representative sqKey forceDestination chose. Either joins to scKey; this
// only keeps the task output readable.
func rowOrgKey(orgLookup map[string]string, sqKey, scKey, serverURL string) string {
	if orgLookup[serverURL] == scKey {
		return serverURL
	}
	return sqKey
}

// serversWithout returns, sorted, the servers of the merged extract set
// with no record among items: their extract did not run the task (one made
// before it existed, or limited by --objects), or the server refused it.
func (e *Executor) serversWithout(items []structure.ExtractItem) []string {
	have := make(map[string]bool, len(e.Mapping))
	for _, it := range items {
		have[it.ServerURL] = true
	}
	var missing []string
	for srv := range e.Mapping {
		if !have[srv] {
			missing = append(missing, srv)
		}
	}
	sort.Strings(missing)
	return missing
}

// warnUnplaced reports the objects --force found but cannot place, because
// no single SonarQube Cloud organization is their obvious destination. They
// are not copied to every organization.
func (e *Executor) warnUnplaced(kind, csvFile string, names, targets []string) {
	reason := "organizations.csv maps no SonarQube Cloud organization"
	if len(targets) > 1 {
		reason = "organizations.csv maps several SonarQube Cloud organizations and nothing ties these objects to one of them"
	}
	e.Logger.Warn(fmt.Sprintf("--force: not adding %d %s that %s leaves out: %s; add their rows to %s with the sonarqube_org_key of the organization they belong to",
		len(names), kind, csvFile, reason, csvFile),
		"names", sampleNames(names), "organizations", strings.Join(targets, ","))
}

// sampleNames joins at most maxLoggedForcedNames names for a log line.
func sampleNames(names []string) string {
	if len(names) <= maxLoggedForcedNames {
		return strings.Join(names, ",")
	}
	return strings.Join(names[:maxLoggedForcedNames], ",") +
		fmt.Sprintf(",… (%d more)", len(names)-maxLoggedForcedNames)
}

// rowString returns a CSV row's cell as a string. LoadCSV turns cells that
// look like numbers or booleans into those types, e.g. a group named "2024".
func rowString(row map[string]any, key string) string {
	switch v := row[key].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return fmt.Sprint(v)
	}
}
