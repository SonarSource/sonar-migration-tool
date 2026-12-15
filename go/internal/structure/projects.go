// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package structure

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// cloudEndpoints are the DevOps platform hosts SonarQube Cloud is able to
// bind a project to. Everything else is an on-premise platform (GitHub
// Enterprise Server, self-managed GitLab, Bitbucket Server/Data Center)
// that has no SonarQube Cloud equivalent.
//
// The hosts are the ones SonarQube Server reports as the ALM setting's
// `url`, which is the platform's API endpoint rather than its web host —
// hence api.github.com (a GitHub Enterprise Server binding reads
// https://github.acme.com/api/v3) and the bare gitlab.com of
// https://gitlab.com/api/v4.
//
// visualstudio.com is Azure DevOps *Services*: accounts created before
// the dev.azure.com rename still bind as https://<account>.visualstudio.com,
// and those are cloud. Leaving it out classified them as on-premise and
// silently dropped their binding.
var cloudEndpoints = []string{
	"api.github.com",
	"gitlab.com",
	"dev.azure.com",
	"visualstudio.com",
	"bitbucket.org",
}

// newCodeMappings maps SonarQube Server NCD types to the equivalent
// SonarQube Cloud "type" values accepted by /api/projects/create and
// /api/new_code_periods/set. Only the types that SonarQube Cloud
// actually accepts are listed; REFERENCE_BRANCH and SPECIFIC_ANALYSIS
// do NOT exist on SQC (issue #135), so projects whose main-branch NCD
// uses one of those types fall back to the SQC org default by
// returning a zero newCodeDefinition from getNewCodeDef. The
// limitation is surfaced in the PDF report via collectLimitations.
var newCodeMappings = map[string]string{
	"NUMBER_OF_DAYS":   "days",
	"PREVIOUS_VERSION": "previous_version",
}

// IsCloudBinding checks whether a binding URL matches a known cloud endpoint.
// Matched case-insensitively, as almFromURL in internal/migrate already does
// for the SonarQube Cloud side — hosts are not case-sensitive and nothing
// normalises the value SonarQube Server reports.
func IsCloudBinding(bindingURL string) bool {
	lower := strings.ToLower(bindingURL)
	for _, ep := range cloudEndpoints {
		if strings.Contains(lower, ep) {
			return true
		}
	}
	return false
}

// repoBindingIdentity returns the identity SonarQube Cloud would bind this
// project's repository to when monorepo is false: "{alm}_{repository}".
// Two distinct source projects that resolve to the same identity will
// collide on SonarQube Cloud's "one non-monorepo project per repository"
// rule — see the SharedRepoBinding flag set in MapProjectStructure (#622).
//
// An empty return means "no collision risk": no ALM binding, or monorepo
// already enabled for this project.
func repoBindingIdentity(alm, repository string, monorepo bool) string {
	if repository != "" && alm != "" && !monorepo {
		return alm + "_" + repository
	}
	return ""
}

// GenerateUniqueBindingKey generates a unique binding/organization key.
func GenerateUniqueBindingKey(serverURL, key, alm, bindingURL, repository string) string {
	if alm == "" || bindingURL == "" {
		return serverURL
	}
	baseURL := stripScheme(bindingURL)
	var orgKey string
	switch alm {
	case "gitlab":
		orgKey = key + " - " + serverURL
	case "github":
		parts := strings.SplitN(repository, "/", 2)
		orgKey = parts[0]
	default: // azure, bitbucket
		trimmed := strings.TrimRight(bindingURL, "/")
		parts := strings.Split(trimmed, "/")
		orgKey = parts[len(parts)-1]
	}
	return baseURL + "/" + orgKey
}

// stripScheme removes https:// or http:// and returns the host portion.
func stripScheme(url string) string {
	url = strings.Replace(url, "https://", "", 1)
	url = strings.Replace(url, "http://", "", 1)
	parts := strings.SplitN(url, "/", 2)
	return parts[0]
}

// newCodeDefinition holds a mapped new code definition.
type newCodeDefinition struct {
	Type  string
	Value any
}

// MapNewCodeDefinitions reads new code period data from extracts.
// Returns map[serverURL][projectKey][branchKey] → newCodeDefinition
func MapNewCodeDefinitions(directory string, mapping ExtractMapping) map[string]map[string]map[string]newCodeDefinition {
	result := make(map[string]map[string]map[string]newCodeDefinition)
	items, _ := ReadExtractData(directory, mapping, "getNewCodePeriods")

	for _, item := range items {
		ncdType := common.ExtractField(item.Data, "type")
		mappedType, ok := newCodeMappings[ncdType]
		if !ok {
			continue
		}
		ncdValue := extractAnyField(item.Data, "value")
		if ncdValue == nil {
			ncdValue = 30
		}
		projectKey := common.ExtractField(item.Data, "projectKey")
		branchKey := common.ExtractField(item.Data, "branchKey")

		// SonarQube Cloud expects no value for the "previous_version" mode —
		// the type alone fully describes the policy. Previous releases of
		// this tool serialised the literal string "previous_version" as the
		// value, which leaked into projects.csv and then into the SQC
		// create payload as newCodeDefinitionValue=previous_version. Leave
		// the value empty here so the migrate-side check skips that param.
		value := ncdValue
		if ncdType == "PREVIOUS_VERSION" {
			value = nil
		}

		if result[item.ServerURL] == nil {
			result[item.ServerURL] = make(map[string]map[string]newCodeDefinition)
		}
		if result[item.ServerURL][projectKey] == nil {
			result[item.ServerURL][projectKey] = make(map[string]newCodeDefinition)
		}
		result[item.ServerURL][projectKey][branchKey] = newCodeDefinition{
			Type:  mappedType,
			Value: value,
		}
	}
	return result
}

// ProjectFilter reports whether the project with the given source server URL
// and key belongs in the structure output. A nil ProjectFilter keeps every
// project.
type ProjectFilter func(serverURL, key string) bool

// MapProjectStructure reads extract data and produces unique bindings and projects.
func MapProjectStructure(directory string, mapping ExtractMapping) ([]Binding, []Project) {
	return MapProjectStructureFiltered(directory, mapping, nil)
}

// MapProjectStructureFiltered is MapProjectStructure limited to the projects
// keep accepts. Filtered-out projects are dropped before anything is derived
// from them, so binding project counts (and therefore which organizations
// appear), and the shared-repo-binding flag, reflect only the kept projects.
func MapProjectStructureFiltered(directory string, mapping ExtractMapping, keep ProjectFilter) ([]Binding, []Project) {
	newCodeDefs := MapNewCodeDefinitions(directory, mapping)

	// Build binding map: serverURL+key → binding data.
	bindingItems, _ := ReadExtractData(directory, mapping, "getBindings")
	bindingMap := make(map[string]map[string]any)
	for _, item := range bindingItems {
		key := common.ExtractField(item.Data, "key")
		var obj map[string]any
		json.Unmarshal(item.Data, &obj)
		bindingMap[item.ServerURL+key] = obj
	}

	// Build project binding map: serverURL+projectKey → {binding, project_binding}.
	projBindingItems, _ := ReadExtractData(directory, mapping, "getProjectBindings")
	projectBindings := make(map[string]projectBindingEntry)
	for _, item := range projBindingItems {
		projectKey := common.ExtractField(item.Data, "projectKey")
		bindingKey := common.ExtractField(item.Data, "key")
		var pb map[string]any
		json.Unmarshal(item.Data, &pb)

		binding := bindingMap[item.ServerURL+bindingKey]
		if binding == nil {
			binding = map[string]any{"key": item.ServerURL}
		}
		projectBindings[item.ServerURL+projectKey] = projectBindingEntry{
			Binding:        binding,
			ProjectBinding: pb,
		}
	}

	// Build projects and unique bindings.
	uniqueBindings := make(map[string]*Binding)
	projects := make(map[string]Project)

	// repoIdentityCounts / identityByProjectKey back the SharedRepoBinding
	// flag (#622): projects used to be keyed by repoBindingIdentity
	// itself, so two source projects sharing a repo binding without
	// monorepo enabled silently overwrote one another here. Every source
	// project now always gets its own row (keyed by serverURL+projectKey,
	// same as projectBindings above); these two maps instead let a second
	// pass flag which rows share a non-monorepo repo binding with another
	// row, without dropping any of them.
	repoIdentityCounts := make(map[string]int)
	identityByProjectKey := make(map[string]string)

	detailItems, _ := ReadExtractData(directory, mapping, "getProjectDetails")
	detailItems = withoutFailedProjects(detailItems, failedProjectKeys(directory, mapping))
	detailItems = keptProjects(detailItems, keep)
	for _, item := range detailItems {
		var detail map[string]any
		json.Unmarshal(item.Data, &detail)
		projectKey := getString(detail, "key")

		pb := projectBindings[item.ServerURL+projectKey]
		if pb.Binding == nil {
			pb.Binding = map[string]any{"key": item.ServerURL}
		}

		bindingKeyStr := getString(pb.Binding, "key")
		bindingALM := getString(pb.Binding, "alm")
		bindingURL := getString(pb.Binding, "url")
		pbRepo := getNestedString(pb.ProjectBinding, "repository")

		uniqueBindingKey := GenerateUniqueBindingKey(
			item.ServerURL, bindingKeyStr, bindingALM, bindingURL, pbRepo,
		)

		if uniqueBindings[uniqueBindingKey] == nil {
			uniqueBindings[uniqueBindingKey] = &Binding{
				Key:        uniqueBindingKey,
				BindingKey: bindingKeyStr,
				ALM:        bindingALM,
				URL:        bindingURL,
				ServerURL:  item.ServerURL,
				IsCloud:    IsCloudBinding(bindingURL),
			}
		}
		uniqueBindings[uniqueBindingKey].ProjectCount++

		pbMonorepo := getNestedBool(pb.ProjectBinding, "monorepo")
		uniqueProjectKey := item.ServerURL + projectKey

		if identity := repoBindingIdentity(bindingALM, pbRepo, pbMonorepo); identity != "" {
			repoIdentityCounts[identity]++
			identityByProjectKey[uniqueProjectKey] = identity
		}

		branchName := getString(detail, "branch")
		if branchName == "" {
			branchName = "master"
		}

		ncd := getNewCodeDef(newCodeDefs, item.ServerURL, projectKey, branchName)

		projects[uniqueProjectKey] = Project{
			Key:                    projectKey,
			Name:                   getString(detail, "name"),
			GateName:               getMapString(detail, "qualityGate", "name"),
			Profiles:               detail["qualityProfiles"],
			ServerURL:              item.ServerURL,
			SonarQubeOrgKey:        uniqueBindingKey,
			MainBranch:             branchName,
			IsCloudBinding:         IsCloudBinding(bindingURL),
			NewCodeDefinitionType:  ncd.Type,
			NewCodeDefinitionValue: ncd.Value,
			ALM:                    bindingALM,
			Repository:             pbRepo,
			Slug:                   getNestedString(pb.ProjectBinding, "slug"),
			Monorepo:               pbMonorepo,
			SummaryCommentEnabled:  getNestedBool(pb.ProjectBinding, "summaryCommentEnabled"),
		}
	}

	// Flag every project whose repo-binding identity is shared with at
	// least one other project (#622) — set once all rows are known so
	// each colliding row can see the other(s), regardless of processing
	// order.
	for key, identity := range identityByProjectKey {
		if repoIdentityCounts[identity] > 1 {
			p := projects[key]
			p.SharedRepoBinding = true
			projects[key] = p
		}
	}

	bindingList := make([]Binding, 0, len(uniqueBindings))
	for _, b := range uniqueBindings {
		bindingList = append(bindingList, *b)
	}
	projectList := make([]Project, 0, len(projects))
	for _, p := range projects {
		projectList = append(projectList, p)
	}
	return bindingList, projectList
}

type projectBindingEntry struct {
	Binding        map[string]any
	ProjectBinding map[string]any
}

// failedProjectKeys returns, keyed serverURL+projectKey, the projects
// extract skipped after a request for them failed (see
// common.FailedProjectsFileName). Their extracted data is incomplete, so
// they are left out of projects.csv and migrate never migrates them. A
// WARN says how many, so the gap is never silent.
func failedProjectKeys(directory string, mapping ExtractMapping) map[string]bool {
	failed := make(map[string]bool)
	for serverURL, ids := range mapping {
		serverFailed := make(map[string]bool)
		earlierProjectDetails := make(map[string]bool)
		// Oldest first: a project a later extract re-extracted is judged
		// by that extract alone, not by an earlier one that failed it.
		for _, extractID := range ids {
			meta := readExtractMeta(directory, extractID)
			extractDir := filepath.Join(directory, extractID)
			if meta.extractedProjects() {
				clearReextractedFailures(serverFailed, meta, extractDir)
				addExtractFailures(serverFailed, extractDir, nil)
			} else {
				// A projects-excluded extract only re-read DevOps bindings
				// (#688). Its failure still leaves the project out unless
				// an earlier extract has project details to keep.
				addExtractFailures(serverFailed, extractDir, earlierProjectDetails)
			}
			addProjectDetailsKeys(earlierProjectDetails, extractDir)
		}
		for projectKey := range serverFailed {
			failed[serverURL+projectKey] = true
		}
	}
	if len(failed) > 0 {
		slog.Warn("leaving out of the migration the projects extract could not read in full; see failed_projects.json in the extract directory",
			"projects", len(failed))
	}
	return failed
}

func addExtractFailures(failed map[string]bool, extractDir string, alreadyRead map[string]bool) {
	list, err := common.ReadFailedProjects(extractDir)
	if err != nil {
		slog.Warn("could not read the extract's failed projects list; no project is left out",
			"extract", filepath.Base(extractDir), "err", err)
		return
	}
	for _, fp := range list {
		if !alreadyRead[fp.Key] {
			failed[fp.Key] = true
		}
	}
}

func addProjectDetailsKeys(keys map[string]bool, extractDir string) {
	_, _ = eachTaskDirRecord(filepath.Join(extractDir, "getProjectDetails"), func(record json.RawMessage) bool {
		if key := recordProjectKey(record); key != "" {
			keys[key] = true
		}
		return true
	})
}

// clearReextractedFailures forgets the failures of the projects the extract
// in extractDir re-extracted: every project for a partial extract without a
// project list that has project details, else the projects it lists.
func clearReextractedFailures(failed map[string]bool, meta extractMeta, extractDir string) {
	if meta.Partial && len(meta.ProjectKeys) == 0 {
		if _, err := os.Stat(filepath.Join(extractDir, "getProjectDetails")); err == nil {
			clear(failed)
		}
	}
	for _, k := range meta.ProjectKeys {
		delete(failed, k)
	}
}

// withoutFailedProjects drops the getProjectDetails items of failed
// projects (see failedProjectKeys).
func withoutFailedProjects(items []ExtractItem, failed map[string]bool) []ExtractItem {
	if len(failed) == 0 {
		return items
	}
	kept := items[:0:0]
	for _, item := range items {
		if !failed[item.ServerURL+common.ExtractField(item.Data, "key")] {
			kept = append(kept, item)
		}
	}
	return kept
}

// keptProjects returns the project items keep accepts; a nil keep keeps all.
func keptProjects(items []ExtractItem, keep ProjectFilter) []ExtractItem {
	if keep == nil {
		return items
	}
	kept := items[:0:0]
	for _, item := range items {
		if keep(item.ServerURL, common.ExtractField(item.Data, "key")) {
			kept = append(kept, item)
		}
	}
	return kept
}

func getNewCodeDef(defs map[string]map[string]map[string]newCodeDefinition, serverURL, projectKey, branch string) newCodeDefinition {
	if s, ok := defs[serverURL]; ok {
		if p, ok := s[projectKey]; ok {
			if b, ok := p[branch]; ok {
				return b
			}
		}
	}
	return newCodeDefinition{Type: "days", Value: 30}
}

// Helper functions for safely extracting values from map[string]any.

func getString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	s, ok := v.(string)
	if ok {
		return s
	}
	return ""
}

func getNestedString(m map[string]any, key string) string {
	return getString(m, key)
}

func getNestedBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	v, ok := m[key]
	if !ok || v == nil {
		return false
	}
	b, ok := v.(bool)
	if ok {
		return b
	}
	return false
}

func getMapString(m map[string]any, mapKey, fieldKey string) string {
	if m == nil {
		return ""
	}
	sub, ok := m[mapKey]
	if !ok || sub == nil {
		return ""
	}
	subMap, ok := sub.(map[string]any)
	if !ok {
		return ""
	}
	return getString(subMap, fieldKey)
}

// extractAnyField extracts a value from a json.RawMessage by key, returning any type.
func extractAnyField(raw json.RawMessage, key string) any {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	val, ok := obj[key]
	if !ok {
		return nil
	}
	var result any
	if err := json.Unmarshal(val, &result); err != nil {
		return nil
	}
	return result
}
