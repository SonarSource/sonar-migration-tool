// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
)

// The migrate phase of transfer must be limited to the projects the
// transfer matched. Before this, ProjectKeyFilter was left empty, so migrate
// migrated every project structure found in the export directory — which,
// for a reused directory, merges an earlier full extract (or earlier
// transfers of other projects) with this run's partial one.
//
// The filter is built from the matched keys, not the raw pattern: a broad
// pattern such as BANKING_.+ would also select a stale project left in the
// directory by an earlier extract that no longer exists on the source.
func TestTransferMigrateConfig_FilterIsExactlyTheMatchedKeys(t *testing.T) {
	keys := []string{"BANKING_core", "BANKING_web.v2", "i171981_dev-build-test_gradle-publish-jdk21"}
	cfg := transferMigrateConfig(transferConfig{projectKey: "BANKING_.+|i171981_.+"}, keys)

	re, err := extract.CompileProjectKeyPattern(cfg.ProjectKeyFilter)
	if err != nil {
		t.Fatalf("ProjectKeyFilter %q does not compile: %v", cfg.ProjectKeyFilter, err)
	}
	for _, k := range keys {
		if !re.MatchString(k) {
			t.Errorf("matched key %q is not selected by ProjectKeyFilter %q", k, cfg.ProjectKeyFilter)
		}
	}
	for _, k := range []string{
		"BANKING_deleted", // matches the raw pattern, not matched this run
		"BANKING_webXv2",  // the "." in a key is literal
		"BANKING_core-api",
		"old-BANKING_core",
	} {
		if re.MatchString(k) {
			t.Errorf("key %q must not be selected by ProjectKeyFilter %q", k, cfg.ProjectKeyFilter)
		}
	}
}

// An empty matched-key list must not turn into an empty ProjectKeyFilter,
// which migrate reads as "no filter" and would migrate every project.
func TestTransferMigrateConfig_EmptyKeysFailClosed(t *testing.T) {
	for _, keys := range [][]string{nil, {}} {
		cfg := transferMigrateConfig(transferConfig{projectKey: ".*"}, keys)
		if cfg.ProjectKeyFilter == "" {
			t.Fatal("ProjectKeyFilter is empty for an empty key list — migrate would migrate every project")
		}
		re, err := extract.CompileProjectKeyPattern(cfg.ProjectKeyFilter)
		if err != nil {
			t.Fatalf("ProjectKeyFilter %q does not compile: %v", cfg.ProjectKeyFilter, err)
		}
		for _, k := range []string{"", "a", "my-project", "BANKING_core"} {
			if re.MatchString(k) {
				t.Errorf("empty key list: ProjectKeyFilter %q matches %q", cfg.ProjectKeyFilter, k)
			}
		}
	}
}

// The rest of the transfer settings still reach migrate.
func TestTransferMigrateConfig_PassesTargetSettings(t *testing.T) {
	cfg := transferConfig{
		projectKey:    "p",
		targetURL:     "https://sc-staging.example.com/",
		targetToken:   "tok",
		exportDir:     "/tmp/x",
		skipIssueSync: true,
	}
	got := transferMigrateConfig(cfg, []string{"p"})
	if got.URL != cfg.targetURL || got.Token != cfg.targetToken || got.ExportDirectory != cfg.exportDir || !got.SkipIssueSync {
		t.Errorf("target settings not carried over: %+v", got)
	}
	if len(got.TargetTasks) != len(transferTargetTasks) {
		t.Errorf("TargetTasks = %v, want transferTargetTasks", got.TargetTasks)
	}
}
