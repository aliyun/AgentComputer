package execution

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/aliyun/AgentComputer/confine/network/policy"
)

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var ReservedNames = []string{"PATH", "HOME", "PWD", "TMPDIR", "GOTMPDIR", "GOCACHE", "HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy", "ENV", "BASH_ENV"}
var ReservedPrefixes = []string{"LD_", "DYLD_"}

func ParseHTTP(r *http.Request, kind string) (*Request, *APIError) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" || r.Header.Get("Content-Encoding") != "" {
		return nil, reject(415, "unsupported_media_type", "")
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, BodyLimit+1))
	if len(data) > BodyLimit {
		return nil, reject(413, "request_too_large", "")
	}
	if err != nil {
		return nil, reject(400, "invalid_request", "")
	}
	return Parse(data, kind)
}

func Parse(data []byte, kind string) (*Request, *APIError) {
	bad := func(field string) (*Request, *APIError) { return nil, reject(400, "invalid_request", field) }
	if len(data) > BodyLimit {
		return nil, reject(413, "request_too_large", "")
	}
	if strictJSON(data) != nil {
		return bad("")
	}
	fields := []string{"apiVersion", "spec", "cwd", "env", "executionTimeout"}
	sourceKey := "command"
	if kind == "code" {
		sourceKey = "code"
		fields = append(fields, "language")
	} else if kind != "shell" {
		return bad("")
	}
	fields = append(fields, sourceKey)
	obj, err := object(data, fields...)
	if err != nil {
		return bad("")
	}
	if _, err = integer(obj["apiVersion"], 2, 2); err != nil {
		return bad("apiVersion")
	}
	source, err := text(obj[sourceKey], 1, SourceLimit)
	if err != nil {
		var s string
		if json.Unmarshal(obj[sourceKey], &s) == nil && len(s) > SourceLimit {
			return nil, reject(413, "request_too_large", sourceKey)
		}
		return bad(sourceKey)
	}
	req := &Request{Kind: kind, Source: source, Env: map[string]string{}, Filesystem: map[string][]string{}}
	if kind == "code" {
		req.Language, err = text(obj["language"], 1, 64)
		if err != nil {
			return bad("language")
		}
	}
	if raw, ok := obj["cwd"]; ok {
		req.CWD, err = posixPath(raw)
		if err != nil {
			return bad("cwd")
		}
	}
	if raw, ok := obj["executionTimeout"]; ok {
		max := 600
		if kind == "code" {
			max = 300
		}
		req.Timeout, err = integer(raw, 1, max)
		if err != nil {
			return bad("executionTimeout")
		}
	}
	if raw, ok := obj["env"]; ok {
		var env map[string]json.RawMessage
		if json.Unmarshal(raw, &env) != nil || env == nil || len(env) > 64 {
			return bad("env")
		}
		total := 0
		for name, raw := range env {
			if !envName.MatchString(name) || len(name) > 128 || reservedEnv(name) {
				return bad("env")
			}
			value, e := text(raw, 0, 8192)
			if e != nil {
				return bad("env")
			}
			total += len(name) + len(value) + 2
			req.Env[name] = value
		}
		if total > 32768 {
			return bad("env")
		}
	}
	spec, err := object(obj["spec"], "type", "filesystem", "network")
	if err != nil {
		return bad("spec")
	}
	typ, err := text(spec["type"], 1, 64)
	if err != nil {
		return bad("spec.type")
	}
	if typ != Backend {
		return nil, reject(400, "unsupported_spec_type", "spec.type")
	}
	if raw, ok := spec["filesystem"]; ok {
		fs, e := object(raw, "readOnly", "readWrite", "hidden")
		if e != nil {
			return bad("spec.filesystem")
		}
		for key, raw := range fs {
			var arr []json.RawMessage
			if json.Unmarshal(raw, &arr) != nil || arr == nil || len(arr) > 256 {
				return bad("spec.filesystem." + key)
			}
			paths := make([]string, 0, len(arr))
			for _, raw := range arr {
				p, e := posixPath(raw)
				if e != nil {
					return bad("spec.filesystem." + key)
				}
				paths = append(paths, path.Clean(p))
			}
			req.Filesystem[key] = paths
		}
	}
	if raw, ok := spec["network"]; ok {
		n, e := object(raw, "mode", "policy")
		if e != nil {
			return bad("spec.network")
		}
		mode, e := text(n["mode"], 1, 16)
		if e != nil {
			return bad("spec.network.mode")
		}
		network := &Network{Mode: mode}
		rawPolicy, has := n["policy"]
		switch mode {
		case "share", "unshare":
			if has {
				return bad("spec.network.policy")
			}
		case "restricted":
			if !has || len(rawPolicy) > policy.MaxPolicyBytes {
				return bad("spec.network.policy")
			}
			if _, e := policy.Parse(rawPolicy); e != nil {
				return bad("spec.network.policy")
			}
			p := &Policy{Version: 1, DefaultAction: "deny", Allow: []DomainRule{}, Deny: []DomainRule{}, DenyCIDRs: []string{}}
			if json.Unmarshal(rawPolicy, p) != nil {
				return bad("spec.network.policy")
			}
			for _, rules := range [][]DomainRule{p.Allow, p.Deny} {
				for i := range rules {
					wildcard := strings.HasPrefix(rules[i].Host, "*.")
					host, _ := policy.NormalizeHost(strings.TrimPrefix(rules[i].Host, "*."))
					if wildcard {
						host = "*." + host
					}
					rules[i].Host = host
				}
			}
			network.Policy = p
		default:
			return bad("spec.network.mode")
		}
		req.Network = network
	}
	return req, nil
}
func reservedEnv(name string) bool {
	for _, v := range ReservedNames {
		if v == name {
			return true
		}
	}
	for _, v := range ReservedPrefixes {
		if strings.HasPrefix(name, v) {
			return true
		}
	}
	return false
}
func object(raw []byte, allowed ...string) (map[string]json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return nil, errors.New("expected object")
	}
	for key := range obj {
		found := false
		for _, v := range allowed {
			if key == v {
				found = true
				break
			}
		}
		if !found {
			return nil, errors.New("unknown field")
		}
	}
	return obj, nil
}
func text(raw []byte, min, max int) (string, error) {
	var s string
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &s) != nil || len(s) < min || len(s) > max || !utf8.ValidString(s) || strings.IndexByte(s, 0) >= 0 {
		return "", errors.New("invalid string")
	}
	return s, nil
}
func posixPath(raw []byte) (string, error) {
	s, e := text(raw, 1, 4096)
	if e != nil || !path.IsAbs(s) || strings.Contains(s, `\`) {
		return "", errors.New("invalid path")
	}
	return s, nil
}
func integer(raw []byte, min, max int) (int, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return 0, errors.New("missing integer")
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, errors.New("invalid integer")
		}
	}
	n, e := strconv.Atoi(string(raw))
	if e != nil || n < min || n > max {
		return 0, errors.New("invalid integer")
	}
	return n, nil
}

// Token validation precedes decoding, so duplicate keys and malformed Unicode
// cannot disappear through encoding/json's permissive map/string conversion.
func strictJSON(data []byte) error {
	if !utf8.Valid(data) {
		return errors.New("invalid utf8")
	}
	for i := 0; i < len(data); i++ {
		if data[i] != '\\' {
			continue
		}
		i++
		if i >= len(data) {
			return errors.New("invalid escape")
		}
		if data[i] != 'u' {
			continue
		}
		if i+4 >= len(data) {
			return errors.New("invalid escape")
		}
		n, e := strconv.ParseUint(string(data[i+1:i+5]), 16, 16)
		if e != nil {
			return e
		}
		i += 4
		if n >= 0xdc00 && n <= 0xdfff {
			return errors.New("unpaired surrogate")
		}
		if n >= 0xd800 && n <= 0xdbff {
			if i+6 >= len(data) || data[i+1] != '\\' || data[i+2] != 'u' {
				return errors.New("unpaired surrogate")
			}
			low, e := strconv.ParseUint(string(data[i+3:i+7]), 16, 16)
			if e != nil || low < 0xdc00 || low > 0xdfff {
				return errors.New("unpaired surrogate")
			}
			i += 6
		}
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := tokens(dec, 0); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("trailing json")
	}
	return nil
}
func tokens(dec *json.Decoder, depth int) error {
	if depth > 32 {
		return errors.New("nesting exceeded")
	}
	token, e := dec.Token()
	if e != nil {
		return e
	}
	delim, ok := token.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			key, e := dec.Token()
			s, ok := key.(string)
			if e != nil || !ok || seen[s] {
				return errors.New("duplicate key")
			}
			seen[s] = true
			if e = tokens(dec, depth+1); e != nil {
				return e
			}
		}
	case '[':
		for dec.More() {
			if e = tokens(dec, depth+1); e != nil {
				return e
			}
		}
	default:
		return errors.New("invalid delimiter")
	}
	end, e := dec.Token()
	if e != nil || (delim == '{' && end != json.Delim('}')) || (delim == '[' && end != json.Delim(']')) {
		return errors.New("invalid delimiter")
	}
	return nil
}
