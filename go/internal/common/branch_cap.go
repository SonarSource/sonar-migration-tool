// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package common

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"time"
)

// MaxBranchesPerProject is the default cap on the number of long-lived branches
// migrated per project (#584), overridable with max_number_of_branches (#716)
// — a safeguard against projects with too many
// branches (little branch housekeeping, or a branch selection filter that
// casts too wide a net) making a migrate/transfer run too slow and putting too
// much API pressure on SonarQube Cloud. Migration time grows roughly linearly
// with the number of branches, so raise the limit knowingly.
//
// It lives here because extract applies the same cap, with the same selection,
// to the branches it fetches per-branch data for: fetching files, issues and
// blame for a branch migrate will drop is pure waste, and on an instance with
// millions of files it is hours.
const MaxBranchesPerProject = 10

// DefaultMaxNumberOfBranches is the per-project branch limit when
// max_number_of_branches is unset or 0 (#716). It is the former hard cap
// MaxBranchesPerProject, which stays as an alias so existing references keep
// meaning "the default".
const DefaultMaxNumberOfBranches = MaxBranchesPerProject

// ResolveMaxNumberOfBranches returns n, or DefaultMaxNumberOfBranches when n
// is not positive (unset).
func ResolveMaxNumberOfBranches(n int) int {
	if n > 0 {
		return n
	}
	return DefaultMaxNumberOfBranches
}

// ValidateMaxNumberOfBranches rejects a negative max_number_of_branches. 0 is
// not an error: it means "use the default" (#716).
func ValidateMaxNumberOfBranches(n int) error {
	if n < 0 {
		return fmt.Errorf("max_number_of_branches must be >= 0 (0 = default %d), got %d", DefaultMaxNumberOfBranches, n)
	}
	return nil
}

// ResolveMaxNumberOfBranchesConfig resolves a unified config file's
// max_number_of_branches like ResolveExcludeBranches: target, else source,
// else top-level. 0 means unset at every level. Extract and migrate must see
// the same limit, or extract could skip data for a branch migrate keeps.
func ResolveMaxNumberOfBranchesConfig(source, target, topLevel int) int {
	switch {
	case target != 0:
		return target
	case source != 0:
		return source
	}
	return topLevel
}

// MaxNumberOfBranchesConflict returns an error when a unified config file sets
// source.max_number_of_branches and target.max_number_of_branches to different
// non-zero values: extract and migrate have to apply the same limit.
func MaxNumberOfBranchesConflict(source, target int) error {
	if source == 0 || target == 0 || source == target {
		return nil
	}
	return fmt.Errorf("source.max_number_of_branches (%d) and target.max_number_of_branches (%d) differ: "+
		"extract applies migrate's branch limit, so both must be the same; "+
		"set only one of them, or the top-level max_number_of_branches", source, target)
}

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

// CapBranchesBy enforces the per-project branch limit (#584, #716): a safeguard on how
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

// ResolveExcludeBranches resolves a unified config file's exclude_branches the
// same way for extract and migrate: target.exclude_branches, else
// source.exclude_branches, else the top-level field. Both commands must use
// this one rule, because extract applies migrate's branch cap after the
// exclusions: if the two saw different patterns, extract could skip data for a
// branch migrate then keeps, and the cap could drop a branch extract fetched.
// ExcludeBranchesConflict rejects files where source and target disagree.
func ResolveExcludeBranches(source, target, topLevel []string) []string {
	switch {
	case len(target) > 0:
		return target
	case len(source) > 0:
		return source
	}
	return topLevel
}

// ExcludeBranchesConflict returns an error when a unified config file sets both
// source.exclude_branches and target.exclude_branches to different patterns.
// There is no valid reading of such a file: extract and migrate have to
// exclude the same branches (see ResolveExcludeBranches). Order and repeats do
// not matter: ["a","b"] and ["b","a","a"] exclude the same branches.
func ExcludeBranchesConflict(source, target []string) error {
	if len(source) == 0 || len(target) == 0 || slices.Equal(patternSet(source), patternSet(target)) {
		return nil
	}
	return fmt.Errorf("source.exclude_branches %q and target.exclude_branches %q differ: "+
		"extract applies migrate's %d-branch cap after the exclusions, so both must exclude the same branches; "+
		"set only one of them, or the top-level exclude_branches", source, target, MaxBranchesPerProject)
}

// patternSet returns a sorted copy of patterns without repeats.
func patternSet(patterns []string) []string {
	set := slices.Clone(patterns)
	slices.Sort(set)
	return slices.Compact(set)
}
