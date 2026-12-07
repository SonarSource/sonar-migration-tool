// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package predict

import (
	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
	"github.com/sonar-solutions/sonar-migration-tool/internal/migrate"
	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// synthesizeSyncIssueMetadata forecasts the issue-metadata sync: for each
// project it counts the extracted source issues that real migrate would
// sync (accepted / false-positive / won't-fix status, manual severity,
// user-added tags, or comments), with the per-reason breakdown, and writes
// one syncIssueMetadata record per project so the existing report path
// renders the "issues with manual changes" line in the predictive report.
//
// Eligibility is computed by migrate.IssueSyncTally — the same rule the
// real task applies — so it is exact. Matching onto Cloud issues is not
// predictable, so every eligible issue is assumed to match (see
// IssueSyncTally). Issues are streamed rather than loaded: an instance's
// issue extract can be far larger than its hotspot extract.
func synthesizeSyncIssueMetadata(exportDir, runDir string, extractMapping structure.ExtractMapping) error {
	store := common.NewDataStore(runDir)
	projects, err := store.ReadAll("createProjects")
	if err != nil || len(projects) == 0 {
		return nil
	}
	cloudByProject := buildCloudByProject(projects)

	tally := migrate.NewIssueSyncTally(structure.ExtractItems(exportDir, extractMapping, "getRuleDetails"))
	for item := range structure.ExtractItems(exportDir, extractMapping, "getProjectIssuesFull") {
		sourceKey := jsonStringField(item.Data, "projectKey")
		if sourceKey == "" {
			sourceKey = jsonStringField(item.Data, "project")
		}
		cloudKey := cloudByProject[projID{item.ServerURL, sourceKey}]
		if cloudKey == "" {
			continue
		}
		tally.Add(cloudKey, item)
	}

	records := tally.Records()
	if len(records) == 0 {
		return nil
	}
	w, err := store.Writer("syncIssueMetadata")
	if err != nil {
		return err
	}
	for _, rec := range records {
		if err := w.WriteOne(rec); err != nil {
			return err
		}
	}
	return nil
}
