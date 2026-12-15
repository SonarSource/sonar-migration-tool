// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCloudAPIURL(t *testing.T) {
	cases := []struct{ url, override, want string }{
		{"https://sonarcloud.io/", "", "https://api.sonarcloud.io/"},
		{"https://sonarqube.us", "", "https://api.sonarqube.us/"},
		{"https://sc-staging.io/", "", "https://api.sc-staging.io/"},
		{"https://dev20.sc-dev20.io", "https://api.sc-dev20.io", "https://api.sc-dev20.io/"},
		{"https://dev20.sc-dev20.io/", " https://api.sc-dev20.io/ ", "https://api.sc-dev20.io/"},
	}
	for _, c := range cases {
		if got := cloudAPIURL(c.url, c.override); got != c.want {
			t.Errorf("cloudAPIURL(%q, %q) = %q, want %q", c.url, c.override, got, c.want)
		}
	}
}

func TestLoadMigrateConfigFileAPIURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	body := `{"target":{"url":"https://dev20.sc-dev20.io","token":"t","api_url":"https://api.sc-dev20.io"}}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadMigrateConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.APIURL != "https://api.sc-dev20.io" {
		t.Errorf("APIURL = %q, want https://api.sc-dev20.io", cfg.APIURL)
	}
	rc, err := LoadResetConfigFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if rc.APIURL != "https://api.sc-dev20.io" {
		t.Errorf("reset APIURL = %q, want https://api.sc-dev20.io", rc.APIURL)
	}
}
