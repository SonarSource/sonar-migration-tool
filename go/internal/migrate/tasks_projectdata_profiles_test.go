// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// profileSearchServer answers api/qualityprofiles/search: the organization's
// profiles listed in name order (a non-default custom profile first, as
// SonarQube Cloud does), or, with a project, the profiles that project uses.
func profileSearchServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/qualityprofiles/search" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("project") == "proj" {
			w.Write([]byte(`{"profiles":[
				{"key":"js-assigned","name":"Assigned","language":"js","isDefault":false}]}`))
			return
		}
		w.Write([]byte(`{"profiles":[
			{"key":"js-sip","name":"SIP way","language":"js","isDefault":false},
			{"key":"js-default","name":"SonarSource way","language":"js","isDefault":true},
			{"key":"py-agentic","name":"Sonar agentic AI","language":"py","isDefault":false},
			{"key":"py-default","name":"Sonar way","language":"py","isDefault":true},
			{"key":"go-only","name":"Only","language":"go","isDefault":false}]}`))
	}))
}

func TestBuildSCProfileMapPrefersDefault(t *testing.T) {
	srv := profileSearchServer(t)
	defer srv.Close()
	e := newTestExecutor(srv, srv, t.TempDir())

	got := buildSCProfileMap(context.Background(), e, testCloudOrg)
	for lang, want := range map[string]string{"js": "js-default", "py": "py-default", "go": "go-only"} {
		if got[lang].Key != want {
			t.Errorf("%s: got profile %q, want %q (the organization default, else the first)", lang, got[lang].Key, want)
		}
	}
}

func TestBuildProjectSCProfileMapUsesProjectProfiles(t *testing.T) {
	srv := profileSearchServer(t)
	defer srv.Close()
	e := newTestExecutor(srv, srv, t.TempDir())

	got := buildProjectSCProfileMap(context.Background(), e, testCloudOrg, "proj")
	if got["js"].Key != "js-assigned" {
		t.Errorf("js: got %q, want the project's own profile js-assigned", got["js"].Key)
	}
	if got["py"].Key != "py-default" {
		t.Errorf("py: got %q, want the organization default py-default", got["py"].Key)
	}
}
