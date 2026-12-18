// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// The legacy config shapes no longer ship as example files (the examples/
// directory was consolidated in #408), but the parser still supports them.
// These fixtures keep one representative document per shape inline so the
// parser is exercised independently of the docs examples.
const (
	flatShapeJSON = `{
  "token": "YOUR_SONARCLOUD_TOKEN_HERE",
  "enterprise_key": "YOUR_ENTERPRISE_KEY",
  "url": "https://sonarcloud.io/",
  "export_directory": "./files",
  "concurrency": 10
}`
	commandSectionedShapeJSON = `{
  "extract": { "url": "http://localhost:9000", "token": "x" },
  "migrate": {
    "token": "YOUR_SONARCLOUD_TOKEN_HERE",
    "enterprise_key": "YOUR_ENTERPRISE_KEY",
    "url": "https://sonarcloud.io/",
    "edition": "enterprise",
    "export_directory": "./files",
    "concurrency": 10
  }
}`
	sideSectionedShapeJSON = `{
  "sonarqube": { "url": "http://localhost:9000", "token": "x" },
  "sonarcloud": {
    "url": "https://sonarcloud.io/",
    "token": "YOUR_SONARCLOUD_ADMIN_TOKEN_HERE",
    "enterprise_key": "YOUR_ENTERPRISE_KEY_HERE",
    "org_key": "YOUR_TARGET_ORGANIZATION_KEY_HERE"
  },
  "settings": { "export_directory": "./files", "concurrency": 10, "timeout": 60 }
}`
)

// writeConfigFixture writes content to a temp file and returns its path.
func writeConfigFixture(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("writing config fixture: %v", err)
	}
	return path
}

func TestLoadMigrateConfigFileShapes(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    MigrateConfig
	}{
		{
			name:    "shape 1 - flat",
			content: flatShapeJSON,
			want: MigrateConfig{
				Token:           "YOUR_SONARCLOUD_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY",
				URL:             "https://sonarcloud.io/",
				ExportDirectory: "./files",
				Concurrency:     10,
			},
		},
		{
			name:    "shape 2 - command-sectioned",
			content: commandSectionedShapeJSON,
			want: MigrateConfig{
				Token:           "YOUR_SONARCLOUD_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY",
				URL:             "https://sonarcloud.io/",
				Edition:         "enterprise",
				ExportDirectory: "./files",
				Concurrency:     10,
			},
		},
		{
			name:    "shape 3 - side-sectioned",
			content: sideSectionedShapeJSON,
			want: MigrateConfig{
				Token:           "YOUR_SONARCLOUD_ADMIN_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY_HERE",
				URL:             "https://sonarcloud.io/",
				ExportDirectory: "./files",
				Concurrency:     10,
				// #383: settings.timeout now propagates to MigrateConfig.
				Timeout: 60,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadMigrateConfigFile(writeConfigFixture(t, tc.content))
			if err != nil {
				t.Fatalf("LoadMigrateConfigFile(%s): %v", tc.name, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("MigrateConfig mismatch\n got=%+v\nwant=%+v", got, tc.want)
			}
		})
	}
}

func TestLoadResetConfigFileShapes(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    ResetConfig
	}{
		{
			name:    "shape 1 - flat",
			content: flatShapeJSON,
			want: ResetConfig{
				Token:           "YOUR_SONARCLOUD_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY",
				URL:             "https://sonarcloud.io/",
				ExportDirectory: "./files",
				Concurrency:     10,
			},
		},
		{
			name:    "shape 2 - command-sectioned",
			content: commandSectionedShapeJSON,
			want: ResetConfig{
				Token:           "YOUR_SONARCLOUD_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY",
				URL:             "https://sonarcloud.io/",
				Edition:         "enterprise",
				ExportDirectory: "./files",
				Concurrency:     10,
			},
		},
		{
			name:    "shape 3 - side-sectioned",
			content: sideSectionedShapeJSON,
			want: ResetConfig{
				Token:           "YOUR_SONARCLOUD_ADMIN_TOKEN_HERE",
				EnterpriseKey:   "YOUR_ENTERPRISE_KEY_HERE",
				URL:             "https://sonarcloud.io/",
				ExportDirectory: "./files",
				Concurrency:     10,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := LoadResetConfigFile(writeConfigFixture(t, tc.content))
			if err != nil {
				t.Fatalf("LoadResetConfigFile(%s): %v", tc.name, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ResetConfig mismatch\n got=%+v\nwant=%+v", got, tc.want)
			}
		})
	}
}

func TestLoadConfigFileErrors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, err := LoadMigrateConfigFile("/nonexistent/path/does-not-exist.json")
		if err == nil {
			t.Fatal("expected error for missing file, got nil")
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "bad-*.json")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString("{not valid json"); err != nil {
			t.Fatal(err)
		}
		f.Close()
		_, err = LoadMigrateConfigFile(f.Name())
		if err == nil {
			t.Fatal("expected error for malformed JSON, got nil")
		}
	})

	t.Run("empty file", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "empty-*.json")
		if err != nil {
			t.Fatal(err)
		}
		f.Close()
		_, err = LoadResetConfigFile(f.Name())
		if err == nil {
			t.Fatal("expected error for empty file, got nil")
		}
	})
}

// #266 unified shape: migrate pulls from "target", with top-level
// concurrency / export_directory as defaults. "source" is ignored.
func TestLoadMigrateConfigFileUnifiedShape(t *testing.T) {
	body := `{
  "concurrency": 15,
  "timeout": 90,
  "export_directory": "./out",
  "source": {
    "url": "ignored-by-migrate",
    "token": "ignored"
  },
  "target": {
    "url": "https://sonarcloud.io/",
    "token": "sqc_token",
    "enterprise_key": "ent-key",
    "edition": "enterprise",
    "run_id": "2026-05-31-01",
    "target_task": "createProjects"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.URL != "https://sonarcloud.io/" || cfg.Token != "sqc_token" {
		t.Errorf("URL/Token: %+v", cfg)
	}
	if cfg.EnterpriseKey != "ent-key" || cfg.Edition != "enterprise" {
		t.Errorf("ent/edition: %+v", cfg)
	}
	if cfg.ExportDirectory != "./out" || cfg.Concurrency != 15 {
		t.Errorf("globals: %+v", cfg)
	}
	if cfg.RunID != "2026-05-31-01" || cfg.TargetTask != "createProjects" {
		t.Errorf("target fields: %+v", cfg)
	}
}

// Issue #299: top-level `skip_issue_sync` parses into
// MigrateConfig.SkipIssueSync one-for-one (no inversion). Defaults to
// false (sync happens). Verifies every accepted alias from the
// FlexibleBool type plus case variations.
func TestLoadMigrateConfigFile_SkipIssueSync(t *testing.T) {
	cases := []struct {
		name      string
		bodyField string
		wantSkip  bool
	}{
		{"absent (default)", "", false},
		{"true", `"skip_issue_sync": true,`, true},
		{"false", `"skip_issue_sync": false,`, false},
		{"string on", `"skip_issue_sync": "on",`, true},
		{"string off", `"skip_issue_sync": "OFF",`, false},
		{"string yes", `"skip_issue_sync": "Yes",`, true},
		{"string no", `"skip_issue_sync": "no",`, false},
		{"numeric 1", `"skip_issue_sync": 1,`, true},
		{"numeric 0", `"skip_issue_sync": 0,`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := `{
  ` + c.bodyField + `
  "target": {
    "url": "https://sonarcloud.io/",
    "token": "t"
  }
}`
			dir := t.TempDir()
			path := dir + "/skip_issue_sync.json"
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.SkipIssueSync != c.wantSkip {
				t.Errorf("SkipIssueSync: got %v, want %v", cfg.SkipIssueSync, c.wantSkip)
			}
		})
	}
}

// Issue #527: top-level `fast_sync` parses into MigrateConfig.FastSync
// one-for-one. Defaults to false (every hotspot is tagged and back-linked).
func TestLoadMigrateConfigFile_FastSync(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		wantFast bool
	}{
		{"absent (default)", `{"target": {"url": "u", "token": "t"}}`, false},
		{"top-level true", `{"fast_sync": true, "target": {"url": "u", "token": "t"}}`, true},
		{"top-level false", `{"fast_sync": false, "target": {"url": "u", "token": "t"}}`, false},
		{"top-level string on", `{"fast_sync": "on", "target": {"url": "u", "token": "t"}}`, true},
		{
			"target overrides top-level (target true, top false)",
			`{"fast_sync": false, "target": {"url": "u", "token": "t", "fast_sync": true}}`,
			true,
		},
		{
			"target overrides top-level (target false, top true)",
			`{"fast_sync": true, "target": {"url": "u", "token": "t", "fast_sync": false}}`,
			false,
		},
		{
			"target unset falls back to top-level",
			`{"fast_sync": true, "target": {"url": "u", "token": "t"}}`,
			true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := dir + "/fast_sync.json"
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.FastSync != c.wantFast {
				t.Errorf("FastSync: got %v, want %v", cfg.FastSync, c.wantFast)
			}
		})
	}
}

// Issue #527: fast_sync also parses in the "migrate"-sectioned shape, with
// the outer (command-sectioned) field winning when both are set.
func TestLoadMigrateConfigFile_FastSync_MigrateSectionedShape(t *testing.T) {
	body := `{
  "fast_sync": true,
  "migrate": {
    "url": "u", "token": "t",
    "fast_sync": false
  }
}`
	dir := t.TempDir()
	path := dir + "/fast_sync_sectioned.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.FastSync {
		t.Errorf("FastSync: got false, want true (outer wins)")
	}
}

// Issue #583: branch_analyzed_after resolves with the same
// target-wins-else-top-level precedence as fast_sync/migrate_history, but
// as a tri-state string: an explicit empty string at the target level must
// still override a non-empty top-level value (distinguishing "target
// didn't set this" from "target explicitly wants no filter").
func TestLoadMigrateConfigFile_BranchAnalyzedAfter_UnifiedShape(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"absent (default)", `{"target": {"url": "u", "token": "t"}}`, ""},
		{"top-level only", `{"branch_analyzed_after": "2024-01-01", "target": {"url": "u", "token": "t"}}`, "2024-01-01"},
		{
			"target overrides top-level with a different date",
			`{"branch_analyzed_after": "2024-01-01", "target": {"url": "u", "token": "t", "branch_analyzed_after": "2025-06-01"}}`,
			"2025-06-01",
		},
		{
			"target explicitly clears a non-empty top-level value",
			`{"branch_analyzed_after": "2024-01-01", "target": {"url": "u", "token": "t", "branch_analyzed_after": ""}}`,
			"",
		},
		{
			"target unset falls back to top-level",
			`{"branch_analyzed_after": "2024-01-01", "target": {"url": "u", "token": "t"}}`,
			"2024-01-01",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := dir + "/branch_analyzed_after.json"
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.BranchAnalyzedAfter != c.want {
				t.Errorf("BranchAnalyzedAfter: got %q, want %q", cfg.BranchAnalyzedAfter, c.want)
			}
		})
	}
}

// Issue #583: branch_analyzed_after also parses in the "migrate"-sectioned
// shape, with the outer (command-sectioned) field winning when both are
// set — mirroring fast_sync's outer-wins-else-inner precedence there.
func TestLoadMigrateConfigFile_BranchAnalyzedAfter_MigrateSectionedShape(t *testing.T) {
	body := `{
  "branch_analyzed_after": "2024-01-01",
  "migrate": {
    "url": "u", "token": "t",
    "branch_analyzed_after": "2020-01-01"
  }
}`
	dir := t.TempDir()
	path := dir + "/branch_analyzed_after_sectioned.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "2024-01-01" {
		t.Errorf("BranchAnalyzedAfter: got %q, want %q (outer wins)", cfg.BranchAnalyzedAfter, "2024-01-01")
	}
}

// Issue #583: branch_analyzed_after passes through unchanged on the flat
// (shape 1) config.
func TestLoadMigrateConfigFile_BranchAnalyzedAfter_FlatShape(t *testing.T) {
	body := `{"url": "u", "token": "t", "branch_analyzed_after": "2024-01-01"}`
	dir := t.TempDir()
	path := dir + "/branch_analyzed_after_flat.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "2024-01-01" {
		t.Errorf("BranchAnalyzedAfter: got %q, want %q", cfg.BranchAnalyzedAfter, "2024-01-01")
	}
}

// Issue #281: target.default_organization parses into
// MigrateConfig.DefaultOrganization.
func TestLoadMigrateConfigFileUnifiedShape_DefaultOrganization(t *testing.T) {
	body := `{
  "target": {
    "url": "https://sonarcloud.io/",
    "token": "t",
    "default_organization": "my-single-org"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.DefaultOrganization != "my-single-org" {
		t.Errorf("DefaultOrganization: got %q, want my-single-org", cfg.DefaultOrganization)
	}
}

// Target block overrides top-level concurrency when set.
func TestLoadMigrateConfigFileUnifiedShape_TargetOverridesGlobals(t *testing.T) {
	body := `{
  "concurrency": 10,
  "target": {
    "url": "u", "token": "t",
    "concurrency": 25
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	os.WriteFile(path, []byte(body), 0o644)
	cfg, _ := LoadMigrateConfigFile(path)
	if cfg.Concurrency != 25 {
		t.Errorf("override: concurrency=%d", cfg.Concurrency)
	}
}

// #582: unified shape's target.branch_regexp wins over the top-level field.
func TestLoadMigrateConfigFileUnifiedShape_BranchRegexpTargetOverridesTopLevel(t *testing.T) {
	body := `{
  "branch_regexp": "^top-level$",
  "target": {
    "url": "u", "token": "t",
    "branch_regexp": "^release/.*$"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "^release/.*$" {
		t.Errorf("BranchRegexp: got %q, want ^release/.*$", cfg.BranchRegexp)
	}
}

// #582: unified shape falls back to the top-level branch_regexp when the
// target block doesn't set one.
func TestLoadMigrateConfigFileUnifiedShape_BranchRegexpFallsBackToTopLevel(t *testing.T) {
	body := `{
  "branch_regexp": "^main$",
  "target": {
    "url": "u", "token": "t"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "^main$" {
		t.Errorf("BranchRegexp: got %q, want ^main$", cfg.BranchRegexp)
	}
}

// #582: flat shape reads branch_regexp directly.
func TestLoadMigrateConfigFile_BranchRegexpFlatShape(t *testing.T) {
	body := `{
  "url": "u", "token": "t",
  "branch_regexp": "^develop$"
}`
	dir := t.TempDir()
	path := dir + "/flat.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "^develop$" {
		t.Errorf("BranchRegexp: got %q, want ^develop$", cfg.BranchRegexp)
	}
}

// #383: Timeout must flow into MigrateConfig from every documented
// config-file shape so the migrate phase honors the operator's value
// instead of falling back to the SDK default (60s). The unified
// shape's top-level timeout supplies a default; an explicit
// target.timeout overrides it (same precedence as concurrency).
func TestLoadMigrateConfigFile_TimeoutAllShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "flat",
			body: `{"url":"u","token":"t","timeout":15}`,
			want: 15,
		},
		{
			name: "command-sectioned (migrate block)",
			body: `{"migrate":{"url":"u","token":"t","timeout":20}}`,
			want: 20,
		},
		{
			name: "side-sectioned (sonarcloud + settings)",
			body: `{"sonarcloud":{"url":"u","token":"t"},"settings":{"timeout":30}}`,
			want: 30,
		},
		{
			name: "unified — top-level only",
			body: `{"timeout":45,"target":{"url":"u","token":"t"}}`,
			want: 45,
		},
		{
			name: "unified — target overrides top-level",
			body: `{"timeout":10,"target":{"url":"u","token":"t","timeout":99}}`,
			want: 99,
		},
		{
			name: "unified — target only",
			body: `{"target":{"url":"u","token":"t","timeout":55}}`,
			want: 55,
		},
		{
			name: "unified — missing leaves Timeout at zero (applyDefaults will fill 60)",
			body: `{"target":{"url":"u","token":"t"}}`,
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := dir + "/cfg.json"
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Timeout != c.want {
				t.Errorf("Timeout: got %d, want %d (body=%s)", cfg.Timeout, c.want, c.body)
			}
		})
	}
}

// #383: applyDefaults must fill Timeout with the SDK default (60s)
// when the config left it at zero, so callers that previously relied
// on the SDK fallback keep working.
func TestMigrateConfig_ApplyDefaultsFillsTimeout(t *testing.T) {
	cfg := MigrateConfig{}
	cfg.applyDefaults()
	if cfg.Timeout != 60 {
		t.Errorf("Timeout default: got %d, want 60", cfg.Timeout)
	}

	// Explicit value is preserved.
	cfg = MigrateConfig{Timeout: 5}
	cfg.applyDefaults()
	if cfg.Timeout != 5 {
		t.Errorf("Timeout preservation: got %d, want 5", cfg.Timeout)
	}
}

// #571: MaxIssueComments must flow into MigrateConfig from every documented
// config-file shape, mirroring Timeout's precedence (unified top-level
// supplies a default, target overrides it).
func TestLoadMigrateConfigFile_MaxIssueCommentsAllShapes(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int
	}{
		{
			name: "flat",
			body: `{"url":"u","token":"t","max_issue_comments":3}`,
			want: 3,
		},
		{
			name: "command-sectioned (migrate block)",
			body: `{"migrate":{"url":"u","token":"t","max_issue_comments":7}}`,
			want: 7,
		},
		{
			name: "side-sectioned (sonarcloud + settings)",
			body: `{"sonarcloud":{"url":"u","token":"t"},"settings":{"max_issue_comments":12}}`,
			want: 12,
		},
		{
			name: "unified — top-level only",
			body: `{"max_issue_comments":9,"target":{"url":"u","token":"t"}}`,
			want: 9,
		},
		{
			name: "unified — target overrides top-level",
			body: `{"max_issue_comments":9,"target":{"url":"u","token":"t","max_issue_comments":2}}`,
			want: 2,
		},
		{
			name: "unified — missing leaves MaxIssueComments at zero (applyDefaults will fill it)",
			body: `{"target":{"url":"u","token":"t"}}`,
			want: 0,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			path := dir + "/cfg.json"
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MaxIssueComments != c.want {
				t.Errorf("MaxIssueComments: got %d, want %d (body=%s)", cfg.MaxIssueComments, c.want, c.body)
			}
		})
	}
}

// #571: applyDefaults must fill MaxIssueComments with DefaultMaxIssueComments
// (5) when the config left it at zero, and preserve an explicit value.
func TestMigrateConfig_ApplyDefaultsFillsMaxIssueComments(t *testing.T) {
	cfg := MigrateConfig{}
	cfg.applyDefaults()
	if cfg.MaxIssueComments != DefaultMaxIssueComments {
		t.Errorf("MaxIssueComments default: got %d, want %d", cfg.MaxIssueComments, DefaultMaxIssueComments)
	}

	cfg = MigrateConfig{MaxIssueComments: 3}
	cfg.applyDefaults()
	if cfg.MaxIssueComments != 3 {
		t.Errorf("MaxIssueComments preservation: got %d, want 3", cfg.MaxIssueComments)
	}
}

// #571: values above MaxAllowedIssueComments (20) are rejected; unset (<= 0)
// and any value up to the cap are accepted.
func TestValidateMaxIssueComments(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 5, 20} {
		if err := ValidateMaxIssueComments(n); err != nil {
			t.Errorf("ValidateMaxIssueComments(%d) = %v, want nil", n, err)
		}
	}
	for _, n := range []int{21, 100} {
		if err := ValidateMaxIssueComments(n); err == nil {
			t.Errorf("ValidateMaxIssueComments(%d) = nil, want an error", n)
		}
	}
}

// LoadResetConfigFile must also recognise the unified shape and pull
// from "target".
func TestLoadResetConfigFileUnifiedShape(t *testing.T) {
	body := `{
  "export_directory": "./out",
  "target": {
    "url": "https://sonarcloud.io/",
    "token": "sqc_token",
    "enterprise_key": "ent-key"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	os.WriteFile(path, []byte(body), 0o644)
	cfg, err := LoadResetConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.URL != "https://sonarcloud.io/" || cfg.Token != "sqc_token" ||
		cfg.EnterpriseKey != "ent-key" || cfg.ExportDirectory != "./out" {
		t.Errorf("reset cfg: %+v", cfg)
	}
}

// #550: toResetConfig must populate ResetConfig.ConfirmedOrgs from a
// flat config file's top-level confirmed_orgs field — an additive path
// for config-driven / programmatic callers that don't go through
// cmd/reset.go's interactive confirmation prompt.
func TestLoadResetConfigFile_ConfirmedOrgsFlatShape(t *testing.T) {
	content := `{
  "token": "tok",
  "enterprise_key": "ent",
  "confirmed_orgs": ["cloud-a", "cloud-b"]
}`
	cfg, err := LoadResetConfigFile(writeConfigFixture(t, content))
	if err != nil {
		t.Fatalf("LoadResetConfigFile: %v", err)
	}
	want := []string{"cloud-a", "cloud-b"}
	if !reflect.DeepEqual(cfg.ConfirmedOrgs, want) {
		t.Errorf("ConfirmedOrgs: got %+v, want %+v", cfg.ConfirmedOrgs, want)
	}
}

// confirmed_orgs is also honored inside a shape-2 "migrate" section.
func TestLoadResetConfigFile_ConfirmedOrgsFromNestedMigrateSection(t *testing.T) {
	content := `{
  "migrate": {
    "token": "tok",
    "enterprise_key": "ent",
    "confirmed_orgs": ["inner-org"]
  }
}`
	cfg, err := LoadResetConfigFile(writeConfigFixture(t, content))
	if err != nil {
		t.Fatalf("LoadResetConfigFile: %v", err)
	}
	if !reflect.DeepEqual(cfg.ConfirmedOrgs, []string{"inner-org"}) {
		t.Errorf("ConfirmedOrgs: got %+v, want [inner-org]", cfg.ConfirmedOrgs)
	}
}

// An outer-level confirmed_orgs wins over a nested "migrate" section's
// value, mirroring skip_issue_sync's outer-wins-else-inner precedence.
func TestLoadResetConfigFile_ConfirmedOrgsOuterWinsOverNestedMigrate(t *testing.T) {
	content := `{
  "confirmed_orgs": ["outer-org"],
  "migrate": {
    "token": "tok",
    "enterprise_key": "ent",
    "confirmed_orgs": ["inner-org"]
  }
}`
	cfg, err := LoadResetConfigFile(writeConfigFixture(t, content))
	if err != nil {
		t.Fatalf("LoadResetConfigFile: %v", err)
	}
	if !reflect.DeepEqual(cfg.ConfirmedOrgs, []string{"outer-org"}) {
		t.Errorf("ConfirmedOrgs: got %+v, want [outer-org]", cfg.ConfirmedOrgs)
	}
}

// Absent confirmed_orgs leaves ResetConfig.ConfirmedOrgs nil — RunReset
// fails closed on that (#550), which this parser-level test does not
// itself exercise, but the zero value must round-trip as nil, not an
// empty-but-non-nil slice, so callers can distinguish "unset" cleanly.
func TestLoadResetConfigFile_ConfirmedOrgsAbsentIsNil(t *testing.T) {
	cfg, err := LoadResetConfigFile(writeConfigFixture(t, flatShapeJSON))
	if err != nil {
		t.Fatalf("LoadResetConfigFile: %v", err)
	}
	if cfg.ConfirmedOrgs != nil {
		t.Errorf("ConfirmedOrgs: got %+v, want nil", cfg.ConfirmedOrgs)
	}
}

// Issue #303: top-level `skip_project_data_migration` parses into
// MigrateConfig.SkipProjectDataMigration one-for-one (no inversion).
// Defaults to false (data is migrated). Every FlexibleBool alias is
// accepted, case-insensitive.
func TestLoadMigrateConfigFile_SkipProjectDataMigration(t *testing.T) {
	cases := []struct {
		name      string
		bodyField string
		wantSkip  bool
	}{
		{"absent (default)", "", false},
		{"true", `"skip_project_data_migration": true,`, true},
		{"false", `"skip_project_data_migration": false,`, false},
		{"string on", `"skip_project_data_migration": "on",`, true},
		{"string OFF", `"skip_project_data_migration": "OFF",`, false},
		{"string Yes", `"skip_project_data_migration": "Yes",`, true},
		{"numeric 1", `"skip_project_data_migration": 1,`, true},
		{"numeric 0", `"skip_project_data_migration": 0,`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body := `{
  ` + c.bodyField + `
  "target": {
    "url": "https://sonarcloud.io/",
    "token": "t"
  }
}`
			dir := t.TempDir()
			path := dir + "/skip-project-data.json"
			if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.SkipProjectDataMigration != c.wantSkip {
				t.Errorf("SkipProjectDataMigration: got %v, want %v", cfg.SkipProjectDataMigration, c.wantSkip)
			}
		})
	}
}

// #536: "objects" and "project_key" are top-level-only fields, present in
// every documented shape (mirrors extract's TestLoadExtractConfigFileObjectsAndProjectKey).
// These tests round-trip them through LoadMigrateConfigFile into
// MigrateConfig.Objects (validated + alias-resolved via common.ParseObjects)
// and MigrateConfig.ProjectKeyFilter, following the same
// TestLoadMigrateConfigFileUnifiedShape_TargetOverridesGlobals-style
// per-shape coverage used elsewhere in this file.
// The following TestLoadMigrateConfigFileObjectsAndProjectKey_* functions
// were originally one function with a t.Run per shape; split into
// independent top-level tests to keep cognitive complexity low (each
// covers exactly one config-file shape).

// Each fixture below includes "projects" in its objects list alongside
// the category actually under test — project_key only survives config-
// file loading when "projects" is selected (see
// TestLoadMigrateConfigFileProjectKeyClearedWhenProjectsNotSelected),
// so a fixture without it would have LoadMigrateConfigFile correctly
// clear ProjectKeyFilter, defeating the round-trip these tests check.

func TestLoadMigrateConfigFileObjectsAndProjectKey_FlatShape(t *testing.T) {
	body := `{
  "token": "tok",
  "url": "https://sonarcloud.io/",
  "enterprise_key": "ent",
  "objects": ["quality_gates", "qp", "projects"],
  "project_key": "BANKING_.+"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectQualityGates] || !cfg.Objects[common.ObjectQualityProfiles] || !cfg.Objects[common.ObjectProjects] {
		t.Errorf("expected quality_gates + quality_profiles (via qp alias) + projects, got %+v", cfg.Objects)
	}
	if len(cfg.Objects) != 3 {
		t.Errorf("expected exactly 3 categories, got %+v", cfg.Objects)
	}
	if cfg.ProjectKeyFilter != "BANKING_.+" {
		t.Errorf("ProjectKeyFilter: got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_UnifiedShape(t *testing.T) {
	body := `{
  "objects": ["groups", "projects"],
  "project_key": "my-project",
  "target": { "url": "u", "token": "t" }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectGroups] || !cfg.Objects[common.ObjectProjects] || len(cfg.Objects) != 2 {
		t.Errorf("Objects: got %+v", cfg.Objects)
	}
	if cfg.ProjectKeyFilter != "my-project" {
		t.Errorf("ProjectKeyFilter: got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_CommandSectionedOuterWins(t *testing.T) {
	body := `{
  "objects": ["portfolios", "projects"],
  "project_key": "outer-pattern",
  "migrate": {
    "token": "tok", "url": "https://sonarcloud.io/", "enterprise_key": "ent",
    "objects": ["groups"],
    "project_key": "inner-pattern"
  }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectPortfolios] || !cfg.Objects[common.ObjectProjects] || len(cfg.Objects) != 2 {
		t.Errorf("expected outer objects to win, got %+v", cfg.Objects)
	}
	if cfg.ProjectKeyFilter != "outer-pattern" {
		t.Errorf("expected outer project_key to win, got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_CommandSectionedFallsBackToNested(t *testing.T) {
	body := `{
  "migrate": {
    "token": "tok", "url": "https://sonarcloud.io/", "enterprise_key": "ent",
    "objects": ["groups", "projects"],
    "project_key": "inner-pattern"
  }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectGroups] || !cfg.Objects[common.ObjectProjects] || len(cfg.Objects) != 2 {
		t.Errorf("expected nested objects to be used, got %+v", cfg.Objects)
	}
	if cfg.ProjectKeyFilter != "inner-pattern" {
		t.Errorf("expected nested project_key to be used, got %q", cfg.ProjectKeyFilter)
	}
}

// #592: "project_key_regexp" is the deprecated "project_key"'s
// replacement. Both round-trip; project_key_regexp wins when both are set.
func TestLoadMigrateConfigFileProjectKeyRegexp_FlatShape(t *testing.T) {
	body := `{
  "objects": ["projects"],
  "project_key_regexp": "BANKING_.+"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "BANKING_.+" {
		t.Errorf("ProjectKeyFilter: got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileProjectKeyRegexp_DeprecatedProjectKeyStillWorks(t *testing.T) {
	body := `{
  "objects": ["projects"],
  "project_key": "LEGACY_.+"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "LEGACY_.+" {
		t.Errorf("expected deprecated project_key to still resolve, got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileProjectKeyRegexp_BothSetNewWins(t *testing.T) {
	body := `{
  "objects": ["projects"],
  "project_key": "LEGACY_.+",
  "project_key_regexp": "NEW_.+"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "NEW_.+" {
		t.Errorf("expected project_key_regexp to win over project_key, got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileProjectKeyRegexp_UnifiedShape_TargetOverridesTopLevel(t *testing.T) {
	body := `{
  "objects": ["projects"],
  "project_key_regexp": "top-level-.+",
  "target": { "url": "u", "token": "t", "project_key_regexp": "target-.+" }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "target-.+" {
		t.Errorf("expected target.project_key_regexp to win, got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileProjectKeyRegexp_UnifiedShape_FallsBackToTopLevel(t *testing.T) {
	body := `{
  "objects": ["projects"],
  "project_key_regexp": "top-level-.+",
  "target": { "url": "u", "token": "t" }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "top-level-.+" {
		t.Errorf("expected fallback to top-level project_key_regexp, got %q", cfg.ProjectKeyFilter)
	}
}

// #582 — command-sectioned shape: outer-level branch_regexp wins over the
// same field nested inside "migrate", mirroring project_key's precedence
// above.
func TestLoadMigrateConfigFileBranchRegexp_CommandSectionedOuterWins(t *testing.T) {
	body := `{
  "branch_regexp": "outer-pattern",
  "migrate": {
    "token": "tok", "url": "https://sonarcloud.io/", "enterprise_key": "ent",
    "branch_regexp": "inner-pattern"
  }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "outer-pattern" {
		t.Errorf("expected outer branch_regexp to win, got %q", cfg.BranchRegexp)
	}
}

func TestLoadMigrateConfigFileBranchRegexp_CommandSectionedFallsBackToNested(t *testing.T) {
	body := `{
  "migrate": {
    "token": "tok", "url": "https://sonarcloud.io/", "enterprise_key": "ent",
    "branch_regexp": "inner-pattern"
  }
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "inner-pattern" {
		t.Errorf("expected nested branch_regexp to be used, got %q", cfg.BranchRegexp)
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_SideSectionedShape(t *testing.T) {
	body := `{
  "sonarcloud": { "url": "https://sonarcloud.io/", "token": "tok", "enterprise_key": "ent" },
  "objects": ["license_profiles", "projects"],
  "project_key": "sc-pattern"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectLicenseProfiles] || !cfg.Objects[common.ObjectProjects] || len(cfg.Objects) != 2 {
		t.Errorf("Objects: got %+v", cfg.Objects)
	}
	if cfg.ProjectKeyFilter != "sc-pattern" {
		t.Errorf("ProjectKeyFilter: got %q", cfg.ProjectKeyFilter)
	}
}

// #536 follow-up (Gitar review): project_key only takes effect when
// "projects" is selected via objects — mirrors cmd/migrate.go's
// applyMigrateProjectKeyFlag, but enforced here at the config-file
// loading layer too, so a fully config-file-driven run (no CLI flags)
// gets the same guarantee.
func TestLoadMigrateConfigFileProjectKeyClearedWhenProjectsNotSelected(t *testing.T) {
	body := `{
  "token": "tok",
  "url": "https://sonarcloud.io/",
  "enterprise_key": "ent",
  "objects": ["settings"],
  "project_key": "BANKING_.+"
}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKeyFilter != "" {
		t.Errorf("expected ProjectKeyFilter cleared when objects excludes projects, got %q", cfg.ProjectKeyFilter)
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_InvalidObjectsValueErrors(t *testing.T) {
	body := `{"token":"tok","url":"https://sonarcloud.io/","enterprise_key":"ent","objects":["bogus"]}`
	if _, err := LoadMigrateConfigFile(writeConfigFixture(t, body)); err == nil {
		t.Error("expected an error for an unrecognized objects value")
	}
}

func TestLoadMigrateConfigFileObjectsAndProjectKey_AbsentObjectsMeansNil(t *testing.T) {
	body := `{"token":"tok","url":"https://sonarcloud.io/","enterprise_key":"ent"}`
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, body))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Objects != nil {
		t.Errorf("expected nil Objects (everything) when absent, got %+v", cfg.Objects)
	}
}

// ---------------------------------------------------------------------------
// Organization-key loaders used by structure / predictive-report (#566)
// ---------------------------------------------------------------------------

// LoadSonarCloudOrgsFromConfigFile had no test at all, which is how #566
// shipped: structure --config quietly pre-populated nothing for three of
// the four documented shapes. These lock the contract in place.
func TestLoadSonarCloudOrgsFromConfigFile(t *testing.T) {
	cases := []struct {
		name     string
		content  string
		wantKeys []string
	}{
		{
			name: "side_sectioned_single_org",
			content: `{
  "sonarcloud": {
    "enterprise": { "key": "ent" },
    "organizations": [{ "key": "only-org", "token": "t", "url": "https://sonarcloud.io/" }]
  }
}`,
			wantKeys: []string{"only-org"},
		},
		{
			name: "side_sectioned_multiple_orgs",
			content: `{
  "sonarcloud": {
    "organizations": [
      { "key": "org-a", "token": "t", "url": "https://sonarcloud.io/" },
      { "key": "org-b", "token": "t", "url": "https://sonarcloud.io/" }
    ]
  }
}`,
			wantKeys: []string{"org-a", "org-b"},
		},
		{
			name:     "side_sectioned_legacy_flat_has_no_organizations",
			content:  sideSectionedShapeJSON,
			wantKeys: nil,
		},
		{
			name:     "flat_shape_has_no_organizations",
			content:  flatShapeJSON,
			wantKeys: nil,
		},
		{
			name:     "command_sectioned_shape_has_no_organizations",
			content:  commandSectionedShapeJSON,
			wantKeys: nil,
		},
		{
			name:     "unified_shape_is_not_synthesized_into_an_org_entry",
			content:  `{"target":{"url":"u","token":"t","default_organization":"my-org"}}`,
			wantKeys: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			orgs, err := LoadSonarCloudOrgsFromConfigFile(writeConfigFixture(t, tc.content))
			if err != nil {
				t.Fatalf("LoadSonarCloudOrgsFromConfigFile: %v", err)
			}
			var got []string
			for _, o := range orgs {
				got = append(got, o.Key)
			}
			if !reflect.DeepEqual(got, tc.wantKeys) {
				t.Errorf("org keys: got %v, want %v", got, tc.wantKeys)
			}
		})
	}
}

func TestLoadSonarCloudOrgsFromConfigFile_MissingFileErrors(t *testing.T) {
	if _, err := LoadSonarCloudOrgsFromConfigFile("/path/that/does/not/exist.json"); err == nil {
		t.Error("expected an error for a missing config file")
	}
}

// #566: the default-organization loader has to agree with what
// LoadMigrateConfigFile resolves, for every shape, or the predictive
// report goes on disagreeing with the migration it predicts.
func TestLoadDefaultOrganizationFromConfigFile(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "unified_target_default_organization",
			content: `{"target":{"url":"u","token":"t","default_organization":"my-org"}}`,
			want:    "my-org",
		},
		{
			name:    "unified_without_default_organization",
			content: `{"source":{"url":"s"},"target":{"url":"u","token":"t"}}`,
			want:    "",
		},
		{
			name:    "side_sectioned_defines_none",
			content: sideSectionedShapeJSON,
			want:    "",
		},
		{
			name:    "flat_defines_none",
			content: flatShapeJSON,
			want:    "",
		},
		{
			name:    "command_sectioned_defines_none",
			content: commandSectionedShapeJSON,
			want:    "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfigFixture(t, tc.content)
			got, err := LoadDefaultOrganizationFromConfigFile(path)
			if err != nil {
				t.Fatalf("LoadDefaultOrganizationFromConfigFile: %v", err)
			}
			if got != tc.want {
				t.Errorf("default organization: got %q, want %q", got, tc.want)
			}
			// It must not drift from what migrate itself would use.
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("LoadMigrateConfigFile: %v", err)
			}
			if got != cfg.DefaultOrganization {
				t.Errorf("loader disagrees with MigrateConfig: got %q, migrate uses %q",
					got, cfg.DefaultOrganization)
			}
		})
	}
}

func TestLoadDefaultOrganizationFromConfigFile_MissingFileErrors(t *testing.T) {
	if _, err := LoadDefaultOrganizationFromConfigFile("/path/that/does/not/exist.json"); err == nil {
		t.Error("expected an error for a missing config file")
	}
}

// #666 — portfolio regexps follow the branch_regexp precedence in every shape.
func TestLoadMigrateConfigFile_PortfolioRegexpShapes(t *testing.T) {
	cases := []struct {
		name, body, wantKey, wantName string
	}{
		{"unified target wins", `{"portfolio_key_regexp":"top","target":{"url":"u","token":"t","portfolio_key_regexp":"tgt"}}`, "tgt", ""},
		{"unified target key replaces top-level name", `{"portfolio_name_regexp":"top-name","target":{"url":"u","token":"t","portfolio_key_regexp":"target-key"}}`, "target-key", ""},
		{"unified target name replaces top-level key", `{"portfolio_key_regexp":"top-key","target":{"url":"u","token":"t","portfolio_name_regexp":"target-name"}}`, "", "target-name"},
		{"unified falls back to top-level", `{"portfolio_name_regexp":"N","target":{"url":"u","token":"t"}}`, "", "N"},
		{"flat", `{"url":"u","token":"t","portfolio_key_regexp":"flat"}`, "flat", ""},
		{"sonarcloud shape top-level", `{"portfolio_key_regexp":"sc","sonarcloud":{"url":"u","token":"t"}}`, "sc", ""},
		{"command-sectioned outer wins", `{"portfolio_key_regexp":"outer","migrate":{"url":"u","token":"t","portfolio_key_regexp":"inner"}}`, "outer", ""},
		{"command-sectioned outer name replaces inner key", `{"portfolio_name_regexp":"outer-name","migrate":{"url":"u","token":"t","portfolio_key_regexp":"inner-key"}}`, "", "outer-name"},
		{"command-sectioned inner", `{"migrate":{"url":"u","token":"t","portfolio_name_regexp":"inner"}}`, "", "inner"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "c.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadMigrateConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.PortfolioKeyRegexp != tc.wantKey || cfg.PortfolioNameRegexp != tc.wantName {
				t.Errorf("got key=%q name=%q, want key=%q name=%q", cfg.PortfolioKeyRegexp, cfg.PortfolioNameRegexp, tc.wantKey, tc.wantName)
			}
		})
	}
}

// #737: migrate reads exclude_branches with the same rule as extract in every
// shape, because extract applies migrate's branch cap after the exclusions.
func TestLoadMigrateConfigFileExcludeBranches(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
	}{
		{"flat", `{"url":"u","token":"t","exclude_branches":["f/*"]}`, []string{"f/*"}},
		{"unified top-level", `{"exclude_branches":["top/*"],"target":{"url":"u","token":"t"}}`, []string{"top/*"}},
		{"unified source only", `{"source":{"exclude_branches":["src/*"]},"target":{"url":"u","token":"t"}}`, []string{"src/*"}},
		{"unified target wins", `{"exclude_branches":["top/*"],"source":{"url":"s"},"target":{"url":"u","token":"t","exclude_branches":["tgt/*"]}}`, []string{"tgt/*"}},
		{"command-sectioned outer", `{"exclude_branches":["top/*"],"migrate":{"url":"u","token":"t","exclude_branches":["in/*"]}}`, []string{"top/*"}},
		{"command-sectioned nested", `{"migrate":{"url":"u","token":"t","exclude_branches":["in/*"]}}`, []string{"in/*"}},
		{"sonarcloud top-level", `{"exclude_branches":["top/*"],"sonarcloud":{"url":"u","token":"t"}}`, []string{"top/*"}},
		{"unset", `{"url":"u","token":"t"}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, c.body))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if len(cfg.ExcludeBranches) != len(c.want) || (len(c.want) > 0 && !reflect.DeepEqual(cfg.ExcludeBranches, c.want)) {
				t.Errorf("ExcludeBranches = %v, want %v", cfg.ExcludeBranches, c.want)
			}
		})
	}
}

func TestLoadMigrateConfigFileExcludeBranchesConflict(t *testing.T) {
	body := `{"source":{"exclude_branches":["a/*"]},"target":{"url":"u","token":"t","exclude_branches":["b/*"]}}`
	if _, err := LoadMigrateConfigFile(writeConfigFixture(t, body)); err == nil {
		t.Fatal("want an exclude_branches conflict error, got nil")
	}
}

// #716: migrate reads max_number_of_branches with the same rule as extract.
func TestLoadMigrateConfigFileMaxNumberOfBranches(t *testing.T) {
	cases := []struct {
		name, body string
		want       int
	}{
		{"flat", `{"url":"u","token":"t","max_number_of_branches":20}`, 20},
		{"unified top-level", `{"max_number_of_branches":15,"target":{"url":"u","token":"t"}}`, 15},
		{"unified source only", `{"source":{"max_number_of_branches":30},"target":{"url":"u","token":"t"}}`, 30},
		{"unified target wins", `{"max_number_of_branches":15,"source":{"url":"s"},"target":{"url":"u","token":"t","max_number_of_branches":40}}`, 40},
		{"command-sectioned outer", `{"max_number_of_branches":12,"migrate":{"url":"u","token":"t","max_number_of_branches":9}}`, 12},
		{"command-sectioned nested", `{"migrate":{"url":"u","token":"t","max_number_of_branches":9}}`, 9},
		{"sonarcloud top-level", `{"max_number_of_branches":12,"sonarcloud":{"url":"u","token":"t"}}`, 12},
		{"sonarcloud settings", `{"sonarcloud":{"url":"u","token":"t"},"settings":{"max_number_of_branches":8}}`, 8},
		{"unset", `{"url":"u","token":"t"}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, c.body))
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MaxNumberOfBranches != c.want {
				t.Errorf("MaxNumberOfBranches = %d, want %d", cfg.MaxNumberOfBranches, c.want)
			}
		})
	}
}

func TestLoadMigrateConfigFileMaxNumberOfBranchesConflict(t *testing.T) {
	body := `{"source":{"max_number_of_branches":5},"target":{"url":"u","token":"t","max_number_of_branches":7}}`
	if _, err := LoadMigrateConfigFile(writeConfigFixture(t, body)); err == nil || !strings.Contains(err.Error(), "max_number_of_branches") {
		t.Fatalf("want a max_number_of_branches conflict error, got %v", err)
	}
}

// #716: a limit set only in the "extract" section of a command-sectioned
// config still reaches migrate, so both commands use the same value.
func TestLoadMigrateConfigFileMaxNumberOfBranchesFromExtractSection(t *testing.T) {
	cfg, err := LoadMigrateConfigFile(writeConfigFixture(t, `{"extract":{"max_number_of_branches":18},"migrate":{"url":"u","token":"t"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxNumberOfBranches != 18 {
		t.Errorf("MaxNumberOfBranches = %d, want 18", cfg.MaxNumberOfBranches)
	}
	cfg, err = LoadMigrateConfigFile(writeConfigFixture(t, `{"extract":{"max_number_of_branches":18},"migrate":{"url":"u","token":"t","max_number_of_branches":6}}`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxNumberOfBranches != 6 {
		t.Errorf("own section must win: got %d, want 6", cfg.MaxNumberOfBranches)
	}
}
