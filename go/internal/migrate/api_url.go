// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package migrate

import "strings"

// cloudAPIURL returns the base URL of the SonarQube Cloud API (the host that
// serves the enterprise, analysis and organization v2 endpoints). override
// (target.api_url) wins when set; otherwise the API host is derived from the
// web URL by prefixing "api.", which holds for production
// (https://sonarcloud.io/ → https://api.sonarcloud.io/, likewise sonarqube.us)
// and for sc-staging.io, but not for every dev environment: Dev20 serves its
// web API at dev20.sc-dev20.io and its API at api.sc-dev20.io. The result
// always ends with "/", like the derived value for the default URL.
func cloudAPIURL(cloudURL, override string) string {
	apiURL := strings.TrimSpace(override)
	if apiURL == "" {
		apiURL = strings.Replace(cloudURL, "https://", "https://api.", 1)
	}
	if !strings.HasSuffix(apiURL, "/") {
		apiURL += "/"
	}
	return apiURL
}
