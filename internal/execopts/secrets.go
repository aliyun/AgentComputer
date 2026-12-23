package execopts

import (
	"bytes"
	"encoding/json"
	"io"
)

// ValidateSecretName validates an exact reference, without normalization.
func ValidateSecretName(name string) error {
	if len(name) == 0 || len(name) > 128 || name[0] < 'a' || name[0] > 'z' {
		return invalid("secrets reference", "must match [a-z][a-z0-9_-]{0,127}")
	}
	for i := 1; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return invalid("secrets reference", "must match [a-z][a-z0-9_-]{0,127}")
		}
	}
	return nil
}

// ParseSecretsJSON rejects duplicate targets and null/non-string references.
// An absent field or top-level null preserves the old no-injection behavior.
func ParseSecretsJSON(raw []byte) (map[string]string, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) {
		return nil, nil
	}
	bad := func() (map[string]string, error) {
		return nil, invalid("secrets", "expected object with unique targets and string references")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return bad()
	}
	refs := make(map[string]string)
	for d.More() {
		t, err = d.Token()
		if err != nil {
			return bad()
		}
		name, ok := t.(string)
		if !ok {
			return bad()
		}
		if _, duplicate := refs[name]; duplicate {
			return bad()
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || len(value) == 0 || value[0] != '"' {
			return bad()
		}
		var ref string
		if json.Unmarshal(value, &ref) != nil {
			return bad()
		}
		refs[name] = ref
	}
	if t, err = d.Token(); err != nil || t != json.Delim('}') {
		return bad()
	}
	if _, err = d.Token(); err != io.EOF {
		return bad()
	}
	return refs, nil
}
