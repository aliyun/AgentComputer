package model

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestIsolationConfigJSONTransportFields(t *testing.T) {
	config := IsolationConfig{
		Networks:      NetworkModeShare,
		ReadonlyPaths: []string{"/usr"},
		WritablePaths: []string{"/data"},
		HiddenPaths:   []string{"/secret"},
	}
	data, err := json.Marshal(config)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"Networks":"share","ReadonlyPaths":["/usr"],"WritablePaths":["/data"],"HiddenPaths":["/secret"]}`
	if string(data) != want {
		t.Fatalf("transport JSON = %s, want %s", data, want)
	}
	var decoded IsolationConfig
	if err := json.Unmarshal([]byte(want), &decoded); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(config, decoded) {
		t.Fatalf("decoded config = %#v, want %#v", decoded, config)
	}
	data, err = json.Marshal(IsolationConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "{}" {
		t.Fatalf("empty transport JSON = %s, want {}", data)
	}
}

func TestIsolationConfigValidate(t *testing.T) {
	cases := []struct {
		name        string
		config      IsolationConfig
		wantErr     bool
		wantField   string
		wantSubCode string
	}{
		{
			name:    "empty config is valid (defaults to unshare)",
			config:  IsolationConfig{},
			wantErr: false,
		},
		{
			name: "valid full config without overlap",
			config: IsolationConfig{
				Networks:      NetworkModeShare,
				ReadonlyPaths: []string{"/usr", "/lib", "/etc"},
				WritablePaths: []string{"/data/workspace", "/var/log/app"},
				HiddenPaths:   []string{"/root/.ssh", "/etc/shadow"},
			},
			wantErr: false,
		},
		{
			name: "nested paths across readonly and writable are allowed",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/usr"},
				WritablePaths: []string{"/usr/local"},
			},
			wantErr: false,
		},
		{
			name: "unshare network mode explicit is valid",
			config: IsolationConfig{
				Networks: NetworkModeUnshare,
			},
			wantErr: false,
		},
		{
			name: "invalid network mode",
			config: IsolationConfig{
				Networks: "host",
			},
			wantErr:     true,
			wantField:   "Networks",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "readonly writable overlap",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/etc"},
				WritablePaths: []string{"/etc"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "readonly writable overlap after cleaning",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/etc/"},
				WritablePaths: []string{"/etc/./"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "hidden overlaps readonly",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/etc"},
				HiddenPaths:   []string{"/etc"},
			},
			wantErr:     true,
			wantField:   "HiddenPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "hidden overlaps writable",
			config: IsolationConfig{
				WritablePaths: []string{"/data"},
				HiddenPaths:   []string{"/data"},
			},
			wantErr:     true,
			wantField:   "HiddenPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "relative readonly path",
			config: IsolationConfig{
				ReadonlyPaths: []string{"usr/local"},
			},
			wantErr:     true,
			wantField:   "ReadonlyPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "relative writable path",
			config: IsolationConfig{
				WritablePaths: []string{"./data"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "relative hidden path",
			config: IsolationConfig{
				HiddenPaths: []string{"relative/secret"},
			},
			wantErr:     true,
			wantField:   "HiddenPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "empty path treated as non-absolute",
			config: IsolationConfig{
				ReadonlyPaths: []string{""},
			},
			wantErr:     true,
			wantField:   "ReadonlyPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		// Reserved path checks: /proc, /dev, /tmp, /run, /workspace are
		// occupied by mandatory bwrap args or the working directory mount and
		// must not appear in ReadonlyPaths or WritablePaths.
		{
			name: "reserved /tmp in WritablePaths",
			config: IsolationConfig{
				WritablePaths: []string{"/tmp"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "reserved /proc in ReadonlyPaths",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/proc"},
			},
			wantErr:     true,
			wantField:   "ReadonlyPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "reserved /dev in WritablePaths",
			config: IsolationConfig{
				WritablePaths: []string{"/dev"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "reserved /run in ReadonlyPaths",
			config: IsolationConfig{
				ReadonlyPaths: []string{"/run"},
			},
			wantErr:     true,
			wantField:   "ReadonlyPaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "reserved /workspace in WritablePaths",
			config: IsolationConfig{
				WritablePaths: []string{"/workspace"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
		{
			name: "reserved path among other valid paths",
			config: IsolationConfig{
				WritablePaths: []string{"/data", "/tmp"},
			},
			wantErr:     true,
			wantField:   "WritablePaths",
			wantSubCode: "IsolationSetupFailed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			field, err := tc.config.Validate()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				if field != tc.wantField {
					t.Errorf("invalid field = %q, want %q", field, tc.wantField)
				}
				if err.SubCode != tc.wantSubCode {
					t.Errorf("error subcode = %q, want %q", err.SubCode, tc.wantSubCode)
				}
				if err.Code != "IsolationError" {
					t.Errorf("error code = %q, want %q", err.Code, "IsolationError")
				}
				return
			}
			if err != nil {
				t.Fatalf("expected no error, got %v (field %q)", err, field)
			}
			if field != "" {
				t.Errorf("expected empty invalid field, got %q", field)
			}
		})
	}
}
