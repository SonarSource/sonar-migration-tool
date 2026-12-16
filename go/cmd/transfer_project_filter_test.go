// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import "testing"

// transfer's structure step keeps only the projects it migrates: the keys
// this run matched and extracted, on the configured source server.
func TestTransferProjectFilter(t *testing.T) {
	keep := transferProjectFilter(
		transferConfig{sourceURL: "https://sq.example.com"}, // no trailing slash
		[]string{"my-project", "BANKING_core"},
	)
	cases := []struct {
		serverURL, key string
		want           bool
	}{
		{"https://sq.example.com/", "my-project", true}, // extract stores the URL with a trailing slash
		{"https://sq.example.com", "my-project", true},
		{"https://sq.example.com/", "BANKING_core", true},
		{"HTTPS://SQ.example.com/", "my-project", true}, // scheme and host are case-insensitive
		{"https://sq.example.com/", "my-project-api", false},
		{"https://sq.example.com/", "other", false},
		{"https://other-sq.example.com/", "my-project", false}, // another server's extract in the directory
	}
	for _, c := range cases {
		if got := keep(c.serverURL, c.key); got != c.want {
			t.Errorf("keep(%q, %q) = %v, want %v", c.serverURL, c.key, got, c.want)
		}
	}
}

// A project left in a reused export directory by an earlier extract can
// still match a broad pattern after it is deleted from the source. The
// filter is the matched key set, not the pattern, so it is dropped.
func TestTransferProjectFilter_StaleKeyMatchingPattern(t *testing.T) {
	keep := transferProjectFilter(transferConfig{projectKey: "BANKING_.+", sourceURL: "https://sq.example.com/"}, []string{"BANKING_core"})
	if keep("https://sq.example.com/", "BANKING_deleted") {
		t.Error("a key that matches the pattern but was not matched on the source this run must be dropped")
	}
}
