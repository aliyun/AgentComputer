package execopts

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestSecretReferencesShapeAndClone(t *testing.T) {
	original := Options{Env: map[string]string{"REGION": "literal"}, Secrets: map[string]string{"KEY": "api-key", "ALIAS": "api-key"}}
	got, err := ValidateAndClone(original, Shell)
	if err != nil || !got.SecretSensitive || got.Empty() {
		t.Fatal("valid references rejected")
	}
	original.Secrets["KEY"] = "changed"
	original.Env["REGION"] = "changed"
	if got.Secrets["KEY"] != "api-key" || got.Env["REGION"] != "literal" {
		t.Fatal("maps shared")
	}
	for _, tc := range []struct {
		options Options
		kind    Kind
	}{
		{Options{Secrets: map[string]string{"KEY": ""}}, Shell},
		{Options{Secrets: map[string]string{"KEY": "Upper"}}, Shell},
		{Options{Secrets: map[string]string{"KEY": " spaced "}}, Shell},
		{Options{Secrets: map[string]string{"KEY": strings.Repeat("a", 129)}}, Shell},
		{Options{Secrets: map[string]string{"1KEY": "api-key"}}, Shell},
		{Options{Secrets: map[string]string{"PWD": "api-key"}}, Shell},
		{Options{Secrets: map[string]string{"TMPDIR": "api-key"}}, Code},
		{Options{Secrets: map[string]string{"GOTMPDIR": "api-key"}}, Code},
		{Options{Secrets: map[string]string{"GOCACHE": "api-key"}}, Code},
		{Options{Secrets: map[string]string{"KEY": "api-key"}, Env: map[string]string{"KEY": ""}}, Shell},
	} {
		if _, err := ValidateAndClone(tc.options, tc.kind); err == nil {
			t.Fatal("invalid reference accepted")
		}
	}
	many := Options{Env: map[string]string{}, Secrets: map[string]string{"KEY": "api-key"}}
	for i := 0; i < MaxEnvCount; i++ {
		many.Env["E"+strings.Repeat("a", i)] = ""
	}
	if _, err := ValidateAndClone(many, Shell); err == nil {
		t.Fatal("combined count not enforced")
	}
	if _, err := ValidateAndClone(Options{SecretSensitive: true}, Shell); err != nil {
		t.Fatal(err)
	}
}

func TestParseSecretsJSONStrictTargets(t *testing.T) {
	for _, raw := range []string{`[]`, `"x"`, `1`, `{"KEY":null}`, `{"KEY":true}`, `{"KEY":{}}`, `{"KEY":"a","KEY":"b"}`, `{"KEY":"a","\u004bEY":"b"}`, `{} {}`} {
		if _, err := ParseSecretsJSON([]byte(raw)); err == nil {
			t.Fatalf("accepted invalid shape %s", raw)
		}
	}
	for _, raw := range []string{"", `null`, `{}`} {
		refs, err := ParseSecretsJSON([]byte(raw))
		if err != nil || len(refs) != 0 {
			t.Fatal("no-injection form rejected")
		}
	}
	raw, _ := json.Marshal(map[string]string{"KEY": "api-key"})
	refs, err := ParseSecretsJSON(raw)
	if err != nil || refs["KEY"] != "api-key" {
		t.Fatal("valid mapping rejected")
	}
}
