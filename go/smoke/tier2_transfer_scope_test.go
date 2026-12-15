//go:build smoke

// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package smoke

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// TestTier2_TransferReusedExportDir guards the transfer project-scope
// regression: transfer's migrate phase used to receive no project filter,
// so it migrated every project structure found in the export directory.
// structure merges every extract in the directory (the latest full one plus
// every newer partial one, or all partials when there is no full one), so
// transferring one project into a directory that already held another
// project's extract migrated both.
//
// The test extracts two projects into one directory, transfers only the
// first into that same directory, and asserts that migrate created only the
// first. It needs a second real source project, so it skips unless
// SMOKE_SECOND_PROJECT_KEY is set.
func TestTier2_TransferReusedExportDir(t *testing.T) {
	cfg := tier2Setup(t)
	projectKey := tier2ProjectKey(t)
	secondKey := strings.TrimSpace(os.Getenv("SMOKE_SECOND_PROJECT_KEY"))
	if secondKey == "" {
		t.Skip("SMOKE_SECOND_PROJECT_KEY not set — set it to a second real source project key to run the reused-export-directory transfer check")
	}
	if secondKey == projectKey {
		t.Fatalf("SMOKE_SECOND_PROJECT_KEY must differ from SMOKE_PROJECT_KEY (both %q)", projectKey)
	}
	exportDir := t.TempDir()
	both := regexp.QuoteMeta(projectKey) + "|" + regexp.QuoteMeta(secondKey)

	t.Run("extract_both_projects", func(t *testing.T) {
		defer track(t, "2C", "extract_both_projects")()
		res := runCLI(t, "extract",
			"--config", cfg.path,
			"--export_directory", exportDir,
			"--project_key_regexp", both,
		)
		requireExit(t, res, 0, "extract_both_projects")
	})

	t.Run("transfer_one_project", func(t *testing.T) {
		defer track(t, "2C", "transfer_one_project")()
		// CAUTION: transfer uses --export_dir, not --export_directory.
		res := runCLI(t, "transfer",
			"--config", cfg.path,
			"--project_key_regexp", regexp.QuoteMeta(projectKey),
			"--export_dir", exportDir,
		)
		requireExit(t, res, 0, "transfer_one_project")
		assertNoPanics(t, res.combined())
	})

	t.Run("only_the_transferred_project_was_migrated", func(t *testing.T) {
		defer track(t, "2C", "only_the_transferred_project_was_migrated")()
		runDir := latestRunDir(t, exportDir)
		rows := readRunRows(t, runDir, "createProjects")
		if len(rows) == 0 {
			t.Fatalf("transfer wrote no createProjects records under %q", runDir)
		}
		for _, r := range rows {
			key, _ := r["key"].(string)
			if key != projectKey {
				t.Errorf("transfer --project_key_regexp %q migrated %q, which was only in the export directory from the earlier extract — migrate is not honouring the transfer's project pattern", projectKey, key)
			}
		}
	})
}
