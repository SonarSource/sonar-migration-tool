// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package common

import (
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// MaxBranchesPerProject is the hard cap on the number of long-lived branches
// migrated per project (#584) — a safeguard against projects with too many
// branches (little branch housekeeping, or a branch selection filter that
// casts too wide a net) making a migrate/transfer run too slow and putting too
// much API pressure on SonarQube Cloud. Not user-facing by design: a single
// constant, easy to revisit in one place.
//
// It lives here because extract applies the same cap, with the same selection,
// to the branches it fetches per-branch data for: fetching files, issues and
// blame for a branch migrate will drop is pure waste, and on an instance with
// millions of files it is hours.
const MaxBranchesPerProject = 10

// releaseBranchPattern identifies long-lived release branches (#584):
// "Release" or "release" followed by anything, e.g. "release/2.0",
// "Release-1.0".
var releaseBranchPattern = regexp.MustCompile(`^[Rr]elease`)

// IsReleaseBranchName reports whether name looks like a release branch.
func IsReleaseBranchName(name string) bool { return releaseBranchPattern.MatchString(name) }

// IsPriorityBranchName reports whether name is one of the branch names always
// prioritized ahead of release branches and everything else (#584). Exact-case
// match: the main branch itself is already covered by the isMain flag
// regardless of its name, so this only needs to catch additional long-lived
// branches literally named "master" or "develop".
func IsPriorityBranchName(name string) bool {
	switch name {
	case "main", "master", "develop":
		return true
	}
	return false
}

// MatchesAnyGlob reports whether name matches any of the glob patterns.
func MatchesAnyGlob(name string, patterns []string) bool {
	for _, p := range patterns {
		if matched, _ := filepath.Match(p, name); matched {
			return true
		}
	}
	return false
}

// BranchView reads the three facts branch selection needs out of a caller's own
// branch type, so extract and migrate, whose branch records differ, share one
// implementation instead of two that can drift apart.
type BranchView[T any] func(T) (name string, isMain bool, analyzed time.Time)

// ExcludeBranchesByGlob drops every non-main branch whose name matches one of
// patterns (--exclude_branches). The main branch is always kept.
func ExcludeBranchesByGlob[T any](branches []T, patterns []string, view BranchView[T]) []T {
	if len(patterns) == 0 {
		return branches
	}
	var kept []T
	for _, b := range branches {
		name, isMain, _ := view(b)
		if !isMain && MatchesAnyGlob(name, patterns) {
			continue
		}
		kept = append(kept, b)
	}
	return kept
}

// CapBranchesBy enforces MaxBranchesPerProject (#584): a hard safeguard on how
// many long-lived branches one project migrates, regardless of how many survive
// main-first sorting and glob/regexp/date filtering upstream.
//
// Branches are kept in priority order: the main branch and any branch literally
// named "master" or "develop" first, then release branches most-recently-
// analyzed first, then everything else most-recently-analyzed first. Returns
// the branches to keep (at most maxBranches) and the branches the cap dropped,
// so the caller can report them.
func CapBranchesBy[T any](branches []T, maxBranches int, view BranchView[T]) (kept, dropped []T) {
	if len(branches) <= maxBranches {
		return branches, nil
	}
	var primary, release, rest []T
	for _, b := range branches {
		name, isMain, _ := view(b)
		switch {
		case isMain || IsPriorityBranchName(name):
			primary = append(primary, b)
		case IsReleaseBranchName(name):
			release = append(release, b)
		default:
			rest = append(rest, b)
		}
	}
	byRecency := func(a, b T) int {
		_, _, da := view(a)
		_, _, db := view(b)
		switch {
		case da.After(db):
			return -1
		case da.Before(db):
			return 1
		default:
			return 0
		}
	}
	slices.SortStableFunc(release, byRecency)
	slices.SortStableFunc(rest, byRecency)
	ordered := append(append(primary, release...), rest...)
	return ordered[:maxBranches], ordered[maxBranches:]
}
