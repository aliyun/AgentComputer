package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"agentcomputer/internal/apitypes"
	"agentcomputer/internal/audit"
	"agentcomputer/internal/secrets"

	"github.com/go-chi/chi/v5"
)

type secretManager interface {
	Create(context.Context, string, string, string) (apitypes.SecretInfo, error)
	List(context.Context) ([]apitypes.SecretInfo, error)
	Get(context.Context, string) (apitypes.SecretInfo, error)
	Update(context.Context, string, *string, *string, string) (apitypes.SecretInfo, error)
	Delete(context.Context, string, string) error
	IsReady() bool
}

// SecretsNoStore must wrap authentication, including rejected methods/routes.
func SecretsNoStore(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/v1"), "/admin/api")
		if path == "/secrets" || strings.HasPrefix(path, "/secrets/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// MountSecretsRoutes reuses the same service behind the caller's auth boundary.
func MountSecretsRoutes(r chi.Router, service *secrets.Service, prefixes ...string) {
	prefix := ""
	if len(prefixes) > 0 {
		prefix = prefixes[0]
	}
	var manager secretManager
	if service != nil {
		manager = service
	}
	for _, route := range []struct{ method, path string }{
		{"POST", "/secrets"}, {"GET", "/secrets"}, {"GET", "/secrets/{name}"},
		{"PATCH", "/secrets/{name}"}, {"DELETE", "/secrets/{name}"},
	} {
		r.MethodFunc(route.method, prefix+route.path, makeSecretsHandler(manager))
	}
}

func secretError(w http.ResponseWriter, r *http.Request, status int, kind, message string) {
	audit.Outcome(r.Context(), audit.Failure, kind)
	if status == http.StatusForbidden {
		audit.Outcome(r.Context(), audit.Denied, kind)
	}
	writeJSON(w, status, struct {
		Error string `json:"error"`
		Type  string `json:"error_type"`
	}{message, kind})
}

// WriteSecretsError never serializes an arbitrary internal error chain.
func WriteSecretsError(w http.ResponseWriter, r *http.Request, err error) {
	var safe *secrets.Error
	if errors.As(err, &safe) && safe != nil && safe.Type == "forbidden" {
		secretError(w, r, 403, "forbidden", "same-origin request required")
		return
	}
	status, kind, message := secrets.SafeError(err)
	secretError(w, r, status, kind, message)
}

func strictSecretBody(w http.ResponseWriter, r *http.Request, create bool) (map[string]string, bool) {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		secretError(w, r, 400, "invalid_argument", "expected application/json")
		return nil, false
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		secretError(w, r, 413, "request_too_large", "request body is too large")
		return nil, false
	}
	bad := func() (map[string]string, bool) {
		secretError(w, r, 400, "invalid_argument", "invalid secrets request body")
		return nil, false
	}
	if err != nil || !utf8.Valid(raw) {
		return bad()
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil || t != json.Delim('{') {
		return bad()
	}
	fields := make(map[string]string)
	for d.More() {
		t, err = d.Token()
		key, ok := t.(string)
		if err != nil || !ok || (key != "value" && key != "description" && !(create && key == "name")) {
			return bad()
		}
		if _, exists := fields[key]; exists {
			return bad()
		}
		var value json.RawMessage
		if d.Decode(&value) != nil || len(value) == 0 || value[0] != '"' {
			return bad()
		}
		var text string
		if json.Unmarshal(value, &text) != nil || !validSecretStringEscapes(value) {
			return bad()
		}
		fields[key] = text
	}
	if t, err = d.Token(); err != nil || t != json.Delim('}') {
		return bad()
	}
	if _, err = d.Token(); err != io.EOF {
		return bad()
	}
	if create {
		if _, ok := fields["name"]; !ok {
			return bad()
		}
		if _, ok := fields["value"]; !ok {
			return bad()
		}
	} else if len(fields) == 0 {
		return bad()
	}
	return fields, true
}

// encoding/json silently replaces unpaired surrogates in otherwise valid strings.
func validSecretStringEscapes(raw []byte) bool {
	for i := 1; i < len(raw)-1; i++ {
		if raw[i] != '\\' {
			continue
		}
		i++
		if raw[i] != 'u' {
			continue
		}
		code, _ := strconv.ParseUint(string(raw[i+1:i+5]), 16, 16)
		i += 4
		if code >= 0xdc00 && code <= 0xdfff {
			return false
		}
		if code < 0xd800 || code > 0xdbff {
			continue
		}
		if i+6 >= len(raw)-1 || raw[i+1] != '\\' || raw[i+2] != 'u' {
			return false
		}
		low, _ := strconv.ParseUint(string(raw[i+3:i+7]), 16, 16)
		if low < 0xdc00 || low > 0xdfff {
			return false
		}
		i += 6
	}
	return true
}

func exactIfMatch(r *http.Request) (string, bool) {
	values, present := r.Header["If-Match"]
	if !present {
		return "", true
	}
	if len(values) != 1 {
		return "", false
	}
	value := values[0]
	if len(value) < 2 || len(value) > 256 || value[0] != '"' || value[len(value)-1] != '"' {
		return "", false
	}
	for _, c := range []byte(value[1 : len(value)-1]) {
		if c < 0x21 || c > 0x7e || c == '"' || c == '\\' || c == ',' {
			return "", false
		}
	}
	return value, true
}

func makeSecretsHandler(service secretManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		// A nil *Service stored in an interface must not be dereferenced.
		if service == nil || !service.IsReady() {
			secretError(w, r, 503, "secrets_unavailable", "secrets are unavailable")
			return
		}
		name := chi.URLParam(r, "name")
		var info apitypes.SecretInfo
		var err error
		status := 200
		switch r.Method {
		case http.MethodPost:
			body, ok := strictSecretBody(w, r, true)
			if !ok {
				return
			}
			info, err = service.Create(r.Context(), body["name"], body["value"], body["description"])
			status = 201
		case http.MethodGet:
			if name == "" {
				items, err := service.List(r.Context())
				if err != nil {
					WriteSecretsError(w, r, err)
					return
				}
				if items == nil {
					items = []apitypes.SecretInfo{}
				}
				audit.Update(r.Context(), func(e *audit.Event) { e.Details["count"] = len(items) })
				audit.Outcome(r.Context(), audit.Success, "")
				writeJSON(w, 200, struct {
					Items []apitypes.SecretInfo `json:"items"`
				}{items})
				return
			}
			info, err = service.Get(r.Context(), name)
		case http.MethodPatch, http.MethodDelete:
			match, ok := exactIfMatch(r)
			if !ok {
				secretError(w, r, 400, "invalid_argument", "If-Match must be one exact ETag")
				return
			}
			if r.Method == http.MethodDelete {
				err = service.Delete(r.Context(), name, match)
				if err != nil {
					WriteSecretsError(w, r, err)
					return
				}
				audit.Outcome(r.Context(), audit.Success, "")
				w.WriteHeader(204)
				return
			}
			body, ok := strictSecretBody(w, r, false)
			if !ok {
				return
			}
			var value, description *string
			if text, exists := body["value"]; exists {
				value = &text
			}
			if text, exists := body["description"]; exists {
				description = &text
			}
			info, err = service.Update(r.Context(), name, value, description, match)
		}
		if err != nil {
			WriteSecretsError(w, r, err)
			return
		}
		audit.Secret(r.Context(), info.ID, info.Version)
		audit.Outcome(r.Context(), audit.Success, "")
		w.Header().Set("ETag", info.ETag)
		writeJSON(w, status, info)
	}
}
