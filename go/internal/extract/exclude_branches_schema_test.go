// Copyright (C) SonarSource Sàrl
// For more information, see https://sonarsource.com/legal/
// mailto:info AT sonarsource DOT com

package extract

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// #737: extract and migrate read exclude_branches at the top level and in the
// unified source and target blocks. The schema is strict
// (additionalProperties: false), so each of those places must declare it or
// schema-validating editors reject a config the tool accepts.
func TestConfigSchemaDeclaresExcludeBranches(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "schemas", "config.schema.json"))
	if err != nil {
		t.Fatalf("reading schema: %v", err)
	}
	type props struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	var schema struct {
		props
		Defs map[string]props `json:"$defs"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatalf("parsing schema: %v", err)
	}
	places := map[string]map[string]json.RawMessage{
		"top level":   schema.Properties,
		"sourceBlock": schema.Defs["sourceBlock"].Properties,
		"targetBlock": schema.Defs["targetBlock"].Properties,
	}
	for name, p := range places {
		if _, ok := p["exclude_branches"]; !ok {
			t.Errorf("schema %s has no exclude_branches property", name)
		}
	}
}
