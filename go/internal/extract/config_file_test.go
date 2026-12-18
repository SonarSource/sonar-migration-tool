// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/sonar-solutions/sonar-migration-tool/internal/common"
)

// The legacy config shapes are no longer shipped as example files (the
// examples/ directory was consolidated in #408), but the parser still
// supports them. These fixtures keep one representative document per shape
// inline so the parser is exercised independently of the docs examples.
const (
	flatExtractJSON = `{
  "url": "http://localhost:9000",
  "token": "YOUR_SONARQUBE_TOKEN_HERE",
  "export_directory": "./files",
  "concurrency": 10,
  "timeout": 60
}`
	commandSectionedExtractJSON = `{
  "extract": {
    "url": "http://localhost:9000",
    "token": "YOUR_SONARQUBE_TOKEN_HERE",
    "export_directory": "./files",
    "extract_type": "all",
    "concurrency": 10,
    "timeout": 60
  },
  "migrate": { "url": "https://sonarcloud.io/", "token": "y" }
}`
	sideSectionedExtractJSON = `{
  "sonarqube": { "url": "http://localhost:9000", "token": "YOUR_SONARQUBE_ADMIN_TOKEN_HERE" },
  "sonarcloud": { "url": "https://sonarcloud.io/", "token": "y" },
  "settings": { "export_directory": "./files", "concurrency": 10, "timeout": 60 }
}`
)

func TestLoadExtractConfigFileShapes(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    ExtractConfig
	}{
		{
			name:    "shape 1 - flat",
			content: flatExtractJSON,
			want: ExtractConfig{
				URL:             "http://localhost:9000",
				Token:           "YOUR_SONARQUBE_TOKEN_HERE",
				ExportDirectory: "./files",
				Concurrency:     10,
				Timeout:         60,
				// #554: an absent history_min_interval_days loads as the
				// "caller said nothing" sentinel, not 0 (0 means "no spacing").
				HistoryMinIntervalDays: HistoryUnset,
			},
		},
		{
			name:    "shape 2 - command-sectioned",
			content: commandSectionedExtractJSON,
			want: ExtractConfig{
				URL:             "http://localhost:9000",
				Token:           "YOUR_SONARQUBE_TOKEN_HERE",
				ExportDirectory: "./files",
				ExtractType:     "all",
				Concurrency:     10,
				Timeout:         60,
				// #554: an absent history_min_interval_days loads as the
				// "caller said nothing" sentinel, not 0 (0 means "no spacing").
				HistoryMinIntervalDays: HistoryUnset,
			},
		},
		{
			name:    "shape 3 - side-sectioned",
			content: sideSectionedExtractJSON,
			want: ExtractConfig{
				URL:             "http://localhost:9000",
				Token:           "YOUR_SONARQUBE_ADMIN_TOKEN_HERE",
				ExportDirectory: "./files",
				Concurrency:     10,
				Timeout:         60,
				// #554: an absent history_min_interval_days loads as the
				// "caller said nothing" sentinel, not 0 (0 means "no spacing").
				HistoryMinIntervalDays: HistoryUnset,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatalf("writing fixture: %v", err)
			}
			got, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("LoadExtractConfigFile(%s): %v", tc.name, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("ExtractConfig mismatch\n got=%+v\nwant=%+v", got, tc.want)
			}
		})
	}
}

func TestLoadExtractConfigFileSnakeCaseFields(t *testing.T) {
	// Regression for issue #158: every snake_case field in the flat
	// shape must round-trip into the corresponding CamelCase struct
	// field. Before the fix, json.Unmarshal silently dropped these
	// because ExtractConfig had no json: tags, so users had to type
	// "exportDirectory" / "extractType" / etc. instead of the
	// documented snake_case keys.
	f, err := os.CreateTemp(t.TempDir(), "extract-cfg-*.json")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{
		"url": "http://sq.example.com:9000",
		"token": "tok",
		"export_directory": "/data/files",
		"extract_type": "all",
		"pem_file_path": "/certs/client.pem",
		"key_file_path": "/certs/client.key",
		"cert_password": "secret",
		"concurrency": 25,
		"timeout": 90,
		"extract_id": "resume-me",
		"target_task": "getRules",
		"skip_project_data_migration": true,
		"skip_issue_sync": true
	}`)
	f.Close()

	got, err := LoadExtractConfigFile(f.Name())
	if err != nil {
		t.Fatalf("LoadExtractConfigFile: %v", err)
	}

	want := ExtractConfig{
		URL:                      "http://sq.example.com:9000",
		Token:                    "tok",
		ExportDirectory:          "/data/files",
		ExtractType:              "all",
		PEMFilePath:              "/certs/client.pem",
		KeyFilePath:              "/certs/client.key",
		CertPassword:             "secret",
		Concurrency:              25,
		Timeout:                  90,
		ExtractID:                "resume-me",
		TargetTask:               "getRules",
		SkipProjectDataMigration: true,
		SkipIssueSync:            true,
		// #554: an absent history_min_interval_days loads as the
		// "caller said nothing" sentinel, not 0 (0 means "no spacing").
		HistoryMinIntervalDays: HistoryUnset,
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("snake_case round-trip mismatch\n got=%+v\nwant=%+v", got, want)
	}
}

func TestLoadExtractConfigFileErrors(t *testing.T) {
	t.Run("missing file", func(t *testing.T) {
		_, err := LoadExtractConfigFile("/nonexistent/path/does-not-exist.json")
		if err == nil {
			t.Fatal("expected error for missing file, got nil")
		}
	})

	t.Run("malformed JSON", func(t *testing.T) {
		f, err := os.CreateTemp(t.TempDir(), "bad-*.json")
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("{not valid")
		f.Close()
		_, err = LoadExtractConfigFile(f.Name())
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
		_, err = LoadExtractConfigFile(f.Name())
		if err == nil {
			t.Fatal("expected error for empty file, got nil")
		}
	})
}

// #266 unified shape: extract pulls from "source", with top-level
// concurrency / timeout / export_directory as defaults.
func TestLoadExtractConfigFileUnifiedShape(t *testing.T) {
	body := `{
  "concurrency": 12,
  "timeout": 90,
  "export_directory": "./out",
  "source": {
    "url": "https://sq.example.com",
    "token": "squ_token",
    "extract_type": "all",
    "pem_file_path": "/pem",
    "extract_id": "extract-7",
    "target_task": "getProjects"
  },
  "target": {
    "url": "ignored-by-extract",
    "token": "ignored"
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.URL != "https://sq.example.com" || cfg.Token != "squ_token" {
		t.Errorf("URL/Token: %+v", cfg)
	}
	if cfg.ExportDirectory != "./out" {
		t.Errorf("ExportDirectory: %q", cfg.ExportDirectory)
	}
	if cfg.Concurrency != 12 || cfg.Timeout != 90 {
		t.Errorf("top-level defaults: concurrency=%d timeout=%d", cfg.Concurrency, cfg.Timeout)
	}
	if cfg.ExtractType != "all" || cfg.PEMFilePath != "/pem" ||
		cfg.ExtractID != "extract-7" || cfg.TargetTask != "getProjects" {
		t.Errorf("source-block fields: %+v", cfg)
	}
}

// Source block overrides top-level concurrency / timeout when set.
func TestLoadExtractConfigFileUnifiedShape_SourceOverridesGlobals(t *testing.T) {
	body := `{
  "concurrency": 10,
  "timeout": 60,
  "source": {
    "url": "u", "token": "t",
    "concurrency": 25,
    "timeout": 120
  }
}`
	dir := t.TempDir()
	path := dir + "/unified.json"
	os.WriteFile(path, []byte(body), 0o644)
	cfg, _ := LoadExtractConfigFile(path)
	if cfg.Concurrency != 25 || cfg.Timeout != 120 {
		t.Errorf("override: concurrency=%d timeout=%d", cfg.Concurrency, cfg.Timeout)
	}
}

// #586: "insecure" lives next to the mTLS fields — under "source" in the
// unified shape, top-level in the flat shape — and must default to false
// when absent so an existing config file keeps verifying certificates.
func TestLoadExtractConfigFileInsecure(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"unified source block", `{"source": {"url": "u", "token": "t", "insecure": true}}`, true},
		{"unified absent", `{"source": {"url": "u", "token": "t"}}`, false},
		{"flat shape", `{"url": "u", "token": "t", "insecure": true}`, true},
		{"flat absent", `{"url": "u", "token": "t"}`, false},
		{"command-sectioned", `{"extract": {"url": "u", "token": "t", "insecure": true}}`, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := t.TempDir() + "/insecure.json"
			if err := os.WriteFile(path, []byte(tc.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.Insecure != tc.want {
				t.Errorf("Insecure = %v, want %v", cfg.Insecure, tc.want)
			}
		})
	}
}

// #536: "objects" and "project_key" are top-level-only fields, present in
// every documented shape. These tests round-trip them the same way the
// TestLoadExtractConfigFileUnifiedShape* tests above round-trip the rest
// of the unified shape's fields, plus the flat and command-sectioned
// shapes where the "global level" placement matters most.
// The following TestLoadExtractConfigFileObjectsAndProjectKey_* functions
// were originally one function with a t.Run per shape; split into
// independent top-level tests to keep cognitive complexity low (each
// covers exactly one config-file shape).

func TestLoadExtractConfigFileObjectsAndProjectKey_FlatShape(t *testing.T) {
	body := `{
  "url": "http://sq.example.com",
  "token": "tok",
  "objects": ["quality_gates", "qp"],
  "project_key": "BANKING_.+"
}`
	path := filepath.Join(t.TempDir(), "flat.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectQualityGates] || !cfg.Objects[common.ObjectQualityProfiles] {
		t.Errorf("expected quality_gates + quality_profiles (via qp alias), got %+v", cfg.Objects)
	}
	if len(cfg.Objects) != 2 {
		t.Errorf("expected exactly 2 categories, got %+v", cfg.Objects)
	}
	if cfg.ProjectKey != "BANKING_.+" {
		t.Errorf("ProjectKey: got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_UnifiedShape(t *testing.T) {
	body := `{
  "objects": ["groups"],
  "project_key": "my-project",
  "source": { "url": "u", "token": "t" }
}`
	path := filepath.Join(t.TempDir(), "unified.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectGroups] || len(cfg.Objects) != 1 {
		t.Errorf("Objects: got %+v", cfg.Objects)
	}
	if cfg.ProjectKey != "my-project" {
		t.Errorf("ProjectKey: got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_SideSectionedShape(t *testing.T) {
	body := `{
  "sonarqube": { "url": "http://sq.example.com", "token": "tok" },
  "objects": ["portfolios"],
  "project_key": "PORTFOLIO_PROJ"
}`
	path := filepath.Join(t.TempDir(), "side.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectPortfolios] || len(cfg.Objects) != 1 {
		t.Errorf("Objects: got %+v", cfg.Objects)
	}
	if cfg.ProjectKey != "PORTFOLIO_PROJ" {
		t.Errorf("ProjectKey: got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_CommandSectionedGlobalWins(t *testing.T) {
	body := `{
  "objects": ["settings"],
  "project_key": "GLOBAL_PROJ",
  "extract": {
    "url": "http://sq.example.com",
    "token": "tok",
    "objects": ["projects"],
    "project_key": "NESTED_PROJ"
  }
}`
	path := filepath.Join(t.TempDir(), "sectioned.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectSettings] || len(cfg.Objects) != 1 {
		t.Errorf("expected global-level objects (settings) to win, got %+v", cfg.Objects)
	}
	if cfg.ProjectKey != "GLOBAL_PROJ" {
		t.Errorf("expected global-level project_key to win, got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_CommandSectionedFallsBackToNested(t *testing.T) {
	body := `{
  "extract": {
    "url": "http://sq.example.com",
    "token": "tok",
    "objects": ["projects"],
    "project_key": "NESTED_PROJ"
  }
}`
	path := filepath.Join(t.TempDir(), "sectioned-fallback.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !cfg.Objects[common.ObjectProjects] || len(cfg.Objects) != 1 {
		t.Errorf("expected fallback to nested objects (projects), got %+v", cfg.Objects)
	}
	if cfg.ProjectKey != "NESTED_PROJ" {
		t.Errorf("expected fallback to nested project_key, got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_NoObjectsMeansEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "no-objects.json")
	if err := os.WriteFile(path, []byte(`{"url": "u", "token": "t"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.Objects != nil {
		t.Errorf("expected nil Objects, got %+v", cfg.Objects)
	}
}

// #592: "project_key_regexp" is the deprecated "project_key"'s
// replacement. Both round-trip; project_key_regexp wins when both are set.
func TestLoadExtractConfigFileProjectKeyRegexp_FlatShape(t *testing.T) {
	body := `{
  "url": "http://sq.example.com",
  "token": "tok",
  "project_key_regexp": "BANKING_.+"
}`
	path := filepath.Join(t.TempDir(), "flat-project-key-regexp.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKey != "BANKING_.+" {
		t.Errorf("ProjectKey: got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileProjectKeyRegexp_DeprecatedProjectKeyStillWorks(t *testing.T) {
	body := `{
  "url": "http://sq.example.com",
  "token": "tok",
  "project_key": "LEGACY_.+"
}`
	path := filepath.Join(t.TempDir(), "flat-deprecated-project-key.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKey != "LEGACY_.+" {
		t.Errorf("expected deprecated project_key to still resolve, got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileProjectKeyRegexp_BothSetNewWins(t *testing.T) {
	body := `{
  "url": "http://sq.example.com",
  "token": "tok",
  "project_key": "LEGACY_.+",
  "project_key_regexp": "NEW_.+"
}`
	path := filepath.Join(t.TempDir(), "flat-both-project-key.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKey != "NEW_.+" {
		t.Errorf("expected project_key_regexp to win over project_key, got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileProjectKeyRegexp_UnifiedShape_SourceOverridesTopLevel(t *testing.T) {
	body := `{
  "project_key_regexp": "top-level-.+",
  "source": { "url": "u", "token": "t", "project_key_regexp": "source-.+" }
}`
	path := filepath.Join(t.TempDir(), "unified-project-key-regexp-source.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKey != "source-.+" {
		t.Errorf("expected source.project_key_regexp to win, got %q", cfg.ProjectKey)
	}
}

func TestLoadExtractConfigFileProjectKeyRegexp_UnifiedShape_FallsBackToTopLevel(t *testing.T) {
	body := `{
  "project_key_regexp": "top-level-.+",
  "source": { "url": "u", "token": "t" }
}`
	path := filepath.Join(t.TempDir(), "unified-project-key-regexp-fallback.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.ProjectKey != "top-level-.+" {
		t.Errorf("expected fallback to top-level project_key_regexp, got %q", cfg.ProjectKey)
	}
}

// #582: "branch_regexp" round-trips for the flat shape, same as
// "project_key" above.
func TestLoadExtractConfigFileBranchRegexp_FlatShape(t *testing.T) {
	body := `{
  "url": "http://sq.example.com",
  "token": "tok",
  "branch_regexp": "release/.+"
}`
	path := filepath.Join(t.TempDir(), "flat-branch-regexp.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "release/.+" {
		t.Errorf("BranchRegexp: got %q", cfg.BranchRegexp)
	}
}

// #582: in the unified shape, "source.branch_regexp" wins over the
// top-level "branch_regexp" when both are set.
func TestLoadExtractConfigFileBranchRegexp_UnifiedShape_SourceOverridesTopLevel(t *testing.T) {
	body := `{
  "branch_regexp": "top-level-.+",
  "source": {
    "url": "u", "token": "t",
    "branch_regexp": "source-.+"
  }
}`
	path := filepath.Join(t.TempDir(), "unified-branch-regexp-override.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "source-.+" {
		t.Errorf("expected source.branch_regexp to win, got %q", cfg.BranchRegexp)
	}
}

// #582: in the unified shape, the top-level "branch_regexp" is used when
// the "source" block doesn't set its own.
func TestLoadExtractConfigFileBranchRegexp_UnifiedShape_FallsBackToTopLevel(t *testing.T) {
	body := `{
  "branch_regexp": "top-level-.+",
  "source": { "url": "u", "token": "t" }
}`
	path := filepath.Join(t.TempDir(), "unified-branch-regexp-fallback.json")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchRegexp != "top-level-.+" {
		t.Errorf("expected fallback to top-level branch_regexp, got %q", cfg.BranchRegexp)
	}
}

func TestLoadExtractConfigFileObjectsAndProjectKey_InvalidObjectsValueErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad-objects.json")
	if err := os.WriteFile(path, []byte(`{"url": "u", "token": "t", "objects": ["not_a_real_category"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadExtractConfigFile(path)
	if err == nil {
		t.Fatal("expected an error for an invalid objects value")
	}
	if !strings.Contains(err.Error(), "not_a_real_category") {
		t.Errorf("expected error to name the invalid token, got: %v", err)
	}
}

// #583: branch_analyzed_after precedence tests, one per documented shape,
// mirroring the objects/project_key precedence tests above.

func TestLoadExtractConfigFileBranchAnalyzedAfter_FlatShape(t *testing.T) {
	path := filepath.Join(t.TempDir(), "flat.json")
	body := `{"url": "u", "token": "t", "branch_analyzed_after": "2024-01-01"}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "2024-01-01" {
		t.Errorf("BranchAnalyzedAfter = %q, want %q", cfg.BranchAnalyzedAfter, "2024-01-01")
	}
}

func TestLoadExtractConfigFileBranchAnalyzedAfter_UnifiedShapeTopLevelOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unified.json")
	body := `{
  "branch_analyzed_after": "2024-01-01",
  "source": {"url": "u", "token": "t"}
}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "2024-01-01" {
		t.Errorf("BranchAnalyzedAfter = %q, want top-level fallback %q", cfg.BranchAnalyzedAfter, "2024-01-01")
	}
}

func TestLoadExtractConfigFileBranchAnalyzedAfter_SourceOverridesTopLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unified.json")
	body := `{
  "branch_analyzed_after": "2024-01-01",
  "source": {"url": "u", "token": "t", "branch_analyzed_after": "2025-06-01"}
}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "2025-06-01" {
		t.Errorf("BranchAnalyzedAfter = %q, want source override %q", cfg.BranchAnalyzedAfter, "2025-06-01")
	}
}

// TestLoadExtractConfigFileBranchAnalyzedAfter_SourceExplicitEmptyOverridesTopLevel
// proves the tri-state pointer design (#583): an explicit
// "source.branch_analyzed_after": "" clears a non-empty top-level filter for
// extract, rather than being treated as "not set" and falling through.
func TestLoadExtractConfigFileBranchAnalyzedAfter_SourceExplicitEmptyOverridesTopLevel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "unified.json")
	body := `{
  "branch_analyzed_after": "2024-01-01",
  "source": {"url": "u", "token": "t", "branch_analyzed_after": ""}
}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadExtractConfigFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if cfg.BranchAnalyzedAfter != "" {
		t.Errorf("BranchAnalyzedAfter = %q, want explicit empty override to clear the top-level filter", cfg.BranchAnalyzedAfter)
	}
}

// exclude_branches is read by extract the same way migrate reads it, in each
// config shape, so one config file drives both commands.
func TestLoadExtractConfigFileExcludeBranches(t *testing.T) {
	cases := []struct {
		name, body string
		want       []string
	}{
		{"flat", `{"url":"http://sq","token":"t","exclude_branches":["feature/*","bugfix/*"]}`, []string{"feature/*", "bugfix/*"}},
		{"unified top-level", `{"exclude_branches":["feature/*"],"source":{"url":"u","token":"t"}}`, []string{"feature/*"}},
		{"command-sectioned top-level", `{"exclude_branches":["feature/*"],"extract":{"url":"u","token":"t"}}`, []string{"feature/*"}},
		{"unified source wins", `{"exclude_branches":["top/*"],"source":{"url":"u","token":"t","exclude_branches":["src/*"]}}`, []string{"src/*"}},
		// #737: target.exclude_branches is where migrate reads it, so extract
		// must see it too, or its cap would run on different branches.
		{"unified target only", `{"source":{"url":"u","token":"t"},"target":{"exclude_branches":["tgt/*"]}}`, []string{"tgt/*"}},
		{"unified target wins over top-level", `{"exclude_branches":["top/*"],"source":{"url":"u","token":"t"},"target":{"exclude_branches":["tgt/*"]}}`, []string{"tgt/*"}},
		{"unified source and target equal", `{"source":{"url":"u","token":"t","exclude_branches":["x/*"]},"target":{"exclude_branches":["x/*"]}}`, []string{"x/*"}},
		{"unset", `{"url":"http://sq","token":"t"}`, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfg.json")
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if !slices.Equal(cfg.ExcludeBranches, c.want) {
				t.Errorf("ExcludeBranches = %v, want %v", cfg.ExcludeBranches, c.want)
			}
		})
	}
}

// #737: a unified file whose source and target exclude different branches has
// no reading that keeps extract and migrate in step, so it is rejected.
func TestLoadExtractConfigFileExcludeBranchesConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.json")
	body := `{"source":{"url":"u","token":"t","exclude_branches":["a/*"]},"target":{"exclude_branches":["b/*"]}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := LoadExtractConfigFile(path)
	if err == nil || !strings.Contains(err.Error(), "exclude_branches") {
		t.Fatalf("want an exclude_branches conflict error, got %v", err)
	}
}

// #716: extract reads max_number_of_branches with the same rule as
// exclude_branches: unified target, else source, else top-level.
func TestLoadExtractConfigFileMaxNumberOfBranches(t *testing.T) {
	cases := []struct {
		name, body string
		want       int
	}{
		{"flat", `{"url":"http://sq","token":"t","max_number_of_branches":20}`, 20},
		{"unified top-level", `{"max_number_of_branches":15,"source":{"url":"u","token":"t"}}`, 15},
		{"unified source wins", `{"max_number_of_branches":15,"source":{"url":"u","token":"t","max_number_of_branches":30}}`, 30},
		{"unified target wins", `{"max_number_of_branches":15,"source":{"url":"u","token":"t"},"target":{"max_number_of_branches":40}}`, 40},
		{"command-sectioned top-level", `{"max_number_of_branches":12,"extract":{"url":"u","token":"t"}}`, 12},
		{"unset", `{"url":"http://sq","token":"t"}`, 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfg.json")
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MaxNumberOfBranches != c.want {
				t.Errorf("MaxNumberOfBranches = %d, want %d", cfg.MaxNumberOfBranches, c.want)
			}
		})
	}
}

func TestLoadExtractConfigFileMaxNumberOfBranchesConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.json")
	body := `{"source":{"url":"u","token":"t","max_number_of_branches":5},"target":{"max_number_of_branches":7}}`
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadExtractConfigFile(path); err == nil || !strings.Contains(err.Error(), "max_number_of_branches") {
		t.Fatalf("want a max_number_of_branches conflict error, got %v", err)
	}
}

// #716: a limit set where only migrate used to read it still reaches extract,
// so the two commands run with the same value from one config file.
func TestLoadExtractConfigFileMaxNumberOfBranchesSharedShapes(t *testing.T) {
	cases := []struct {
		name, body string
		want       int
	}{
		{"sonarqube + settings", `{"sonarqube":{"url":"u","token":"t"},"settings":{"max_number_of_branches":25}}`, 25},
		{"sonarqube + settings, top-level wins", `{"max_number_of_branches":30,"sonarqube":{"url":"u","token":"t"},"settings":{"max_number_of_branches":25}}`, 30},
		{"command-sectioned: migrate section only", `{"extract":{"url":"u","token":"t"},"migrate":{"max_number_of_branches":18}}`, 18},
		{"command-sectioned: own section wins", `{"extract":{"url":"u","token":"t","max_number_of_branches":6},"migrate":{"max_number_of_branches":18}}`, 6},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cfg.json")
			if err := os.WriteFile(path, []byte(c.body), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadExtractConfigFile(path)
			if err != nil {
				t.Fatalf("load: %v", err)
			}
			if cfg.MaxNumberOfBranches != c.want {
				t.Errorf("MaxNumberOfBranches = %d, want %d", cfg.MaxNumberOfBranches, c.want)
			}
		})
	}
}

func TestWriteMetadataFileRecordsMaxNumberOfBranches(t *testing.T) {
	dir := t.TempDir()
	if err := writeMetadataFile(dir, extractMeta{URL: "http://x", MaxNumberOfBranches: 17}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "extract.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"max_number_of_branches": 17`) {
		t.Errorf("extract.json does not record the limit:\n%s", data)
	}
}
