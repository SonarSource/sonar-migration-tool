// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package common

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

type testBranch struct {
	name     string
	isMain   bool
	analyzed time.Time
}

func testView(b testBranch) (string, bool, time.Time) { return b.name, b.isMain, b.analyzed }

func names(bs []testBranch) []string {
	out := make([]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, b.name)
	}
	return out
}

func TestIsReleaseBranchName(t *testing.T) {
	for name, want := range map[string]bool{
		"release/2.0": true,
		"Release-1.0": true,
		"release":     true,
		"feature/x":   false,
		"prerelease":  false,
		"RELEASE":     false,
		"":            false,
	} {
		assert.Equal(t, want, IsReleaseBranchName(name), name)
	}
}

func TestIsPriorityBranchName(t *testing.T) {
	for name, want := range map[string]bool{
		"main":    true,
		"master":  true,
		"develop": true,
		"Main":    false,
		"dev":     false,
		"":        false,
	} {
		assert.Equal(t, want, IsPriorityBranchName(name), name)
	}
}

func TestMatchesAnyGlob(t *testing.T) {
	assert.False(t, MatchesAnyGlob("feature/x", nil))
	assert.True(t, MatchesAnyGlob("feature/x", []string{"hotfix/*", "feature/*"}))
	assert.False(t, MatchesAnyGlob("bugfix/x", []string{"hotfix/*", "feature/*"}))
	// A malformed pattern never matches and never panics.
	assert.False(t, MatchesAnyGlob("a", []string{"["}))
}

func TestExcludeBranchesByGlob(t *testing.T) {
	now := time.Now()
	in := []testBranch{
		{"main", true, now},
		{"feature/a", false, now},
		{"feature/b", false, now},
		{"release/1", false, now},
	}

	// No patterns: input returned as is.
	assert.Equal(t, in, ExcludeBranchesByGlob(in, nil, testView))

	got := ExcludeBranchesByGlob(in, []string{"feature/*"}, testView)
	assert.Equal(t, []string{"main", "release/1"}, names(got))

	// The main branch is kept even when a pattern matches it.
	got = ExcludeBranchesByGlob(in, []string{"main", "release/*"}, testView)
	assert.Equal(t, []string{"main", "feature/a", "feature/b"}, names(got))
}

func TestCapBranchesBy_UnderCap(t *testing.T) {
	in := []testBranch{{"main", true, time.Now()}, {"x", false, time.Now()}}
	kept, dropped := CapBranchesBy(in, 2, testView)
	assert.Equal(t, in, kept)
	assert.Empty(t, dropped)
}

func TestCapBranchesBy_PriorityOrder(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	at := func(days int) time.Time { return base.AddDate(0, 0, days) }
	in := []testBranch{
		{"old-feature", false, at(1)},
		{"release/1.0", false, at(2)},
		{"new-feature", false, at(30)},
		{"Release-2.0", false, at(20)},
		{"trunk", true, at(0)},
		{"develop", false, at(0)},
		{"mid-feature", false, at(10)},
	}

	kept, dropped := CapBranchesBy(in, 5, testView)

	// main/develop first, then releases newest first, then the rest newest first.
	assert.Equal(t, []string{"trunk", "develop", "Release-2.0", "release/1.0", "new-feature"}, names(kept))
	assert.Equal(t, []string{"mid-feature", "old-feature"}, names(dropped))
}

func TestCapBranchesBy_StableOnEqualDates(t *testing.T) {
	same := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	in := []testBranch{{"main", true, same}}
	for i := 0; i < 5; i++ {
		in = append(in, testBranch{fmt.Sprintf("f%d", i), false, same})
	}
	kept, dropped := CapBranchesBy(in, 3, testView)
	assert.Equal(t, []string{"main", "f0", "f1"}, names(kept))
	assert.Equal(t, []string{"f2", "f3", "f4"}, names(dropped))
}

func TestResolveExcludeBranches(t *testing.T) {
	src, tgt, top := []string{"src/*"}, []string{"tgt/*"}, []string{"top/*"}
	assert.Equal(t, tgt, ResolveExcludeBranches(src, tgt, top), "target wins")
	assert.Equal(t, src, ResolveExcludeBranches(src, nil, top), "source when no target")
	assert.Equal(t, top, ResolveExcludeBranches(nil, nil, top), "top-level otherwise")
	assert.Nil(t, ResolveExcludeBranches(nil, nil, nil))
}

func TestExcludeBranchesConflict(t *testing.T) {
	assert.NoError(t, ExcludeBranchesConflict(nil, nil))
	assert.NoError(t, ExcludeBranchesConflict([]string{"a"}, nil))
	assert.NoError(t, ExcludeBranchesConflict(nil, []string{"a"}))
	assert.NoError(t, ExcludeBranchesConflict([]string{"a", "b"}, []string{"a", "b"}))
	assert.NoError(t, ExcludeBranchesConflict([]string{"a", "b"}, []string{"b", "a"}), "order does not matter")
	assert.NoError(t, ExcludeBranchesConflict([]string{"a", "b"}, []string{"b", "a", "a"}), "repeats do not matter")
	err := ExcludeBranchesConflict([]string{"a"}, []string{"b"})
	if assert.Error(t, err) {
		assert.Contains(t, err.Error(), "source.exclude_branches")
		assert.Contains(t, err.Error(), "target.exclude_branches")
	}
}
