// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package cmd

import (
	"strings"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// #739: --force needs an explicit --objects selection.
func TestBuildMigrateConfigForceWithoutObjectsFails(t *testing.T) {
	cmd := newMigrateTestCmd()
	_ = cmd.Flags().Set(flagForce, "true")

	_, err := buildMigrateConfig(cmd, nil)
	if err == nil {
		t.Fatal("expected an error for --force without --objects")
	}
	if !strings.Contains(err.Error(), "--force requires an explicit --objects selection") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestBuildMigrateConfigForceWithObjects(t *testing.T) {
	cmd := newMigrateTestCmd()
	_ = cmd.Flags().Set(flagForce, "true")
	_ = cmd.Flags().Set("objects", "groups,pt")

	cfg, err := buildMigrateConfig(cmd, nil)
	if err != nil {
		t.Fatalf("buildMigrateConfig: %v", err)
	}
	if !cfg.Force {
		t.Error("Force should be set")
	}
	if !cfg.Objects[common.ObjectGroups] || !cfg.Objects[common.ObjectPermissionTemplates] {
		t.Errorf("Objects = %v, want groups and permission_templates", cfg.Objects)
	}
}

// The config file's "objects" is an explicit selection too.
func TestBuildMigrateConfigForceWithConfigFileObjects(t *testing.T) {
	path := writeMigrateConfig(t, `{"target": {"token": "t", "enterprise_key": "ent"}, "objects": ["groups"]}`)
	cmd := newMigrateTestCmd()
	_ = cmd.Flags().Set("config", path)
	_ = cmd.Flags().Set(flagForce, "true")

	cfg, err := buildMigrateConfig(cmd, nil)
	if err != nil {
		t.Fatalf("buildMigrateConfig: %v", err)
	}
	if !cfg.Force || !cfg.Objects[common.ObjectGroups] {
		t.Errorf("Force = %v, Objects = %v; want Force with groups selected", cfg.Force, cfg.Objects)
	}
}

// Without --force nothing changes.
func TestBuildMigrateConfigForceDefaultsOff(t *testing.T) {
	cmd := newMigrateTestCmd()
	_ = cmd.Flags().Set("objects", "groups")

	cfg, err := buildMigrateConfig(cmd, nil)
	if err != nil {
		t.Fatalf("buildMigrateConfig: %v", err)
	}
	if cfg.Force {
		t.Error("Force must default to false")
	}
}
