// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/extract"
)

// The migrate phase of transfer must be limited to the transfer's own
// project pattern. Before this, ProjectKeyFilter was left empty, so migrate
// migrated every project structure found in the export directory — which,
// for a reused directory, merges an earlier full extract (or earlier
// transfers of other projects) with this run's partial one.
func TestTransferMigrateConfig_CarriesProjectKeyFilter(t *testing.T) {
	for _, pattern := range []string{
		"i171981_dev-build-test_gradle-publish-jdk21",
		"BANKING_.+",
	} {
		t.Run(pattern, func(t *testing.T) {
			got := transferMigrateConfig(transferConfig{projectKey: pattern})
			if got.ProjectKeyFilter != pattern {
				t.Fatalf("ProjectKeyFilter = %q, want the transfer pattern %q", got.ProjectKeyFilter, pattern)
			}
		})
	}
}

// Migrate must select exactly the keys transfer's extract phase matched:
// both sides compile the pattern with the same full-match anchoring, so a
// literal key never matches a longer key that merely contains it.
func TestTransferMigrateConfig_FilterMatchesLikeExtract(t *testing.T) {
	const pattern = "my-project"
	cfg := transferMigrateConfig(transferConfig{projectKey: pattern})

	migrateRe, err := extract.CompileProjectKeyPattern(cfg.ProjectKeyFilter)
	if err != nil {
		t.Fatal(err)
	}
	extractRe, err := anchoredProjectKeyPattern(pattern)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"my-project", "my-project-api", "old-my-project", "other"} {
		if m, x := migrateRe.MatchString(key), extractRe.MatchString(key); m != x {
			t.Errorf("key %q: migrate match=%v, extract match=%v — the phases disagree", key, m, x)
		}
	}
	if !migrateRe.MatchString("my-project") || migrateRe.MatchString("my-project-api") {
		t.Errorf("pattern %q must match only itself", pattern)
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
	got := transferMigrateConfig(cfg)
	if got.URL != cfg.targetURL || got.Token != cfg.targetToken || got.ExportDirectory != cfg.exportDir || !got.SkipIssueSync {
		t.Errorf("target settings not carried over: %+v", got)
	}
	if len(got.TargetTasks) != len(transferTargetTasks) {
		t.Errorf("TargetTasks = %v, want transferTargetTasks", got.TargetTasks)
	}
}
