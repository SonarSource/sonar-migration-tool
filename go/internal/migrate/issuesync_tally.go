// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"encoding/json"
	"iter"
	"sort"

	"github.com/sonar-solutions/sonar-migration-tool/internal/structure"
)

// IssueSyncTally computes, from the extract alone, which source issues the
// syncIssueMetadata task would try to synchronise — per project, with the
// same eligibility rule (hasManualChanges) and the same reason breakdown the
// real task logs and records. It backs the predictive report's issue-sync
// line, so the forecast and the migration agree on who counts.
//
// What it cannot know is whether each eligible issue finds a unique Cloud
// counterpart: that depends on the Cloud analysis. Records() therefore
// assumes every eligible issue matches (synced == actionable, zero
// line_mismatch / not_found), exactly like the predictive hotspot sync.
//
// Not safe for concurrent use.
type IssueSyncTally struct {
	ruleDefaults *ruleTagDefaults
	perProject   map[string]*projectSyncStats
}

// NewIssueSyncTally builds a tally whose rule-default tag index comes from
// the given getRuleDetails records — the same index the real sync uses to
// tell user-added tags from rule defaults.
func NewIssueSyncTally(ruleDetails iter.Seq[structure.ExtractItem]) *IssueSyncTally {
	return &IssueSyncTally{
		ruleDefaults: newRuleTagDefaults(ruleDetails),
		perProject:   map[string]*projectSyncStats{},
	}
}

// Add counts one getProjectIssuesFull record toward cloudKey's project.
// CLOSED and FIXED issues are excluded, as in the real sync.
func (t *IssueSyncTally) Add(cloudKey string, item structure.ExtractItem) {
	iss, outcome := matchableFromExtract(item.ServerURL, item.Data, t.ruleDefaults)
	if outcome != extractIssueKept {
		return
	}
	stats, ok := t.perProject[cloudKey]
	if !ok {
		stats = &projectSyncStats{}
		t.perProject[cloudKey] = stats
	}
	stats.SourceTotal++
	if !hasManualChanges(iss) {
		return
	}
	stats.Actionable++
	stats.A++
	stats.Reasons.add(iss)
}

// Records returns one syncIssueMetadata record per project that has at
// least one eligible issue, sorted by cloud project key.
func (t *IssueSyncTally) Records() []json.RawMessage {
	keys := make([]string, 0, len(t.perProject))
	for k, s := range t.perProject {
		if s.Actionable > 0 {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]json.RawMessage, 0, len(keys))
	for _, k := range keys {
		out = append(out, issueSyncRecord(k, *t.perProject[k]))
	}
	return out
}
