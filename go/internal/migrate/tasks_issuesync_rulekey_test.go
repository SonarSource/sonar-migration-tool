// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import "testing"

func TestCloudRuleKey(t *testing.T) {
	cases := map[string]string{
		"java:S1228":                     "java:S1228",                             // native SonarQube Cloud repo
		"external_eslint:no-unused-vars": "external_eslint:no-unused-vars",         // already external
		"hunter-agent:auth-session-abc":  "external_hunter-agent:auth-session-abc", // replayed as external
		"":                               "",
	}
	for in, want := range cases {
		if got := cloudRuleKey(in); got != want {
			t.Errorf("cloudRuleKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestIssueLinesFallBackToLine(t *testing.T) {
	withRange := []byte(`{"line":3,"textRange":{"startLine":3,"endLine":5}}`)
	lineOnly := []byte(`{"line":24}`)
	none := []byte(`{}`)
	if s, e := issueStartLine(withRange), issueEndLine(withRange); s != 3 || e != 5 {
		t.Errorf("textRange: got %d-%d, want 3-5", s, e)
	}
	if s, e := issueStartLine(lineOnly), issueEndLine(lineOnly); s != 24 || e != 24 {
		t.Errorf("line only: got %d-%d, want 24-24", s, e)
	}
	if s, e := issueStartLine(none), issueEndLine(none); s != 0 || e != 0 {
		t.Errorf("no location: got %d-%d, want 0-0", s, e)
	}
}
