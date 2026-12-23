package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"unicode/utf8"
)

const MaxPolicyBytes = 64 * 1024

// StrictObject validates an exact, case-sensitive object schema. It also checks
// nested objects for duplicate keys before encoding/json can discard them.
func StrictObject(data []byte, allowed []string) (map[string]json.RawMessage, error) {
	return StrictObjectLimit(data, allowed, MaxPolicyBytes)
}

// StrictObjectLimit shares the strict JSON grammar with larger internal envelopes.
// Policy.Parse always retains its separate 64 KiB limit.
func StrictObjectLimit(data []byte, allowed []string, limit int) (map[string]json.RawMessage, error) {
	if len(data) > limit || !utf8.Valid(data) {
		return nil, errors.New("invalid json size or utf-8")
	}
	if err := validEscapes(data); err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := validateValue(dec, 0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("trailing or invalid json")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil || obj == nil {
		return nil, errors.New("expected json object")
	}
	for key := range obj {
		found := false
		for _, name := range allowed {
			if key == name {
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New("unknown json field")
		}
	}
	return obj, nil
}

func validateValue(dec *json.Decoder, depth int) error {
	if depth > 64 {
		return errors.New("json nesting limit exceeded")
	}
	tok, err := dec.Token()
	if err != nil {
		return errors.New("invalid json")
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]bool)
		for dec.More() {
			key, err := dec.Token()
			name, ok := key.(string)
			if err != nil || !ok || seen[name] {
				return errors.New("invalid or duplicate json field")
			}
			seen[name] = true
			if err := validateValue(dec, depth+1); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := validateValue(dec, depth+1); err != nil {
				return err
			}
		}
	default:
		return errors.New("invalid json delimiter")
	}
	end, err := dec.Token()
	if err != nil || (delim == '{' && end != json.Delim('}')) || (delim == '[' && end != json.Delim(']')) {
		return errors.New("invalid json delimiter")
	}
	return nil
}

// encoding/json replaces unpaired UTF-16 surrogates silently. Reject these too,
// so neither field names nor string values acquire replacement characters.
func validEscapes(data []byte) error {
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			return errors.New("invalid json escape")
		}
		if data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			return errors.New("invalid unicode escape")
		}
		n, err := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if err != nil {
			return errors.New("invalid unicode escape")
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return errors.New("unpaired unicode surrogate")
		}
		if n < 0xd800 || n > 0xdbff {
			continue
		}
		if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
			return errors.New("unpaired unicode surrogate")
		}
		low, err := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
		if err != nil || low < 0xdc00 || low > 0xdfff {
			return errors.New("unpaired unicode surrogate")
		}
		i += 6
	}
	return nil
}

func integer(raw json.RawMessage, min, max int) (int, error) {
	if len(raw) == 0 {
		return 0, errors.New("missing integer")
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, errors.New("expected integer")
		}
	}
	n, err := strconv.Atoi(string(raw))
	if err != nil || n < min || n > max {
		return 0, errors.New("integer out of range")
	}
	return n, nil
}

func stringValue(raw json.RawMessage) (string, error) {
	var value string
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &value) != nil {
		return "", errors.New("expected string")
	}
	return value, nil
}

func arrayValue(raw json.RawMessage) ([]json.RawMessage, error) {
	var values []json.RawMessage
	if len(raw) == 0 || bytes.Equal(raw, []byte("null")) || json.Unmarshal(raw, &values) != nil || values == nil {
		return nil, errors.New("expected array")
	}
	return values, nil
}
