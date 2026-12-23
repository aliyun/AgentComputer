package apitypes

import (
	"encoding/json"
	"strings"
	"testing"
)

// exampleCapabilities is the response documented in the REST guide.
const exampleCapabilities = `{
  "api_version": "v1",
  "server_version": "dev",
  "mode": "docker",
  "features": {
    "shell": {"supported": true, "enabled": true},
    "code": {"supported": true, "enabled": true},
    "files": {"supported": true, "enabled": true},
    "shell.cwd": {"supported": true, "enabled": true},
    "shell.env": {"supported": true, "enabled": true},
    "code.cwd": {"supported": true, "enabled": true},
    "code.env": {"supported": true, "enabled": true},
    "shell.structured_result": {"supported": false, "enabled": false},
    "code.structured_result": {"supported": false, "enabled": false}
  },
  "limits": {
    "shell": {"default_timeout_seconds": 120, "max_timeout_seconds": 600, "stdout_max_bytes": 30000, "stderr_max_bytes": 30000},
    "code": {"default_timeout_seconds": 30, "max_timeout_seconds": 300, "stdout_max_bytes": 50000, "stderr_max_bytes": 50000},
    "files": {
      "text_read_max_bytes": 5242880,
      "base64_read_max_bytes": 1048576,
      "read_many_max_paths": 50,
      "grep_default_max_results": 1000,
      "grep_max_file_bytes": 10485760,
      "upload": {"unlimited": false, "max_bytes": 104857600}
    }
  }
}`

// decodeExample parses the example into a generic tree, so a case can mutate
// one field and re-encode it.
func decodeExample(t *testing.T) map[string]any {
	t.Helper()
	var tree map[string]any
	if err := json.Unmarshal([]byte(exampleCapabilities), &tree); err != nil {
		t.Fatal(err)
	}
	return tree
}

func parseAndValidate(data []byte) (*CapabilitiesResponse, error) {
	var caps CapabilitiesResponse
	if err := json.Unmarshal(data, &caps); err != nil {
		return nil, err
	}
	if err := caps.Validate(); err != nil {
		return nil, err
	}
	return &caps, nil
}

func TestCapabilitiesExampleIsValid(t *testing.T) {
	caps, err := parseAndValidate([]byte(exampleCapabilities))
	if err != nil {
		t.Fatalf("example rejected: %v", err)
	}
	if !caps.Features[FeatureShellCwd].Enabled || caps.Features[FeatureCodeStructuredResult].Supported {
		t.Errorf("features decoded wrong: %+v", caps.Features)
	}
	if caps.Limits.Files == nil || caps.Limits.Files.Upload.MaxBytes == nil || *caps.Limits.Files.Upload.MaxBytes != 104857600 {
		t.Errorf("upload decoded wrong: %+v", caps.Limits.Files)
	}
}

func TestCapabilitiesRoundTrip(t *testing.T) {
	caps, err := parseAndValidate([]byte(exampleCapabilities))
	if err != nil {
		t.Fatal(err)
	}
	caps.Features[FeatureFiles] = FeatureState{Supported: true}
	caps.Limits.Files = nil
	data, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"files":null`) {
		t.Errorf("disabled files must encode as explicit null: %s", data)
	}
	if _, err := parseAndValidate(data); err != nil {
		t.Errorf("files-disabled snapshot rejected: %v", err)
	}
}

func TestCapabilitiesUnlimitedUpload(t *testing.T) {
	tree := decodeExample(t)
	files := tree["limits"].(map[string]any)["files"].(map[string]any)
	files["upload"] = map[string]any{"unlimited": true, "max_bytes": nil}
	data, _ := json.Marshal(tree)
	caps, err := parseAndValidate(data)
	if err != nil {
		t.Fatalf("unlimited upload rejected: %v", err)
	}
	if !caps.Limits.Files.Upload.Unlimited || caps.Limits.Files.Upload.MaxBytes != nil {
		t.Errorf("upload = %+v", caps.Limits.Files.Upload)
	}
}

func TestCapabilitiesToleratesUnknownFields(t *testing.T) {
	tree := decodeExample(t)
	tree["future"] = "x"
	tree["mode"] = "some-future-mode"
	tree["features"].(map[string]any)["shell.future"] = map[string]any{"supported": true, "enabled": false, "extra": 1}
	data, _ := json.Marshal(tree)
	if _, err := parseAndValidate(data); err != nil {
		t.Errorf("unknown fields must be tolerated: %v", err)
	}
}

func TestCapabilitiesRejectsInvalid(t *testing.T) {
	limits := func(tree map[string]any) map[string]any { return tree["limits"].(map[string]any) }
	features := func(tree map[string]any) map[string]any { return tree["features"].(map[string]any) }
	setFeature := func(key string, supported, enabled any) func(map[string]any) {
		return func(tree map[string]any) {
			features(tree)[key] = map[string]any{"supported": supported, "enabled": enabled}
		}
	}

	cases := []struct {
		name   string
		mutate func(map[string]any)
	}{
		{"missing api_version", func(tree map[string]any) { delete(tree, "api_version") }},
		{"empty api_version", func(tree map[string]any) { tree["api_version"] = "" }},
		{"unknown api_version", func(tree map[string]any) { tree["api_version"] = "v2" }},
		{"empty server_version", func(tree map[string]any) { tree["server_version"] = "" }},
		{"null mode", func(tree map[string]any) { tree["mode"] = nil }},
		{"numeric mode", func(tree map[string]any) { tree["mode"] = 1 }},
		{"null features", func(tree map[string]any) { tree["features"] = nil }},
		{"missing limits", func(tree map[string]any) { delete(tree, "limits") }},
		{"null limits", func(tree map[string]any) { tree["limits"] = nil }},
		{"missing required feature", func(tree map[string]any) { delete(features(tree), FeatureCodeEnv) }},
		{"null feature", func(tree map[string]any) { features(tree)[FeatureShellCwd] = nil }},
		{"feature missing enabled", func(tree map[string]any) {
			features(tree)[FeatureShell] = map[string]any{"supported": true}
		}},
		{"feature with string bool", setFeature(FeatureShell, "true", true)},
		{"feature with numeric bool", setFeature(FeatureShell, true, 1)},
		{"enabled without supported", setFeature(FeatureShellStructuredResult, false, true)},
		{"child supported beyond parent", func(tree map[string]any) {
			setFeature(FeatureCode, false, false)(tree)
			limits(tree)["code"] = nil
		}},
		{"child enabled beyond parent", func(tree map[string]any) {
			setFeature(FeatureShell, true, false)(tree)
			limits(tree)["shell"] = nil
		}},
		{"limits missing files key", func(tree map[string]any) { delete(limits(tree), "files") }},
		{"enabled but null limits", func(tree map[string]any) { limits(tree)["shell"] = nil }},
		{"disabled but non-null limits", setFeature(FeatureFiles, true, false)},
		{"zero limit", func(tree map[string]any) {
			limits(tree)["shell"].(map[string]any)["stdout_max_bytes"] = 0
		}},
		{"negative limit", func(tree map[string]any) {
			limits(tree)["files"].(map[string]any)["read_many_max_paths"] = -1
		}},
		{"missing limit field", func(tree map[string]any) {
			delete(limits(tree)["code"].(map[string]any), "stderr_max_bytes")
		}},
		{"float limit", func(tree map[string]any) {
			limits(tree)["code"].(map[string]any)["max_timeout_seconds"] = 1.5
		}},
		{"boolean limit", func(tree map[string]any) {
			limits(tree)["code"].(map[string]any)["max_timeout_seconds"] = true
		}},
		{"default above max", func(tree map[string]any) {
			limits(tree)["shell"].(map[string]any)["default_timeout_seconds"] = 601
		}},
		{"unlimited with max_bytes", func(tree map[string]any) {
			limits(tree)["files"].(map[string]any)["upload"] = map[string]any{"unlimited": true, "max_bytes": 1}
		}},
		{"limited without max_bytes", func(tree map[string]any) {
			limits(tree)["files"].(map[string]any)["upload"] = map[string]any{"unlimited": false, "max_bytes": nil}
		}},
		{"upload missing max_bytes", func(tree map[string]any) {
			limits(tree)["files"].(map[string]any)["upload"] = map[string]any{"unlimited": true}
		}},
		{"upload zero max_bytes", func(tree map[string]any) {
			limits(tree)["files"].(map[string]any)["upload"] = map[string]any{"unlimited": false, "max_bytes": 0}
		}},
		{"missing upload", func(tree map[string]any) {
			delete(limits(tree)["files"].(map[string]any), "upload")
		}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := decodeExample(t)
			tc.mutate(tree)
			data, err := json.Marshal(tree)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseAndValidate(data); err == nil {
				t.Errorf("accepted invalid snapshot: %s", data)
			}
		})
	}
}
