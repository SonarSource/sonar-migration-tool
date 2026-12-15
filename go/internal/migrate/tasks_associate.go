// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
	sqapi "github.com/sonar-solutions/sq-api-go"
	"github.com/sonar-solutions/sq-api-go/cloud"
	"github.com/sonar-solutions/sq-api-go/types"
	"golang.org/x/sync/errgroup"
)

// The SonarQube Cloud project settings that carry its new code definition.
const (
	settingLeakPeriod     = "sonar.leak.period"
	settingLeakPeriodType = "sonar.leak.period.type"
)

// associateTasks returns tasks that associate projects with profiles, gates, etc.
func associateTasks() []TaskDef {
	return []TaskDef{
		// Every per-project mutation below also depends on
		// grantMigrationUserProjectPermissions so the migration
		// user has Browse/Administer/Administer-Issues/Administer-
		// Hotspots before any settings/profile/gate/tag/NCD/group
		// write reaches a project (issue #190). The dep is in
		// addition to createProjects — the DAG resolver picks the
		// right order regardless.
		{
			Name:         "setProjectProfiles",
			Dependencies: []string{"createProfiles", "createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectProfiles,
		},
		{
			Name:         "setProjectGates",
			Dependencies: []string{"createGates", "createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectGates,
		},
		{
			Name:         "setProjectGroupPermissions",
			Dependencies: []string{"createGroups", "createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectGroupPermissions,
		},
		{
			Name:         "setProjectSettings",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectSettings,
		},
		{
			Name:         "setProjectTags",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectTags,
		},
		{
			Name:         "setProjectLinks",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectLinks,
		},
		{
			Name:         "setProjectSourceLink",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectSourceLink,
		},
		{
			Name:         "setProjectWebhooks",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetProjectWebhooks,
		},
		{
			// Issue #230 O5: migrate SQS server-scoped (global)
			// webhooks. SonarQube Cloud has no enterprise scope but
			// supports org-scoped webhooks, so the migration fans out
			// each global SQS webhook to every migrated SQC org.
			Name:         "setGlobalWebhooks",
			Dependencies: []string{"generateOrganizationMappings"},
			Run:          runSetGlobalWebhooks,
		},
		{
			Name:         "setNewCodePeriods",
			Dependencies: []string{"createProjects", "grantMigrationUserProjectPermissions"},
			Run:          runSetNewCodePeriods,
		},
		{
			// Propagates SonarQube Server's platform-wide new-code-period
			// default to every SonarQube Cloud org's org-level default
			// (issue #136). Depends on the org mapping for the fan-out
			// target list.
			Name:         "setGlobalNewCodePeriod",
			Dependencies: []string{"generateOrganizationMappings"},
			Run:          runSetGlobalNewCodePeriod,
		},
		{
			// Migrates non-default SQS global settings to every SQC org
			// in scope. Depends on the org mapping plus both halves of
			// the SQS settings extract (values + definitions, the latter
			// supplies the defaultValue used to detect customization).
			// Issue #186.
			// createProjects supplies a per-org "probe" project key so
			// setGlobalSettings can fetch project-scope list_definitions
			// and distinguish "truly not on SQC" from "exists at
			// project scope only" (issues #189 / #191).
			Name:         "setGlobalSettings",
			Dependencies: []string{"generateOrganizationMappings", "createProjects"},
			Run:          runSetGlobalSettings,
		},
	}
}

// runSetProjectProfiles drives quality-profile assignments on SonarCloud
// from the getProfileProjects extract — the definitive list of
// explicit project↔profile bindings on SonarQube Server.
//
// Earlier versions of this task iterated createProjects' embedded
// profiles array, which was populated from api/navigation/component.
// That endpoint reports the profile used at the LAST ANALYSIS, not
// the current explicit binding, so a project that once used a custom
// profile and was later unassigned still appeared bound to it. The
// migrate task then re-applied the stale binding on SQC and the
// custom profile ended up listed for more projects on SQC than on
// SQS (issue #160).
//
// The new flow drives off getProfileProjects, which queries
// /api/qualityprofiles/projects?selected=selected per non-built-in
// profile — exactly the projects with an active explicit assignment.
// Each record carries the SQS project key + profile name/language;
// we resolve the cloud project key via createProjects output and
// confirm the profile was migrated via createProfiles output before
// dispatching POST /api/qualityprofiles/add_project.
func runSetProjectProfiles(ctx context.Context, e *Executor) error {
	// Build profile lookup: orgKey+language+name -> true.
	profiles, _ := e.Store.ReadAll("createProfiles")
	// createProfiles output is absent when quality_profiles is not part of
	// this invocation's --objects (migrating a large instance in tranches,
	// #664). The profiles were then created by an earlier run, so resolve
	// them by name in the target organization instead of dropping every
	// binding.
	resolver := newTargetEntityResolver(e, "setProjectProfiles", !e.Store.TaskDirExists("createProfiles"))
	profileLookup := make(map[string]bool)
	for _, p := range profiles {
		orgKey := extractField(p, "sonarcloud_org_key")
		lang := extractField(p, "language")
		name := extractField(p, "name")
		profileLookup[orgKey+lang+name] = true
	}

	// Build project lookup: serverURL+sqsProjectKey ->
	// (cloudProjectKey, sonarcloudOrgKey). createProjects rows carry
	// both, so a single pass is enough.
	type projTarget struct {
		cloudKey string
		orgKey   string
	}
	projects, _ := e.Store.ReadAll("createProjects")
	projectLookup := make(map[string]projTarget, len(projects))
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		server := extractField(p, "server_url")
		srcKey := extractField(p, "key")
		cloudKey := extractField(p, "cloud_project_key")
		orgKey := extractField(p, "sonarcloud_org_key")
		if srcKey == "" || cloudKey == "" {
			continue
		}
		projectLookup[server+srcKey] = projTarget{cloudKey: cloudKey, orgKey: orgKey}
	}

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setProjectProfiles", "getProfileProjects",
		func(ctx context.Context, ext structure.ExtractItem, w *common.ChunkWriter) error {
			server := extractField(ext.Data, "serverUrl")
			lang := extractField(ext.Data, "language")
			name := extractField(ext.Data, "profileName")
			srcProjectKey := extractField(ext.Data, "key")
			if unsupportedLanguages[lang] || srcProjectKey == "" {
				return nil
			}
			target, ok := projectLookup[server+srcProjectKey]
			if !ok {
				// Project wasn't migrated (e.g., skipped org). Nothing
				// to assign on SQC.
				return nil
			}
			if resolver.byName {
				if resolver.profileState(ctx, target.orgKey, lang, name) != entityFound {
					counter.Fail()
					return nil
				}
			} else if !profileLookup[target.orgKey+lang+name] {
				// Profile wasn't migrated (built-in, or org skipped).
				// SQC's own default applies; no AddProject needed.
				return nil
			}
			e.Logger.Debug("project api call: POST /api/qualityprofiles/add_project",
				"project", target.cloudKey, "language", lang, "profile", name, "org", target.orgKey)
			if err := e.Cloud.QualityProfiles.AddProject(ctx, lang, name, target.cloudKey, target.orgKey); err != nil {
				failAPI(counter, e.Logger, "setProjectProfiles failed", err,
					"project", target.cloudKey, "language", lang, "profile", name)
			} else {
				counter.Success()
			}
			return nil
		})
	return err
}

func runSetProjectGates(ctx context.Context, e *Executor) error {
	// Build gate lookup: orgKey+name -> gateID.
	gates, _ := e.Store.ReadAll("createGates")
	// Same tranche scenario as setProjectProfiles (#664): without createGates
	// output, look the gate up by name in the target organization.
	resolver := newTargetEntityResolver(e, "setProjectGates", !e.Store.TaskDirExists("createGates"))
	gateLookup := make(map[string]int)
	for _, g := range gates {
		orgKey := extractField(g, "sonarcloud_org_key")
		name := extractField(g, "name")
		id, _ := strconv.Atoi(extractField(g, "cloud_gate_id"))
		gateLookup[orgKey+name] = id
	}

	// Gate names that could not be resolved to a target gate. Reported once
	// per name with a project count rather than once per project.
	unresolved := newSettingKeyTally()

	counter := TaskCounterFromContext(ctx)
	err := forEachMigrateItem(ctx, e, "setProjectGates", "createProjects",
		func(ctx context.Context, item json.RawMessage, w *common.ChunkWriter) error {
			if isFailedMigrateRecord(item) {
				return nil
			}
			orgKey := extractField(item, "sonarcloud_org_key")
			projectKey := extractField(item, "cloud_project_key")
			gateName := extractField(item, "gate_name")
			if gateName == "" {
				// The source project used no explicit gate, so there is
				// nothing to bind; it inherits the organization default.
				e.Logger.Debug("setProjectGates: source project had no quality gate, leaving the organization default",
					"project", projectKey, "org", orgKey)
				return nil
			}
			gateID, ok := gateLookup[orgKey+gateName]
			if resolver.byName {
				var state entityState
				gateID, state = resolver.gateID(ctx, orgKey, gateName)
				if state != entityFound {
					counter.Fail()
					return nil
				}
				ok = true
			}
			if !ok {
				// The project names a gate that createGates produced no
				// record for, so it stays on the organization default and
				// the source binding is lost.
				//
				// This used to be a bare `return nil`: no log at any level,
				// no counter, no output record. A run that bound ZERO
				// projects was indistinguishable from a clean one, and the
				// report then described the gate as "not used by any
				// migrated project" — the opposite of what happened.
				//
				// The most common reason is structural rather than a fault:
				// structure/gates.go excludes built-in source gates from
				// gates.csv, while structure/projects.go still records
				// gate_name for them, so every project sitting on the source
				// built-in ("Sonar way") lands here by construction. Those
				// projects legitimately keep the target's own default gate;
				// what was wrong was doing it silently.
				if unresolved.mark(gateName) {
					e.Logger.Warn("setProjectGates: no target quality gate matches the source gate, leaving the project on the organization default",
						"project", projectKey, "gate", gateName, "org", orgKey,
						"why", "createGates produced no record for this gate name — built-in source gates are deliberately not migrated, and a non-built-in gate here means its creation or lookup failed earlier in the run")
				}
				counter.FailWith(FailureByDesign)
				return nil
			}
			e.Logger.Debug("project api call: POST /api/qualitygates/select",
				"project", projectKey, "gate_id", gateID, "gate_name", gateName, "org", orgKey)
			if err := e.Cloud.QualityGates.Select(ctx, gateID, projectKey, orgKey); err != nil {
				failAPI(counter, e.Logger, "setProjectGates failed", err, "project", projectKey)
			} else {
				counter.Success()
			}
			return nil
		})
	unresolved.logSummary(e.Logger, "setProjectGates: source quality gate had no target counterpart, project left on the organization default")
	return err
}

func runSetProjectGroupPermissions(ctx context.Context, e *Executor) error {
	// Build project key lookup from created projects.
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectMapping) // serverURL+key -> mapping
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		projectKeyMap[serverURL+key] = projectMapping{
			CloudKey: extractField(p, "cloud_project_key"),
			OrgKey:   extractField(p, "sonarcloud_org_key"),
		}
	}

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setProjectGroupPermissions", "getProjectGroupsPermissions",
		func(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
			project := extractField(item.Data, "project")
			pm, ok := projectKeyMap[item.ServerURL+project]
			if !ok {
				return nil
			}
			applyGroupPermissions(ctx, e, item.Data, pm, w, counter)
			return nil
		})
	return err
}

func applyGroupPermissions(ctx context.Context, e *Executor, data json.RawMessage, pm projectMapping, w *common.ChunkWriter, counter *TaskCounter) {
	name := extractField(data, "name")
	if !e.groupSelected(name) {
		return
	}
	// Issue #269: remap SQS built-in groups to their SQC equivalents
	// (today: sonar-users → Members). The write to the task output is
	// still done with the source name so downstream / report code can
	// correlate back to the SQS data; only the SQC API call uses the
	// remapped name.
	cloudName, ok := MapGroupNameToCloud(name)
	if !ok {
		_ = w.WriteOne(common.EnrichRaw(data, map[string]any{
			"cloud_project_key": pm.CloudKey,
		}))
		return
	}
	permsRaw := extractPermissions(data)
	for _, perm := range permsRaw {
		if !validPermissions[perm] {
			continue
		}
		if err := e.Cloud.Permissions.AddGroup(ctx, cloudName, perm, pm.OrgKey, pm.CloudKey); err != nil {
			failAPI(counter, e.Logger, "setProjectGroupPermissions failed", err,
				"project", pm.CloudKey, "group", cloudName, "perm", perm)
		} else {
			counter.Success()
		}
	}
	_ = w.WriteOne(common.EnrichRaw(data, map[string]any{
		"cloud_project_key": pm.CloudKey,
	}))
}

// runSetProjectSettings migrates every non-inherited project-level setting
// extracted from the source server, including the analysis-scope keys
// listed in issue #120 (sonar.exclusions, sonar.inclusions,
// sonar.coverage.exclusions, sonar.cpd.exclusions, sonar.<language>.*,
// sonar.scm.*, sonar.coverage.*, external-analyzer settings).
//
// SonarQube's /api/settings/values can return a setting in three shapes
// depending on its definition:
//
//   - "value":       single scalar value (e.g. sonar.cfamily.ignoreHeaderComments=false)
//   - "values":      multi-value array (e.g. sonar.exclusions=[a,b,c])
//   - "fieldValues": property-set array of objects (e.g.
//     sonar.issue.ignore.allfile=[{fileRegexp:...}])
//
// Until this change only "value" was forwarded; multi-value and
// property-set settings were silently dropped. Each shape now routes to
// the matching SDK helper so the setting actually lands on SQC.
func runSetProjectSettings(ctx context.Context, e *Executor) error {
	// Build project lookup.
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectMapping)
	orgs := make(map[string]struct{})
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		pm := projectMapping{
			CloudKey: extractField(p, "cloud_project_key"),
			OrgKey:   extractField(p, "sonarcloud_org_key"),
		}
		projectKeyMap[serverURL+key] = pm
		if pm.OrgKey != "" {
			orgs[pm.OrgKey] = struct{}{}
		}
	}

	// Pre-fetch SQC's setting definitions per org we will write to. SQS and
	// SQC don't always agree on whether a setting is multi-value or stored
	// as a single CSV string (sonar.java.file.suffixes is the canonical
	// example: SQS exposes it as values=[.java,.jav] but SQC defines it as
	// STRING + multiValues=false, so POSTing values= just no-ops with 204).
	// Reading list_definitions lets us pick the right form per setting key.
	defsByOrg := loadSettingDefinitionsForOrgs(ctx, e, orgs, "setProjectSettings")

	// Project-scope defs are a SUPERSET of org-scope: they include
	// language settings (sonar.<lang>.*) and external-analyzer settings
	// that SQC doesn't expose at org level. The diff is the set of keys
	// where SQS globals need to be propagated to every project — see
	// the post-pass below (issues #189, #191).
	projectDefsByOrg := loadProjectScopedSettingDefinitionsForOrgs(ctx, e, projectKeyMap, "setProjectSettings")

	// Track which (project × setting) pairs were already covered by a
	// per-project SQS extract record so the post-pass doesn't overwrite
	// an explicit project override with the global value.
	var coveredMu sync.Mutex
	covered := make(map[string]map[string]bool, len(projectKeyMap))

	// Keys the curated tables classify as unmigratable, and keys SonarQube
	// Cloud has already rejected at project scope. Both are properties of
	// the key, not of the project, so each is logged once with a project
	// count instead of once per (project, key) pair.
	skippedKeys := newSettingKeyTally()
	rejectedKeys := newSettingKeyTally()
	// Records whose SonarQube Server value only repeats what the project
	// already inherits. Also a property of the key far more often than of
	// the project, so tallied and logged the same way.
	defaultKeys := newSettingKeyTally()

	// The source server's declared defaults, needed to tell an operator
	// override apart from a value that equals the default. Read once and
	// shared with the global-propagation post-pass below.
	sqsDefaults, err := readSQSSettingDefaults(e)
	if err != nil {
		return fmt.Errorf("setProjectSettings: %w", err)
	}

	counter := TaskCounterFromContext(ctx)
	applier := &projectSettingsApplier{
		e:                e,
		projectKeyMap:    projectKeyMap,
		defsByOrg:        defsByOrg,
		projectDefsByOrg: projectDefsByOrg,
		sqsDefaults:      sqsDefaults,
		covered:          covered,
		coveredMu:        &coveredMu,
		skippedKeys:      skippedKeys,
		rejectedKeys:     rejectedKeys,
		defaultKeys:      defaultKeys,
		counter:          counter,
		perProject:       make(map[string]int),
	}
	if err := forEachExtractItem(ctx, e, "setProjectSettings", "getProjectSettings", applier.apply); err != nil {
		return err
	}

	// Post-pass: propagate customized SQS globals to every SQC project
	// when the key is project-scope-only on SQC. Issues #189 (language
	// settings) and #191 (external analyzer settings) — and any future
	// global setting that has no SQC org-level counterpart.
	if err := applier.propagateGlobalsToProjects(ctx); err != nil {
		return err
	}

	applier.warnIfRecordsLookLikeGlobals()

	// After the post-pass, so the counts cover both paths.
	skippedKeys.logSummary(e.Logger, "setProjectSettings: setting skipped for every project (no SonarQube Cloud project scope)")
	rejectedKeys.logSummary(e.Logger, "setProjectSettings: setting rejected at project scope by SonarQube Cloud")
	defaultKeys.logSummary(e.Logger, "setProjectSettings: setting left at its SonarQube Server default, not written to SonarQube Cloud")

	return nil
}

// projectSettingsApplier carries the per-run state shared by every
// getProjectSettings record, so the per-item work is a named method rather
// than a long closure inside runSetProjectSettings.
type projectSettingsApplier struct {
	e                *Executor
	projectKeyMap    map[string]projectMapping
	defsByOrg        map[string]map[string]types.SettingDefinition
	projectDefsByOrg map[string]map[string]types.SettingDefinition
	sqsDefaults      *sqsSettingDefaults
	coveredMu        *sync.Mutex
	covered          map[string]map[string]bool
	skippedKeys      *settingKeyTally
	rejectedKeys     *settingKeyTally
	defaultKeys      *settingKeyTally
	counter          *TaskCounter

	// Records seen per project, used to spot a leaked global settings
	// table. Counted while iterating rather than from a second full read
	// of the extract: the corpus reaches a quarter of a million records on
	// a large instance, and materializing it twice was a needless
	// doubling of peak memory in the task that exists to stop exactly
	// that kind of waste.
	perProjectMu sync.Mutex
	perProject   map[string]int
}

// apply migrates one extracted project setting.
func (a *projectSettingsApplier) apply(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
	// projectSettingsTask enriches each setting with "project": <key>
	// (see internal/extract/tasks_projects.go); legacy fixtures used
	// "projectKey", so accept either to stay robust.
	projectKey := extractField(item.Data, "project")
	if projectKey == "" {
		projectKey = extractField(item.Data, "projectKey")
	}
	settingKey := extractField(item.Data, "key")

	if projectKey != "" {
		a.perProjectMu.Lock()
		a.perProject[item.ServerURL+projectKey]++
		a.perProjectMu.Unlock()
	}

	pm, ok := a.projectKeyMap[item.ServerURL+projectKey]
	if !ok {
		// Most common cause: the source project failed createProjects
		// (or wasn't in this run's scope). Surface it as a Warn so users
		// see *why* their settings aren't landing on SQC instead of
		// silently losing them.
		a.e.Logger.Warn("setProjectSettings: skipping setting, project not found in migration scope",
			"project", projectKey, "setting", settingKey, "server", item.ServerURL)
		return nil
	}
	if settingKey == "" || a.skipKey(settingKey, item.Data, pm) {
		return nil
	}

	a.markCovered(item.ServerURL+projectKey, settingKey)

	def, hasDef := a.definitionFor(pm.OrgKey, settingKey)
	err := applyProjectSetting(ctx, a.e, pm, item.Data, settingKey, def, hasDef)
	if !a.record(err, pm, settingKey) {
		return nil
	}
	_ = w.WriteOne(item.Data)
	return nil
}

// skipKey reports whether this setting must not be sent at project scope,
// either because the curated tables classify it as unmigratable or because
// SonarQube Cloud has already rejected the key earlier in this run.
func (a *projectSettingsApplier) skipKey(settingKey string, raw json.RawMessage, pm projectMapping) bool {
	// Curated pre-flight: server-internal and SQS-only keys have no
	// project-scope counterpart on SonarQube Cloud. The global path drops
	// these before any API call; do the same here so a global setting that
	// leaked into the per-project extract does not become one HTTP 400 per
	// project.
	if reason, skip := skipProjectSettingKey(settingKey, raw); skip {
		if a.skippedKeys.mark(settingKey) {
			a.e.Logger.Info("setProjectSettings: setting has no SonarQube Cloud project-scope counterpart, skipping",
				"setting", settingKey, "reason", reason, "first_project", pm.CloudKey)
		}
		return true
	}
	// The project is on the SonarQube Server default for this key, so
	// there is no operator decision to carry over. Writing it anyway
	// would turn an inherited value into a pinned project override on
	// SonarQube Cloud, which then stops tracking the organization
	// default and has to be unset by hand later.
	//
	// The extract already drops records SonarQube Server flagged
	// inherited=true, which covers the same ground for a clean corpus.
	// This is the check that holds when the corpus is not clean — a
	// leaked global settings table, a pre-inherited-flag export, or a
	// value explicitly re-set to the default across several server
	// upgrades (issue #196 at global scope).
	if a.sqsDefaults.leftAtDefault(settingKey, raw) {
		if a.defaultKeys.mark(settingKey) {
			a.e.Logger.Info("setProjectSettings: setting matches its SonarQube Server default, leaving SonarQube Cloud on its own default",
				"setting", settingKey, "reason", "left-at-sqs-default", "first_project", pm.CloudKey,
				"why", "the project inherits this value on SonarQube Server rather than overriding it, so there is nothing project-specific to migrate")
		}
		return true
	}
	// Runtime memo: once SonarQube Cloud has told us a key is not settable
	// at project scope, that verdict holds for every other project in the
	// run. Mirrors the orgRejected memo in runSetGlobalSettings.
	if a.rejectedKeys.has(settingKey) {
		a.rejectedKeys.mark(settingKey)
		a.counter.FailWith(FailureByDesign)
		return true
	}
	return false
}

// markCovered records the (project, setting) pair so the global-propagation
// post-pass leaves an explicit per-project SQS override alone. Done BEFORE
// the API call: even if the write fails, the post-pass must not overwrite a
// value the user set deliberately on SonarQube Server.
func (a *projectSettingsApplier) markCovered(lookupKey, settingKey string) {
	a.coveredMu.Lock()
	defer a.coveredMu.Unlock()
	cmap := a.covered[lookupKey]
	if cmap == nil {
		cmap = make(map[string]bool)
		a.covered[lookupKey] = cmap
	}
	cmap[settingKey] = true
}

// definitionFor prefers project-scope definitions: they are a superset that
// includes language and external-analyzer keys (a single STRING with
// multiValues=false on SQC even though SQS exposes them as values=[...]).
// Using org-scope alone would silently misdispatch those — the same
// regression issue #120 fixed for the project loop.
func (a *projectSettingsApplier) definitionFor(orgKey, settingKey string) (types.SettingDefinition, bool) {
	if def, ok := a.projectDefsByOrg[orgKey][settingKey]; ok {
		return def, true
	}
	def, ok := a.defsByOrg[orgKey][settingKey]
	return def, ok
}

// record classifies the outcome of one write and reports whether the record
// should be echoed to the task output.
func (a *projectSettingsApplier) record(err error, pm projectMapping, settingKey string) bool {
	switch {
	case errors.Is(err, errSettingEmpty):
		// Empty payload — skip silently, counting neither success nor failure.
		return false
	case sqapi.IsProjectLevelRejection(err):
		// Not settable at project scope on SonarQube Cloud. Log the key once
		// and abandon it for the remaining projects.
		a.counter.FailAPI(err)
		if a.rejectedKeys.mark(settingKey) {
			logAPIWarn(a.e.Logger, "setProjectSettings: setting cannot be set at project scope on SonarQube Cloud, abandoning it for the remaining projects", err,
				"project", pm.CloudKey, "setting", settingKey)
		}
		return false
	case err != nil:
		failAPI(a.counter, a.e.Logger, "setProjectSettings failed", err,
			"project", pm.CloudKey, "setting", settingKey)
	default:
		a.counter.Success()
	}
	return true
}

// propagateGlobalsToProjects applies each customized SQS global setting
// to every target SQC project — but only for keys that exist on SQC at
// project scope and NOT at org scope (the org-scope ones are handled by
// setGlobalSettings), and only when the project doesn't already have a
// per-project override on SQS (the override wins, recorded in
// `covered`). Issues #189 / #191.
func (a *projectSettingsApplier) propagateGlobalsToProjects(ctx context.Context) error {
	e := a.e
	projectKeyMap, covered := a.projectKeyMap, a.covered

	customizedGlobals, err := readCustomizedSQSGlobals(e, a.sqsDefaults)
	if err != nil {
		return fmt.Errorf("setProjectSettings: reading customized SQS globals: %w", err)
	}
	if len(customizedGlobals) == 0 {
		return nil
	}

	bucketByOrg := a.bucketPropagatableGlobals(customizedGlobals)
	if len(bucketByOrg) == 0 {
		return nil
	}

	// DynamicGate, not errgroup.SetLimit — see the doc comment on
	// DynamicGate (#573): SetLimit freezes at whatever Current() is right
	// now for this errgroup's entire lifetime.
	gate := NewDynamicGate(e.ConcurrencyLimiter)
	g, gctx := errgroup.WithContext(ctx)
	for projLookupKey, pm := range projectKeyMap {
		bucket := bucketByOrg[pm.OrgKey]
		if len(bucket) == 0 {
			continue
		}
		if err := a.enqueuePropagations(gctx, g, gate, pm, bucket, covered[projLookupKey]); err != nil {
			return err
		}
	}
	return g.Wait()
}

// enqueuePropagations submits one gated goroutine per bucket entry that
// still needs propagating onto pm (skipPropagation filters out entries the
// project already overrides). It stops submitting and drains g on the
// first admission error, same as the inline loop this was extracted from.
func (a *projectSettingsApplier) enqueuePropagations(gctx context.Context, g *errgroup.Group, gate *DynamicGate, pm projectMapping, bucket []globalEntry, coverSet map[string]bool) error {
	for _, entry := range bucket {
		if a.skipPropagation(pm, entry, coverSet) {
			continue
		}
		if err := gate.Acquire(gctx); err != nil {
			if waitErr := g.Wait(); waitErr != nil {
				return waitErr
			}
			return err
		}
		g.Go(func() error {
			defer gate.Release()
			if gctx.Err() != nil {
				return gctx.Err()
			}
			return a.propagateOne(gctx, pm, entry)
		})
	}
	return nil
}

// applyProjectSetting dispatches a single getProjectSettings record via
// the shared definition-aware dispatcher. See applySettingByDef.
func applyProjectSetting(ctx context.Context, e *Executor, pm projectMapping, raw json.RawMessage, settingKey string, def types.SettingDefinition, hasDef bool) error {
	return applySettingByDef(ctx, e, pm.CloudKey, pm.OrgKey, raw, settingKey, def, hasDef)
}

// runSetNewCodePeriods migrates per-branch new-code policy. It iterates the
// extract getNewCodePeriods records (one per source project+branch), maps
// each to its target SonarQube Cloud project, translates the SQS
// type/value to SQC equivalents, and calls
// POST /api/new_code_periods/set on SQC. This handles both newly-created
// projects and pre-existing ones (createProjects only sets the main-branch
// NCD at creation time and skips that work entirely when the project
// already exists).
// runSetNewCodePeriods applies project new-code-definition overrides
// extracted from SonarQube Server to SonarQube Cloud.
//
// SonarQube Server's /api/new_code_periods/list returns ONE record
// per (project, branch). The `inherited` flag describes BRANCH-level
// inheritance from the project — NOT project-level inheritance from
// the org or instance. So:
//
//   - branchKey == mainBranch (with or without inherited:true)
//     carries the PROJECT-level NCD — this is the value we must
//     migrate.
//   - branchKey != mainBranch && inherited == false is an explicit
//     per-branch override. SonarQube Cloud has no per-branch NCD
//     concept (issue #134); skipped and surfaced as a limitation.
//   - branchKey != mainBranch && inherited == true means the branch
//     is simply reflecting the project-level NCD (already covered by
//     the main-branch record); silently skipped, no limitation.
//   - Records whose type is not in sqcProjectNewCodeType
//     (REFERENCE_BRANCH, SPECIFIC_ANALYSIS as of May 2026) cannot be
//     applied at project scope on SQC (issue #135); skipped and
//     surfaced as a limitation. The project is left with the org
//     default.
func runSetNewCodePeriods(ctx context.Context, e *Executor) error {
	type projectInfo struct {
		mapping    projectMapping
		mainBranch string
	}
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectInfo, len(projects))
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		main := extractField(p, "main_branch")
		if main == "" {
			main = sourceMainBranch(e, serverURL, key)
		}
		if main == "" {
			main = "master"
		}
		projectKeyMap[serverURL+key] = projectInfo{
			mapping: projectMapping{
				CloudKey: extractField(p, "cloud_project_key"),
				OrgKey:   extractField(p, "sonarcloud_org_key"),
			},
			mainBranch: main,
		}
	}

	// Org-default NCD that projects with unsupported types fall back
	// to. Derived from the SQS global NCD extract via the project-
	// scope type map so the value is guaranteed to be settable on
	// SQC at project scope. If SQS had no global NCD set, or its
	// global type isn't project-scope-supported on SQC, we use the
	// SonarCloud built-in default (previous_version).
	orgDefaultType, orgDefaultValue := projectScopeOrgDefaultNCD(e)

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setNewCodePeriods", "getNewCodePeriods",
		func(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
			projectKey := extractField(item.Data, "projectKey")
			info, ok := projectKeyMap[item.ServerURL+projectKey]
			if !ok || info.mapping.CloudKey == "" {
				return nil
			}
			pm := info.mapping
			branch := extractField(item.Data, "branchKey")
			// Skip records that don't describe the project-level NCD.
			// Non-main-branch records are either explicit per-branch
			// overrides (which SQC can't represent — issue #134) or
			// inherited reflections of the project setting (covered
			// by the main-branch record). Either way, nothing to apply.
			if branch != "" && branch != info.mainBranch {
				if !extractBool(item.Data, "inherited") {
					e.Logger.Warn("setNewCodePeriods: per-branch NCD override not migratable to SonarQube Cloud, skipping",
						"project", pm.CloudKey, "branch", branch, "type", extractField(item.Data, "type"))
					// Sidecar marker so the PDF report's Projects table
					// can flag this project as Partial (#240 follow-up):
					// the branch will silently fall back to the project-
					// level NCD on SonarQube Cloud since per-branch NCD
					// overrides don't exist there.
					_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
						"cloud_project_key":   pm.CloudKey,
						"ncd_branch_override": true,
						"branch":              branch,
						"source_ncd_type":     extractField(item.Data, "type"),
					}))
				}
				return nil
			}
			sqsType := extractField(item.Data, "type")
			sqcType, mapped := sqcProjectNewCodeType[sqsType]
			if !mapped && sqsType == ncdTypeSpecificAnalysis {
				// #696 — the baseline analysis is replayed on the target, so
				// "previous version" reproduces the source's new code. Without
				// a baseline record, fall through to the org default below.
				// It must also be able to land: a baseline the main branch's
				// regular import would drop (dated at or after its last
				// analysis) leaves "previous version" without a reference.
				if baseline, ok := loadNewCodeBaseline(e, item.ServerURL, projectKey, info.mainBranch); ok &&
					baselineReplayableOnMain(e, item.ServerURL, projectKey, baseline) {
					applySpecificAnalysisBaseline(ctx, e, counter, pm, item.Data, baseline, w)
					return nil
				}
			}
			if !mapped {
				// Type not supported at project scope on SQC (issue
				// #135). Explicitly set the project's NCD to the org
				// default (derived from the SQS global NCD) — a
				// settings/reset alone leaves the project unset
				// because SonarCloud's org-level NCD lives in the
				// organization metadata, not in inherited settings.
				e.Logger.Info("setNewCodePeriods: NCD type not supported on SonarQube Cloud, setting project to org default",
					"project", pm.CloudKey, "source_type", sqsType,
					"org_default_type", orgDefaultType, "org_default_value", orgDefaultValue)
				if err := e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriod, orgDefaultValue, ""); err != nil {
					failAPI(counter, e.Logger, "setNewCodePeriods org-default value failed", err,
						"project", pm.CloudKey, "source_type", sqsType)
					return nil
				}
				if err := e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriodType, orgDefaultType, ""); err != nil {
					failAPI(counter, e.Logger, "setNewCodePeriods org-default type failed", err,
						"project", pm.CloudKey, "source_type", sqsType)
					return nil
				}
				counter.Success()
				// Sidecar JSONL marker so the PDF report's Projects
				// table can flag this project as having had an
				// unsupported NCD type that fell back to the org
				// default. The cloud_project_key + source_ncd_type +
				// ncd_fallback flag are what collectNCDFallback
				// reads in internal/report/summary.
				_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
					"cloud_project_key": pm.CloudKey,
					"source_ncd_type":   sqsType,
					"ncd_fallback":      true,
				}))
				return nil
			}
			// SonarCloud sets the project-level new code definition via
			// TWO settings on POST /api/settings/set (the legacy
			// /api/new_code_periods/set endpoint that SonarQube Server
			// uses does NOT exist on SonarCloud — calls 404).
			//
			// Order matters — sonar.leak.period must be set BEFORE
			// sonar.leak.period.type, otherwise the type write rejects
			// against a value SonarCloud considers inconsistent:
			//
			//   1. key=sonar.leak.period,
			//      value=<n> for days | "previous_version" for previous_version
			//   2. key=sonar.leak.period.type, value=days | previous_version
			leakValue := extractAnyStr(item.Data, "value")
			if sqcType == "previous_version" {
				leakValue = "previous_version"
			}
			e.Logger.Debug("project api call: POST /api/settings/set (sonar.leak.period)",
				"project", pm.CloudKey, "value", leakValue, "source_type", sqsType)
			err := e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriod, leakValue, "")
			if err == nil {
				e.Logger.Debug("project api call: POST /api/settings/set (sonar.leak.period.type)",
					"project", pm.CloudKey, "type", sqcType)
				err = e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriodType, sqcType, "")
			}
			if err != nil {
				failAPI(counter, e.Logger, "setNewCodePeriods failed", err,
					"project", pm.CloudKey, "branch", branch, "type", sqcType)
			} else {
				counter.Success()
			}
			_ = w.WriteOne(item.Data)
			return nil
		})
	return err
}

// applySpecificAnalysisBaseline sets a project whose source new code is a
// specific analysis to "previous version" on SonarQube Cloud (#696): the
// migration submits that analysis as the baseline snapshot, ahead of the latest
// one, so the previous-version reference lands on it. The project is not on the
// org-default fallback, so no ncd_fallback marker is written; the
// ncd_specific_analysis marker (source type, branch, source analysis key) lets
// the report say that the definition is not supported on SonarQube Cloud and
// name the branch. The value is set before the type, as for every project NCD.
func applySpecificAnalysisBaseline(ctx context.Context, e *Executor, counter *TaskCounter, pm projectMapping,
	data json.RawMessage, baseline newCodeBaseline, w *common.ChunkWriter) {
	e.Logger.Info("setNewCodePeriods: specific-analysis NCD not supported on SonarQube Cloud, using previous version from the migrated baseline analysis",
		"project", pm.CloudKey, "baseline_date", baseline.Snapshot.Date.Format(time.RFC3339))
	if err := e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriod, "previous_version", ""); err != nil {
		failAPI(counter, e.Logger, "setNewCodePeriods previous_version value failed", err,
			"project", pm.CloudKey, "source_type", ncdTypeSpecificAnalysis)
		return
	}
	if err := e.Cloud.Settings.Set(ctx, pm.CloudKey, settingLeakPeriodType, "previous_version", ""); err != nil {
		failAPI(counter, e.Logger, "setNewCodePeriods previous_version type failed", err,
			"project", pm.CloudKey, "source_type", ncdTypeSpecificAnalysis)
		return
	}
	counter.Success()
	_ = w.WriteOne(common.EnrichRaw(data, map[string]any{
		"cloud_project_key":     pm.CloudKey,
		"source_ncd_type":       ncdTypeSpecificAnalysis,
		"ncd_specific_analysis": true,
		"baseline_date":         baseline.Snapshot.Date.Format(time.RFC3339),
		"analysis_key":          baseline.AnalysisKey,
	}))
}

// sqcNewCodeType maps the SonarQube Server NCD type enum to the
// equivalent SonarQube Cloud "type" value accepted at ORG scope via
// PATCH /organizations/organizations/{key} (issue #136). The
// SonarCloud organization-default NCD does accept reference_branch
// and specific_analysis. The PROJECT-scope endpoint
// /api/new_code_periods/set does NOT — see sqcProjectNewCodeType.
var sqcNewCodeType = map[string]string{
	"NUMBER_OF_DAYS":    "days",
	"PREVIOUS_VERSION":  "previous_version",
	"REFERENCE_BRANCH":  "reference_branch",
	"SPECIFIC_ANALYSIS": "specific_analysis",
}

// projectScopeOrgDefaultNCD computes the (sonar.leak.period.type,
// sonar.leak.period) value pair that runSetNewCodePeriods uses as
// the fallback for projects whose SQS NCD type is not supported at
// SonarCloud project scope (issue #135). The pair is derived from
// the SQS global NCD extract so it matches the org-level default
// that runSetGlobalNewCodePeriod migrates. If SQS had no global NCD,
// or its global type isn't supported at SQC project scope, we fall
// back to SonarCloud's built-in default (previous_version), which
// is what a fresh SQC org uses.
func projectScopeOrgDefaultNCD(e *Executor) (typeValue string, value string) {
	const sqcBuiltinType, sqcBuiltinValue = "previous_version", "previous_version"
	items, err := readExtractItems(e, "getGlobalNewCodePeriod")
	if err != nil || len(items) == 0 {
		return sqcBuiltinType, sqcBuiltinValue
	}
	src := items[0].Data
	sqsType := extractField(src, "type")
	if sqsType == "DAYS" {
		sqsType = "NUMBER_OF_DAYS"
	}
	sqcType, mapped := sqcProjectNewCodeType[sqsType]
	if !mapped {
		return sqcBuiltinType, sqcBuiltinValue
	}
	v := extractAnyStr(src, "value")
	if sqcType == "previous_version" {
		v = "previous_version"
	}
	if v == "" {
		return sqcBuiltinType, sqcBuiltinValue
	}
	return sqcType, v
}

// sqcProjectNewCodeType maps the NCD types accepted by SonarCloud's
// PROJECT-scope /api/new_code_periods/set endpoint. As of May 2026
// only NUMBER_OF_DAYS and PREVIOUS_VERSION are accepted at project
// scope; REFERENCE_BRANCH and SPECIFIC_ANALYSIS are deliberately
// omitted so setNewCodePeriods skips them and the limitation
// surfaces in the PDF report (issue #135). collectNCDLimitations in
// the summary package maintains a mirror of this set.
var sqcProjectNewCodeType = map[string]string{
	"NUMBER_OF_DAYS":   "days",
	"PREVIOUS_VERSION": "previous_version",
}

// runSetGlobalNewCodePeriod propagates SonarQube Server's platform-wide
// new-code-period default to every SonarQube Cloud organization
// (issue #136).
//
// SonarCloud exposes the org-level NCD default through the
// Enterprise API: PATCH /organizations/{organizationId} on
// api.sonarcloud.io, with body { "defaultLeakPeriodType": "days",
// "defaultLeakPeriod": "30" }. The other endpoints we tried —
// /api/settings/set with sonar.leak.period.type and
// /api/new_code_periods/set?organization=<key> — both 400 with
// "can't be set at organization level" on current SonarCloud.
//
// The task therefore:
//
//  1. Looks up the org UUID for each migration-scope SQC org key
//     (regular sonarcloud.io base — /api/organizations/search).
//  2. PATCHes /organizations/{uuid} on the api.sonarcloud.io base
//     with defaultLeakPeriodType + defaultLeakPeriod set.
//
// PREVIOUS_VERSION is SQC's own default, so the task no-ops in that
// case to avoid useless API calls (issue #196 principle).
func runSetGlobalNewCodePeriod(ctx context.Context, e *Executor) error {
	ncdItems, err := readExtractItems(e, "getGlobalNewCodePeriod")
	if err != nil {
		return fmt.Errorf("setGlobalNewCodePeriod: reading getGlobalNewCodePeriod: %w", err)
	}
	if len(ncdItems) == 0 {
		e.Logger.Info("setGlobalNewCodePeriod: no global NCD extracted, nothing to migrate")
		return nil
	}
	src := ncdItems[0].Data
	sqsType := extractField(src, "type")
	if sqsType == "" {
		e.Logger.Info("setGlobalNewCodePeriod: SQS global NCD has no type, skipping")
		return nil
	}
	if sqsType == "DAYS" {
		sqsType = "NUMBER_OF_DAYS"
	}
	sqcType, mapped := sqcNewCodeType[sqsType]
	if !mapped {
		e.Logger.Warn("setGlobalNewCodePeriod: unmapped SQS NCD type, skipping",
			"source_type", sqsType)
		return nil
	}
	// Note: we do NOT short-circuit PREVIOUS_VERSION. The target SQC
	// org might already be at a non-default value (e.g. an operator
	// manually set "32 days" earlier); skipping would leave that
	// stale value in place. We always PATCH.
	value := extractAnyStr(src, "value")
	// SonarCloud's PATCH /organizations/organizations/{key} validates
	// the (defaultLeakPeriodType, defaultLeakPeriod) pair and rejects
	// previous_version with an empty defaultLeakPeriod
	// ("Invalid default leak period for type PREVIOUS_VERSION"). The
	// UI sends "previous_version" as the value too — mirror that.
	if sqcType == "previous_version" {
		value = "previous_version"
	}

	orgItems, _ := e.Store.ReadAll("generateOrganizationMappings")
	seen := make(map[string]struct{})
	counter := TaskCounterFromContext(ctx)

	// Build per-org outcomes so the report's Global Settings section
	// can render one row per (NCD, org) just like every other global
	// setting (issue #136 follow-up). The schema matches
	// setGlobalSettings's globalSettingResult; collectGlobalSettings
	// reads both tasks' outputs into the same Section.
	var outcomes []orgOutcome
	ncdSummary := "defaultLeakPeriodType=" + sqcType
	if value != "" {
		ncdSummary += ", defaultLeakPeriod=" + value
	}

	for _, o := range orgItems {
		orgKey := extractField(o, "sonarcloud_org_key")
		if shouldSkipOrg(orgKey) {
			continue
		}
		if _, dup := seen[orgKey]; dup {
			continue
		}
		seen[orgKey] = struct{}{}

		// Resolve the org's current name. SonarCloud's PATCH
		// endpoint requires the name field in the body even when
		// it's not changing — sending only defaultLeakPeriod fields
		// without name has been observed to be rejected. The regular
		// sonarcloud.io /api/organizations/search returns name (it
		// does NOT return the UUID, which is why we don't bother
		// with LookupID).
		orgName := orgKey // fallback if the lookup misses
		if orgs, err := e.Cloud.Organizations.Search(ctx, orgKey); err != nil {
			e.Logger.Warn("setGlobalNewCodePeriod: org name lookup failed, using key as name",
				"org", orgKey, "err", err)
		} else {
			for _, o := range orgs {
				if o.Key == orgKey && o.Name != "" {
					orgName = o.Name
					break
				}
			}
		}

		// PATCH /organizations/organizations/{key} on api.sonarcloud.io.
		// Pointer-based params: only the three fields we set end up
		// in the body, so SonarCloud keeps everything else (url,
		// avatar, description, ...) unchanged.
		e.Logger.Debug("setGlobalNewCodePeriod: PATCH /organizations/organizations/{key}",
			"org", orgKey, "name", orgName,
			"defaultLeakPeriodType", sqcType, "defaultLeakPeriod", value,
			"source_type", sqsType)
		// Always include defaultLeakPeriod (even when empty) so SQC
		// explicitly clears any previous value when the type is
		// previous_version. Pointer-to-empty-string sends
		// `"defaultLeakPeriod":""` in the JSON; nil omits the field
		// entirely. We want the former.
		params := cloud.UpdateOrganizationParams{
			Name:                  &orgName,
			DefaultLeakPeriodType: &sqcType,
			DefaultLeakPeriod:     &value,
		}
		if err := e.CloudAPI.Organizations.UpdateOrganization(ctx, orgKey, params); err != nil {
			failAPI(counter, e.Logger, "setGlobalNewCodePeriod failed", err,
				"org", orgKey, "type", sqcType)
			outcomes = append(outcomes, orgOutcome{
				Org: orgKey, Status: outcomeFailed, Reason: apiErrMessage(err),
				Detail: "Failed: " + apiErrMessage(err),
			})
			continue
		}
		counter.Success()
		outcomes = append(outcomes, orgOutcome{
			Org: orgKey, Status: outcomeApplied,
			Detail: "Applied (" + ncdSummary + ")",
		})
	}

	// Write a single record describing the migration so the report
	// section picks it up. Using key="newCodePeriod" — a synthetic
	// pseudo-setting-key — makes the row distinct from real settings
	// like sonar.exclusions in the Section's Name column.
	if len(outcomes) > 0 {
		w, err := e.Store.Writer("setGlobalNewCodePeriod")
		if err != nil {
			return err
		}
		rec := globalSettingResult{
			Key:      "newCodePeriod",
			Value:    value,
			Outcomes: outcomes,
		}
		b, _ := json.Marshal(rec)
		_ = w.WriteOne(b)
	}
	return nil
}

func runSetProjectTags(ctx context.Context, e *Executor) error {
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectMapping)
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		projectKeyMap[serverURL+key] = projectMapping{
			CloudKey: extractField(p, "cloud_project_key"),
		}
	}

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setProjectTags", "getProjectTags",
		func(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
			projectKey := extractField(item.Data, "projectKey")
			pm, ok := projectKeyMap[item.ServerURL+projectKey]
			if !ok || pm.CloudKey == "" {
				return nil
			}
			tags := extractStringArray(item.Data, "tags")
			if len(tags) == 0 {
				return nil
			}
			tagStr := strings.Join(tags, ",")
			e.Logger.Debug("project api call: POST /api/project_tags/set",
				"project", pm.CloudKey, "tags", tagStr, "tag_count", len(tags))
			if err := e.Cloud.Projects.SetTags(ctx, pm.CloudKey, tagStr); err != nil {
				failAPI(counter, e.Logger, "setProjectTags failed", err, "project", pm.CloudKey)
			} else {
				counter.Success()
			}
			_ = w.WriteOne(item.Data)
			return nil
		})
	return err
}

// builtinLinkNames maps the SonarQube Server built-in link `type`
// values to the display name SonarQube Cloud uses when creating the
// equivalent link. SQS returns an empty `name` for the four built-in
// kinds (the UI hardcodes the label), so on the migration side we
// have to synthesize one — otherwise /api/project_links/create
// rejects the POST with "Missing parameter: name" and the link
// silently vanishes (#228).
var builtinLinkNames = map[string]string{
	"homepage": "Home",
	"ci":       "Continuous integration",
	"issue":    "Issues",
	"scm":      "Sources",
}

// runSetProjectLinks migrates per-project links recorded in
// getProjectLinks to SonarQube Cloud via /api/project_links/create.
// One POST per link; failures are surfaced in the migration report
// (#228) as a yellow "Project link not migrated" Issue on the project.
//
// Idempotency: before each create call, the task lists existing
// links on the target project and skips when one with the same
// (name, url) is already present. Re-runs are therefore cheap and
// do not produce duplicates on SonarQube Cloud.
func runSetProjectLinks(ctx context.Context, e *Executor) error {
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectMapping)
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		projectKeyMap[serverURL+key] = projectMapping{CloudKey: extractField(p, "cloud_project_key")}
	}

	// Cache existing links per cloud project key so a project with N
	// SQS links only hits /api/project_links/search once. Guarded by
	// a mutex because forEachExtractItem fans out concurrently.
	existing := make(map[string]map[string]bool)
	var existingMu sync.Mutex
	hasExisting := func(ctx context.Context, cloudKey, name, urlStr string) bool {
		existingMu.Lock()
		defer existingMu.Unlock()
		known, ok := existing[cloudKey]
		if !ok {
			links, err := e.Cloud.Projects.ListLinks(ctx, cloudKey)
			if err != nil {
				logAPIWarn(e.Logger, "setProjectLinks: list existing failed (will attempt create)", err,
					"project", cloudKey)
				existing[cloudKey] = nil
				return false
			}
			known = make(map[string]bool, len(links))
			for _, l := range links {
				known[l.Name+"\x00"+l.URL] = true
			}
			existing[cloudKey] = known
		}
		return known[name+"\x00"+urlStr]
	}

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setProjectLinks", "getProjectLinks",
		func(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
			projectKey := extractField(item.Data, "projectKey")
			pm, ok := projectKeyMap[item.ServerURL+projectKey]
			if !ok || pm.CloudKey == "" {
				return nil
			}
			name := extractField(item.Data, "name")
			linkType := extractField(item.Data, "type")
			linkURL := extractField(item.Data, "url")
			if linkURL == "" {
				return nil
			}
			// SQS stores built-in links (homepage/ci/issue/scm) with
			// an empty `name`; SQC requires `name` on every create
			// call. Map the built-in type to its canonical display
			// name; for custom links (any other type) fall back to
			// the type slug, then to "Link" as a last resort.
			if name == "" {
				if v, ok := builtinLinkNames[linkType]; ok {
					name = v
				} else if linkType != "" {
					name = linkType
				} else {
					name = "Link"
				}
			}
			if hasExisting(ctx, pm.CloudKey, name, linkURL) {
				e.Logger.Info("setProjectLinks: link already exists, skipping",
					"project", pm.CloudKey, "name", name)
				counter.Success()
				_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
					"cloud_project_key": pm.CloudKey,
					"was_preexisting":   true,
				}))
				return nil
			}
			// `type` is not a POST parameter for /api/project_links/
			// create — SonarQube derives it from `name` for the four
			// built-in kinds and assigns a custom slug otherwise.
			// Forwarding our SQS-side `type` would either be ignored
			// (best case) or cause a validation error.
			params := cloud.CreateLinkParams{
				ProjectKey: pm.CloudKey,
				Name:       name,
				URL:        linkURL,
			}
			if err := e.Cloud.Projects.CreateLink(ctx, params); err != nil {
				failAPI(counter, e.Logger, "setProjectLinks failed", err,
					"project", pm.CloudKey, "name", name, "url", linkURL)
			} else {
				counter.Success()
			}
			_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
				"cloud_project_key": pm.CloudKey,
			}))
			return nil
		})
	return err
}

// migratedProjectLinkName is the display name of the synthetic project
// link added by runSetProjectSourceLink (#418), so Support (and anyone
// browsing the SonarQube Cloud project page) can immediately tell a
// project was created by the migration tool and trace it back to its
// SonarQube Server origin.
const migratedProjectLinkName = "SQS migrated project"

// projectSourceLinkURL builds the SonarQube Server dashboard deep link
// back to the original project, or "" when any component is missing.
// baseURL is the resolved public server base (see resolveSourceBaseURL).
func projectSourceLinkURL(baseURL, projectKey string) string {
	if baseURL == "" || projectKey == "" {
		return ""
	}
	base := strings.TrimRight(baseURL, "/")
	return fmt.Sprintf("%s/dashboard?id=%s", base, url.QueryEscape(projectKey))
}

// runSetProjectSourceLink adds a "SQS migrated project" link to every
// migrated SonarQube Cloud project, pointing back to the original
// SonarQube Server project's dashboard (#418). This lets Support (and
// anyone else) identify, from the SQC project page, which projects were
// created by the migration tool and where they came from.
//
// Idempotency: before each create call, the task lists existing links
// on the target project and skips when a link with the same name and
// URL is already present, so re-runs don't produce duplicates.
func runSetProjectSourceLink(ctx context.Context, e *Executor) error {
	counter := TaskCounterFromContext(ctx)
	err := forEachMigrateItem(ctx, e, "setProjectSourceLink", "createProjects",
		func(ctx context.Context, item json.RawMessage, w *common.ChunkWriter) error {
			if isFailedMigrateRecord(item) {
				return nil
			}
			cloudKey := extractField(item, "cloud_project_key")
			if cloudKey == "" {
				return nil
			}
			baseURL := resolveSourceBaseURL(e, extractField(item, "server_url"))
			linkURL := projectSourceLinkURL(baseURL, extractField(item, "key"))
			if linkURL == "" {
				return nil
			}
			links, err := e.Cloud.Projects.ListLinks(ctx, cloudKey)
			if err != nil {
				logAPIWarn(e.Logger, "setProjectSourceLink: list existing failed (will attempt create)", err,
					"project", cloudKey)
				links = nil
			}
			for _, l := range links {
				if l.Name == migratedProjectLinkName && l.URL == linkURL {
					e.Logger.Info("setProjectSourceLink: link already exists, skipping", "project", cloudKey)
					counter.Success()
					return w.WriteOne(common.EnrichRaw(item, map[string]any{"was_preexisting": true}))
				}
			}
			params := cloud.CreateLinkParams{
				ProjectKey: cloudKey,
				Name:       migratedProjectLinkName,
				URL:        linkURL,
			}
			if err := e.Cloud.Projects.CreateLink(ctx, params); err != nil {
				failAPI(counter, e.Logger, "setProjectSourceLink failed", err, "project", cloudKey, "url", linkURL)
			} else {
				counter.Success()
			}
			return w.WriteOne(item)
		})
	return err
}

// runSetProjectWebhooks migrates per-project webhooks recorded in
// getProjectWebhooks to SonarQube Cloud via /api/webhooks/create. One
// POST per webhook; failures surface as an orange "Webhook not
// migrated" Issue on the project in the migration report (#228).
//
// Idempotency: before creating, the task lists existing webhooks at
// the (org, project) scope and skips the create when one with the
// same (name, url) already exists. This makes re-runs cheap and
// avoids duplicate webhooks on SonarQube Cloud when migrate is
// resumed.
//
// Webhook secrets on SonarQube Server are stored only as a flag on the
// extracted record ({hasSecret: true}) — the value itself is not
// exposed by the source API. We don't forward a secret, so the
// migrated webhook on SonarQube Cloud is unsecured by default and the
// operator must rotate the secret manually post-migration.
func runSetProjectWebhooks(ctx context.Context, e *Executor) error {
	projects, _ := e.Store.ReadAll("createProjects")
	projectKeyMap := make(map[string]projectMapping)
	for _, p := range projects {
		if isFailedMigrateRecord(p) {
			continue
		}
		serverURL := extractField(p, "server_url")
		key := extractField(p, "key")
		projectKeyMap[serverURL+key] = projectMapping{
			CloudKey: extractField(p, "cloud_project_key"),
			OrgKey:   extractField(p, "sonarcloud_org_key"),
		}
	}

	// Cache existing webhooks per (org, project) to avoid an extra
	// list call per webhook record when a project has many webhooks.
	// Cleared between projects since the cache holds raw webhook data.
	type webhookScope struct{ org, project string }
	existing := make(map[webhookScope]map[string]bool)
	var existingMu sync.Mutex
	hasExisting := func(ctx context.Context, org, project, name, urlStr string) bool {
		existingMu.Lock()
		defer existingMu.Unlock()
		scope := webhookScope{org: org, project: project}
		known, ok := existing[scope]
		if !ok {
			webhooks, err := e.Cloud.Webhooks.List(ctx, cloud.ListWebhooksParams{
				Organization: org, Project: project,
			})
			if err != nil {
				logAPIWarn(e.Logger, "setProjectWebhooks: list existing failed (will attempt create)", err,
					"org", org, "project", project)
				existing[scope] = nil
				return false
			}
			known = make(map[string]bool, len(webhooks))
			for _, wh := range webhooks {
				known[wh.Name+"\x00"+wh.URL] = true
			}
			existing[scope] = known
		}
		return known[name+"\x00"+urlStr]
	}

	counter := TaskCounterFromContext(ctx)
	err := forEachExtractItem(ctx, e, "setProjectWebhooks", "getProjectWebhooks",
		func(ctx context.Context, item structure.ExtractItem, w *common.ChunkWriter) error {
			projectKey := extractField(item.Data, "projectKey")
			pm, ok := projectKeyMap[item.ServerURL+projectKey]
			if !ok || pm.CloudKey == "" || pm.OrgKey == "" {
				return nil
			}
			name := extractField(item.Data, "name")
			urlStr := extractField(item.Data, "url")
			if name == "" || urlStr == "" {
				return nil
			}
			if hasExisting(ctx, pm.OrgKey, pm.CloudKey, name, urlStr) {
				e.Logger.Info("setProjectWebhooks: webhook already exists, skipping",
					"project", pm.CloudKey, "name", name)
				counter.Success()
				_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
					"cloud_project_key": pm.CloudKey,
					"was_preexisting":   true,
				}))
				return nil
			}
			params := cloud.CreateWebhookParams{
				Organization: pm.OrgKey,
				Project:      pm.CloudKey,
				Name:         name,
				URL:          urlStr,
			}
			if err := e.Cloud.Webhooks.Create(ctx, params); err != nil {
				failAPI(counter, e.Logger, "setProjectWebhooks failed", err,
					"project", pm.CloudKey, "name", name, "url", urlStr)
			} else {
				counter.Success()
			}
			_ = w.WriteOne(common.EnrichRaw(item.Data, map[string]any{
				"cloud_project_key": pm.CloudKey,
			}))
			return nil
		})
	return err
}

type projectMapping struct {
	CloudKey string
	OrgKey   string
}

// extractProfilesList extracts the profiles array from a project mapping item.
func extractProfilesList(raw json.RawMessage) []map[string]any {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	profilesRaw, ok := obj["profiles"]
	if !ok {
		return nil
	}
	var profiles []map[string]any
	json.Unmarshal(profilesRaw, &profiles)
	return profiles
}

func getString(m map[string]any, key string) string {
	v, _ := m[key].(string)
	return v
}

func getBool(m map[string]any, key string) bool {
	v, _ := m[key].(bool)
	return v
}

// extractPermissions extracts the permissions array as []string.
func extractPermissions(raw json.RawMessage) []string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	permsRaw, ok := obj["permissions"]
	if !ok {
		return nil
	}
	var perms []string
	json.Unmarshal(permsRaw, &perms)
	return perms
}

// extractStringArray extracts a string array from JSON.
func extractStringArray(raw json.RawMessage, key string) []string {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil
	}
	arrRaw, ok := obj[key]
	if !ok {
		return nil
	}
	var arr []string
	json.Unmarshal(arrRaw, &arr)
	return arr
}

// runSetGlobalWebhooks migrates each SonarQube Server server-scoped
// webhook (the "global" webhooks in #230) by fanning the (name, url)
// pair out to every migrated SonarQube Cloud organization via
// /api/webhooks/create with no project parameter. Issue #230 O5.
//
// Idempotency: lists existing webhooks at each (org) scope before
// creating, skipping when one with the same (name, url) is already
// there. Same shape as runSetProjectWebhooks but with project=""
// so the webhook ends up org-scoped.
//
// Webhook secrets on SonarQube Server are stored only as a flag on
// the extracted record ({hasSecret: true}) — the value itself is
// not exposed by the source API — so migrated webhooks land
// unsecured and the operator has to rotate the secret manually.
func runSetGlobalWebhooks(ctx context.Context, e *Executor) error {
	webhooks, _ := readExtractItems(e, "getWebhooks")
	if len(webhooks) == 0 {
		e.Logger.Info("setGlobalWebhooks: no global webhooks extracted, nothing to migrate")
		return nil
	}
	// Build target org set from the org mapping JSONL, skipping orgs
	// the operator marked SKIPPED in the wizard.
	orgItems, _ := e.Store.ReadAll("generateOrganizationMappings")
	orgs := make(map[string]bool)
	for _, item := range orgItems {
		org := extractField(item, "sonarcloud_org_key")
		if !shouldSkipOrg(org) {
			orgs[org] = true
		}
	}
	if len(orgs) == 0 {
		e.Logger.Info("setGlobalWebhooks: no in-scope SQC organizations, nothing to migrate")
		return nil
	}

	existing := make(map[string]map[string]bool)
	var existingMu sync.Mutex
	hasExisting := func(ctx context.Context, org, name, urlStr string) bool {
		existingMu.Lock()
		defer existingMu.Unlock()
		known, ok := existing[org]
		if !ok {
			items, err := e.Cloud.Webhooks.List(ctx, cloud.ListWebhooksParams{Organization: org})
			if err != nil {
				logAPIWarn(e.Logger, "setGlobalWebhooks: list existing failed (will attempt create)", err, "org", org)
				existing[org] = nil
				return false
			}
			known = make(map[string]bool, len(items))
			for _, wh := range items {
				known[wh.Name+"\x00"+wh.URL] = true
			}
			existing[org] = known
		}
		return known[name+"\x00"+urlStr]
	}

	counter := TaskCounterFromContext(ctx)
	w, _ := e.Store.Writer("setGlobalWebhooks")
	for _, hook := range webhooks {
		name := extractField(hook.Data, "name")
		urlStr := extractField(hook.Data, "url")
		if name == "" || urlStr == "" {
			continue
		}
		for org := range orgs {
			if hasExisting(ctx, org, name, urlStr) {
				e.Logger.Info("setGlobalWebhooks: webhook already exists, skipping",
					"org", org, "name", name)
				counter.Success()
				if w != nil {
					_ = w.WriteOne(common.EnrichRaw(hook.Data, map[string]any{
						"sonarcloud_org_key": org,
						"was_preexisting":    true,
					}))
				}
				continue
			}
			err := e.Cloud.Webhooks.Create(ctx, cloud.CreateWebhookParams{
				Organization: org,
				Name:         name,
				URL:          urlStr,
			})
			if err != nil {
				failAPI(counter, e.Logger, "setGlobalWebhooks failed", err,
					"org", org, "name", name, "url", urlStr)
			} else {
				counter.Success()
			}
			if w != nil {
				_ = w.WriteOne(common.EnrichRaw(hook.Data, map[string]any{
					"sonarcloud_org_key": org,
				}))
			}
		}
	}
	return nil
}

// warnIfRecordsLookLikeGlobals reports a leaked global settings table, using
// the counts tallied while iterating rather than a second full read of the
// extract.
func (a *projectSettingsApplier) warnIfRecordsLookLikeGlobals() {
	a.perProjectMu.Lock()
	counts := make(perProjectRecordCounts, len(a.perProject))
	for k, v := range a.perProject {
		counts[k] = v
	}
	a.perProjectMu.Unlock()

	mean, min, max, ok := counts.looksLikeLeakedGlobals()
	if !ok {
		return
	}
	a.e.Logger.Warn("setProjectSettings: the per-project settings extract looks like a copy of the source's GLOBAL settings, not per-project overrides",
		"projects", len(counts),
		"records_per_project", fmt.Sprintf("%.2f", mean),
		"min_per_project", min,
		"max_per_project", max,
		"why_this_matters", "instance-scope-only keys are rejected by SonarQube Cloud, and project-settable ones are written as per-project overrides that shadow future org-level changes",
		"how_to_confirm", `GET api/settings/values?component=<project> on the source and check whether the records carry "inherited": true; if they do, re-run extract with a current build`)
}

// globalEntry is one customized SonarQube Server global setting that has to
// be written at project scope because SonarQube Cloud exposes it there and
// not at organization level.
type globalEntry struct {
	raw json.RawMessage
	def types.SettingDefinition
	key string
}

// bucketPropagatableGlobals groups the customized globals by target
// organization. A key is propagated to an org's projects only when Cloud
// defines it at project scope and NOT at org scope — the org-scope ones are
// setGlobalSettings' job. Computed once per org rather than per project.
func (a *projectSettingsApplier) bucketPropagatableGlobals(customizedGlobals []json.RawMessage) map[string][]globalEntry {
	bucketByOrg := make(map[string][]globalEntry)
	for org, projectDefs := range a.projectDefsByOrg {
		orgDefs := a.defsByOrg[org]
		for _, raw := range customizedGlobals {
			key := extractField(raw, "key")
			if key == "" {
				continue
			}
			def, atProject := projectDefs[key]
			if !atProject {
				continue
			}
			if _, atOrg := orgDefs[key]; atOrg {
				continue // setGlobalSettings handles this one
			}
			bucketByOrg[org] = append(bucketByOrg[org], globalEntry{raw: raw, def: def, key: key})
		}
	}
	return bucketByOrg
}

// propagateOne writes a single customized global to a single project.
func (a *projectSettingsApplier) propagateOne(ctx context.Context, pm projectMapping, entry globalEntry) error {
	a.e.Logger.Debug("setProjectSettings: propagating SQS global to project",
		"project", pm.CloudKey, "key", entry.key, "org", pm.OrgKey)

	// Retry through the SQC project-indexing window (#334). Same hazard as
	// the setGlobalSettings fan-out.
	err := retryOnProjectNotFound(ctx, a.e.Logger, func() error {
		return applySettingByDef(ctx, a.e, pm.CloudKey, pm.OrgKey, entry.raw, entry.key, entry.def, true)
	}, "endpoint", "/api/settings/set", "project", pm.CloudKey, "org", pm.OrgKey, "setting_key", entry.key)

	switch {
	case errors.Is(err, errSettingEmpty):
		return nil
	case sqapi.IsProjectLevelRejection(err):
		// Same verdict and same memo as the per-record path: log the key
		// once and abandon it for every remaining project.
		a.counter.FailAPI(err)
		if a.rejectedKeys.mark(entry.key) {
			logAPIWarn(a.e.Logger, "setProjectSettings: global setting cannot be set at project scope on SonarQube Cloud, abandoning it for the remaining projects", err,
				"project", pm.CloudKey, "setting", entry.key)
		}
	case err != nil:
		failAPI(a.counter, a.e.Logger, "setProjectSettings: global propagation failed", err,
			"project", pm.CloudKey, "setting", entry.key)
	default:
		a.counter.Success()
	}
	return nil
}

// skipPropagation reports whether this (project, global) pair should not be
// written: either the project already carries an explicit SonarQube Server
// override for the key, or SonarQube Cloud has already rejected the key at
// project scope earlier in this run.
//
// The second check shares the per-record loop's verdict. Without it the
// post-pass re-ran every rejected key against every remaining project,
// reproducing the very warning storm this task now avoids on the per-record
// path — 49 keys x 1,142 projects in the incident that prompted the fix.
func (a *projectSettingsApplier) skipPropagation(pm projectMapping, entry globalEntry, coverSet map[string]bool) bool {
	if coverSet[entry.key] {
		a.e.Logger.Debug("setProjectSettings: per-project override wins, skipping global propagation",
			"project", pm.CloudKey, "key", entry.key, "org", pm.OrgKey)
		return true
	}
	if a.rejectedKeys.has(entry.key) {
		a.rejectedKeys.mark(entry.key)
		a.counter.FailWith(FailureByDesign)
		return true
	}
	return false
}
