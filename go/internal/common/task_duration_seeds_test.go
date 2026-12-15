// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package common

import (
	"testing"
	"time"
)

// migrateSeededTasks is the migrate-side half of SeedTaskDurations. The
// extract half (every get* entry) is out of scope for #597, which re-mined
// migrate runs only.
var migrateSeededTasks = []string{
	"importProjectData",
	"syncIssueMetadata",
	"createProjects",
	"setGlobalSettings",
	"grantMigrationUserProjectPermissions",
	"setProjectGroupPermissions",
	"restoreProfiles",
	"syncHotspotMetadata",
	"createProfiles",
}

// #597: the ETA's remaining error after #598 was the seeds' proportions
// relative to each other, not their overall scale. syncIssueMetadata was
// the worst offender: seeded at 492s it carried about a third of all
// seeded work in a migrate, and it finished in seconds. A third of the
// "work remaining" could therefore evaporate at any moment.
//
// This test pins the property that matters rather than the number. It
// fails if any task other than importProjectData — which really is 85-95%
// of a migrate — is ever seeded above a tenth of the total again.
func TestNoSingleMigrateSeedDominatesExceptImportProjectData(t *testing.T) {
	var total time.Duration
	for _, name := range migrateSeededTasks {
		total += ExpectedTaskDuration(name)
	}
	if total <= 0 {
		t.Fatal("total seeded migrate work is zero")
	}
	for _, name := range migrateSeededTasks {
		if name == "importProjectData" {
			continue
		}
		share := float64(ExpectedTaskDuration(name)) / float64(total)
		if share > 0.10 {
			t.Errorf("%s is seeded at %v, %.0f%% of the %v total — re-check it against real run data before raising it",
				name, ExpectedTaskDuration(name), share*100, total)
		}
	}
}

// Every migrate-side seed must stay in the range real runs produced.
// A seed below a second is noise, and one above importProjectData's own
// would re-create the #597 proportion problem in a different task.
func TestMigrateSeedsStayWithinMeasuredRange(t *testing.T) {
	importSeed := ExpectedTaskDuration("importProjectData")
	for _, name := range migrateSeededTasks {
		d := ExpectedTaskDuration(name)
		if d < time.Second {
			t.Errorf("%s seeded at %v, under a second — use DefaultTaskDuration instead of a tiny seed", name, d)
		}
		if name != "importProjectData" && d >= importSeed {
			t.Errorf("%s seeded at %v, at or above importProjectData's %v", name, d, importSeed)
		}
	}
}

// setProfileParent was seeded at 15s by #564 and measured 0.00s in all 17
// runs re-mined for #597, so it was dropped and must fall back to the
// default rather than carry a seed again.
func TestSetProfileParentIsUnseeded(t *testing.T) {
	if _, ok := SeedTaskDurations["setProfileParent"]; ok {
		t.Error("setProfileParent is seeded again; it recorded 0.00s in every re-mined run")
	}
	if got := ExpectedTaskDuration("setProfileParent"); got != DefaultTaskDuration {
		t.Errorf("ExpectedTaskDuration(setProfileParent) = %v, want the %v default", got, DefaultTaskDuration)
	}
}

// SecondsPerProjectIssueSync scales syncIssueMetadata by project count.
// The fit behind it is weak (R^2 0.36), so the value must stay small
// enough that RunMigrate's floor against the seeded constant is what
// governs small runs, and large enough to matter on a big one.
func TestSecondsPerProjectIssueSyncIsPlausible(t *testing.T) {
	if SecondsPerProjectIssueSync <= 0 || SecondsPerProjectIssueSync > 5 {
		t.Errorf("SecondsPerProjectIssueSync = %v, want a small positive rate", SecondsPerProjectIssueSync)
	}
	// A one-project run must not out-seed the constant, or the floor in
	// RunMigrate would never engage and a trivial run would seed under a
	// second of work for the whole task.
	oneProject := time.Duration(SecondsPerProjectIssueSync * float64(time.Second))
	if oneProject >= ExpectedTaskDuration("syncIssueMetadata") {
		t.Errorf("one project seeds %v, at or above the %v constant — the floor in RunMigrate is then dead code",
			oneProject, ExpectedTaskDuration("syncIssueMetadata"))
	}
}

// TestProjectScaledTaskDuration also covers syncIssueMetadata (#597), whose
// boundary is exact for the live constants: with a 3s seed and 1.4s/project,
// 2 projects scale to 2.8s and lose to the seed, 3 scale to 4.2s and win.
func TestProjectScaledTaskDuration(t *testing.T) {
	seed := ExpectedTaskDuration("syncIssueMetadata")
	if got := time.Duration(2 * SecondsPerProjectIssueSync * float64(time.Second)); got > seed {
		t.Fatalf("assumption broken: 2 projects (%v) now exceed the seed (%v); update this test", got, seed)
	}
	if got := time.Duration(3 * SecondsPerProjectIssueSync * float64(time.Second)); got <= seed {
		t.Fatalf("assumption broken: 3 projects (%v) no longer exceed the seed (%v); update this test", got, seed)
	}
	if _, ok := ProjectScaledTaskDuration("syncIssueMetadata", 2); ok {
		t.Error("2 projects must keep the syncIssueMetadata seed")
	}
	if d, ok := ProjectScaledTaskDuration("syncIssueMetadata", 100); !ok || d != time.Duration(100*SecondsPerProjectIssueSync*float64(time.Second)) {
		t.Errorf("100 projects: got %v ok=%v, want 100 x rate", d, ok)
	}

	if _, ok := ProjectScaledTaskDuration("notScaled", 100); ok {
		t.Error("an unlisted task must keep its seed")
	}
	if _, ok := ProjectScaledTaskDuration("setProjectGroupPermissions", 0); ok {
		t.Error("no projects in scope must keep the seed")
	}
	if _, ok := ProjectScaledTaskDuration("setProjectGroupPermissions", 1); ok {
		t.Error("a one-project run must not seed below the constant")
	}
	got, ok := ProjectScaledTaskDuration("setProjectGroupPermissions", 147)
	if !ok || got < 300*time.Second || got > 320*time.Second {
		t.Errorf("147 projects: got %v ok=%v, want ~309s (measured 313-315s)", got, ok)
	}
}

// TestScaledTaskDurations: restoreProfiles follows the profile count, not the
// project count, and tasks whose seed is large enough are left out.
func TestScaledTaskDurations(t *testing.T) {
	got := ScaledTaskDurations(147, 66)
	if d := got["restoreProfiles"]; d < 55*time.Second || d > 70*time.Second {
		t.Errorf("restoreProfiles for 66 profiles = %v, want ~63s (measured 60-66s)", d)
	}
	if _, ok := got["setProjectGroupPermissions"]; !ok {
		t.Error("setProjectGroupPermissions must be sized from 147 projects")
	}
	if _, scaled := ScaledTaskDurations(147, 0)["restoreProfiles"]; scaled {
		t.Error("no profiles must keep the restoreProfiles seed, whatever the project count")
	}
	if len(ScaledTaskDurations(0, 0)) != 0 {
		t.Error("an empty run must override nothing")
	}
	var tr *Tracker
	tr.SetExpectedDurations(got) // nil receiver: must not panic
}
