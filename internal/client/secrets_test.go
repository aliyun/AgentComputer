package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"agentcomputer/internal/apitypes"
)

func secretTestInfo() apitypes.SecretInfo {
	return apitypes.SecretInfo{ID: "sec_test", Name: "test-key", Description: "purpose", Version: 1, CreatedAt: "2026-12-01T00:00:00Z", UpdatedAt: "2026-12-01T00:00:00Z", ETag: `"sec_test:1"`}
}

func secretTestClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == capsPath {
			caps := validCaps()
			for _, key := range []string{"secrets", "shell.secrets", "code.secrets"} {
				caps.Features[key] = apitypes.FeatureState{Supported: true, Enabled: true}
			}
			w.Header().Set("Cache-Control", "private, max-age=60")
			writeJSON(t, w, 200, caps)
			return
		}
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := New(Options{BaseURL: srv.URL, Token: "test-token"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSecretsCRUDWire(t *testing.T) {
	const value = "temporary-test-value=雪\n"
	info := secretTestInfo()
	var methods []string
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Error("missing auth")
		}
		switch r.Method {
		case http.MethodPost:
			var body map[string]string
			if json.NewDecoder(r.Body).Decode(&body) != nil || body["value"] != value || body["name"] != info.Name {
				t.Error("create wire changed")
			}
			w.Header().Set("ETag", info.ETag)
			writeJSON(t, w, 201, info)
		case http.MethodPatch:
			if r.Header.Get("If-Match") != info.ETag {
				t.Error("ETag was not sent exactly")
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if !reflect.DeepEqual(body, map[string]string{"description": ""}) {
				t.Error("nil value was not omitted")
			}
			writeJSON(t, w, 200, info)
		case http.MethodDelete:
			if r.Header.Get("If-Match") != info.ETag {
				t.Error("delete ETag mismatch")
			}
			w.WriteHeader(204)
		default:
			if r.URL.Path == "/api/v1/secrets" {
				writeJSON(t, w, 200, map[string]any{"items": []apitypes.SecretInfo{info}})
			} else {
				writeJSON(t, w, 200, info)
			}
		}
	})
	ctx := context.Background()
	created, err := c.CreateSecret(ctx, info.Name, value, "purpose")
	if err != nil || !reflect.DeepEqual(created, &info) {
		t.Fatalf("create failed: %v", err)
	}
	items, err := c.ListSecrets(ctx)
	if err != nil || len(items) != 1 {
		t.Fatalf("list failed: %v", err)
	}
	if _, err := c.GetSecret(ctx, info.Name); err != nil {
		t.Fatal(err)
	}
	if _, err := c.UpdateSecret(ctx, info.Name, nil, strPtr(""), info.ETag); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteSecret(ctx, info.Name, info.ETag); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(methods, []string{"POST", "GET", "GET", "PATCH", "DELETE"}) {
		t.Fatal(methods)
	}
}

func TestSecretsSafeErrors(t *testing.T) {
	for _, status := range []int{400, 401, 404, 409, 412, 413, 500, 503} {
		for _, body := range []string{`{"error":"temporary-test-value","error_type":"secret_version_conflict"}`, "<html>temporary-test-value</html>"} {
			for _, write := range []bool{false, true} {
				t.Run(http.StatusText(status)+body+string(rune('0'+status%10)), func(t *testing.T) {
					calls := 0
					c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
						calls++
						w.WriteHeader(status)
						_, _ = io.WriteString(w, body)
					})
					var err error
					if write {
						_, err = c.CreateSecret(context.Background(), "test-key", "temporary-test-value", "")
					} else {
						_, err = c.GetSecret(context.Background(), "test-key")
					}
					apiErr, ok := AsAPIError(err)
					if !ok || strings.Contains(err.Error(), "temporary-test-value") || apiErr.Body != "" || apiErr.OutcomeUnknown != (write && status >= 500) {
						t.Fatalf("unsafe error: %v", err)
					}
					if calls != 1 {
						t.Fatal("management request replayed")
					}
				})
			}
		}
	}
}

func TestSecretErrorClassificationRemainsWhitelisted(t *testing.T) {
	for _, tc := range []struct {
		errType string
		want    string
	}{
		{"secret_not_found", "secret_not_found"},
		{"secrets_unavailable", "secrets_unavailable"},
		{"temporary-test-value", ""},
	} {
		t.Run(tc.errType, func(t *testing.T) {
			c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				writeJSON(t, w, http.StatusServiceUnavailable, map[string]any{
					"error":      "temporary-test-value",
					"error_type": tc.errType,
					"data":       map[string]string{"error_type": "secret_not_found", "path": "temporary-test-value"},
				})
			})
			_, err := c.GetSecret(context.Background(), "test-key")
			apiErr, ok := AsAPIError(err)
			if !ok {
				t.Fatalf("expected APIError, got %T: %v", err, err)
			}
			if string(apiErr.Type) != tc.want || apiErr.Body != "" || apiErr.Path != "" || strings.Contains(err.Error(), "temporary-test-value") {
				t.Fatalf("unsafe management error classification: %+v", apiErr)
			}
		})
	}
}

func TestSecretsDoNotFollowRedirects(t *testing.T) {
	leaks := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { leaks++; w.WriteHeader(204) }))
	defer target.Close()
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/temporary-test-value", 307)
	})
	// The supplied redirect policy must not allow management redirects.
	c.http.CheckRedirect = func(*http.Request, []*http.Request) error { return nil }
	_, err := c.CreateSecret(context.Background(), "test-key", "temporary-test-value", "")
	if err == nil || leaks != 0 || strings.Contains(err.Error(), "temporary-test-value") {
		t.Fatalf("redirect leak: %v", err)
	}
}

func TestSecretsValidationBeforeNetwork(t *testing.T) {
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) { t.Fatal("bad arguments reached network") })
	ctx := context.Background()
	for _, value := range []string{"", strings.Repeat("x", 8193), "a\x00b", string([]byte{0xff})} {
		if _, err := c.CreateSecret(ctx, "test-key", value, ""); err == nil {
			t.Fatal("invalid value accepted")
		}
	}
	for _, name := range []string{"UPPER", "", "../key", "test key", strings.Repeat("a", 129)} {
		if _, err := c.GetSecret(ctx, name); err == nil {
			t.Fatal("invalid name accepted")
		}
	}
	if _, err := c.UpdateSecret(ctx, "test-key", nil, nil, ""); err == nil {
		t.Fatal("empty patch accepted")
	}
	for _, tag := range []string{"*", `W/"old"`, `"one", "two"`, "\"a\r\nb\""} {
		if err := c.DeleteSecret(ctx, "test-key", tag); err == nil {
			t.Fatal("invalid ETag accepted")
		}
	}
}

func TestSecretCapabilityNeverAssumed(t *testing.T) {
	for _, code := range []bool{false, true} {
		f := newFakeCapsServer(t)
		c, _ := newCapsClient(t, f, Options{AssumeExecOptions: true})
		var err error
		if code {
			_, err = c.Code(context.Background(), apitypes.CodeRequest{Code: "print(1)", Language: "python", Secrets: map[string]string{"KEY": "test-key"}})
		} else {
			_, err = c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Secrets: map[string]string{"KEY": "test-key"}})
		}
		var capErr *CapabilityError
		if !errors.As(err, &capErr) || capErr.Reason != CapabilityUnknown || len(f.execBodies) != 0 {
			t.Fatalf("secrets were assumed: %v", err)
		}
	}
}

type secretRoundTripFunc func(*http.Request) (*http.Response, error)

func (f secretRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestSecretTransportIdentityAndSafety(t *testing.T) {
	for _, write := range []bool{false, true} {
		c := secretTestClient(t, func(http.ResponseWriter, *http.Request) { t.Error("unexpected request") })
		if err := c.CheckSecrets(context.Background()); err != nil {
			t.Fatal(err)
		}
		calls := 0
		c.http.Transport = secretRoundTripFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return nil, fmt.Errorf("temporary-test-value: %w", context.DeadlineExceeded)
		})
		var err error
		if write {
			_, err = c.CreateSecret(context.Background(), "test-key", "temporary-test-value", "")
		} else {
			_, err = c.GetSecret(context.Background(), "test-key")
		}
		var transportErr *SecretTransportError
		if !errors.As(err, &transportErr) || !errors.Is(err, context.DeadlineExceeded) || transportErr.OutcomeUnknown != write || calls != 1 {
			t.Fatalf("transport semantics changed: %v", err)
		}
		if strings.Contains(err.Error(), "temporary-test-value") {
			t.Fatal("transport error exposed untrusted text")
		}
	}
}

func TestSecretDiscoveryErrorsAreSafe(t *testing.T) {
	for _, status := range []int{401, 404, 503} {
		calls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"error":"temporary-test-value"}`)
		}))
		c, err := New(Options{BaseURL: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		_, err = c.CreateSecret(context.Background(), "test-key", "temporary-test-value", "")
		srv.Close()
		if err == nil || calls != 1 || strings.Contains(err.Error(), "temporary-test-value") {
			t.Fatalf("unsafe discovery failure: %v", err)
		}
		if apiErr, ok := AsAPIError(err); !ok || apiErr.OutcomeUnknown {
			t.Fatal("read-only discovery marked a write outcome unknown")
		}
	}
}

func TestListSecretsMaximumEscapedMetadata(t *testing.T) {
	items := make([]apitypes.SecretInfo, 1000)
	description := strings.Repeat("\x01", 1024)
	for i := range items {
		info := secretTestInfo()
		info.ID = fmt.Sprintf("sec_test_%04d", i)
		info.Name = fmt.Sprintf("s%04d%s", i, strings.Repeat("a", 123))
		info.Description = description
		info.ETag = fmt.Sprintf(`"%s:1"`, info.ID)
		if !validSecretMetadata(info) {
			t.Fatalf("invalid test metadata at index %d", i)
		}
		items[i] = info
	}
	body, err := json.Marshal(map[string]any{"items": items})
	if err != nil {
		t.Fatal(err)
	}
	if len(body) <= 4<<20 || len(body) >= 8<<20 {
		t.Fatalf("expected JSON between 4 and 8 MiB, got %d bytes", len(body))
	}
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/secrets" {
			t.Errorf("unexpected list request: %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		if _, err := w.Write(body); err != nil {
			t.Errorf("write list response: %v", err)
		}
	})
	got, err := c.ListSecrets(context.Background())
	if err != nil {
		t.Fatalf("list maximum escaped metadata: %v", err)
	}
	if len(got) != len(items) {
		t.Fatalf("got %d metadata entries, want %d", len(got), len(items))
	}
	for i := range items {
		if !reflect.DeepEqual(got[i], items[i]) {
			t.Fatalf("metadata at index %d was not returned intact", i)
		}
	}
}

func TestListSecretsRejectsTooManyMetadata(t *testing.T) {
	items := make([]apitypes.SecretInfo, 1001)
	for i := range items {
		items[i] = secretTestInfo()
		items[i].Name = fmt.Sprintf("secret-%04d", i)
	}
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, http.StatusOK, map[string]any{"items": items})
	})
	got, err := c.ListSecrets(context.Background())
	if err == nil || err.Error() != "invalid secret metadata list response" || got != nil {
		t.Fatalf("expected 1001 entries to be rejected, got %d entries and error %v", len(got), err)
	}
}

func TestListSecretsResponseReadLimit(t *testing.T) {
	// Valid JSON beyond the finite read limit must not be accepted.
	body := strings.Repeat(" ", 8<<20) + `{"items":[]}`
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	})
	got, err := c.ListSecrets(context.Background())
	var transportErr *SecretTransportError
	if !errors.As(err, &transportErr) || transportErr.Op != "GET /secrets" || transportErr.OutcomeUnknown || got != nil {
		t.Fatalf("expected read limit rejection, got %d entries and error %v", len(got), err)
	}
}

func TestSecretMetadataListValidation(t *testing.T) {
	info := secretTestInfo()
	info.Name = "temporary-test-value\x1b[31m"
	c := secretTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		writeJSON(t, w, 200, map[string]any{"items": []apitypes.SecretInfo{info}})
	})
	_, err := c.ListSecrets(context.Background())
	if err == nil || strings.Contains(err.Error(), "temporary-test-value") {
		t.Fatal("invalid list metadata was accepted or exposed")
	}
}

func TestSecretsControlledDowngradeAtStableEndpoint(t *testing.T) {
	for _, code := range []bool{false, true} {
		for _, assume := range []bool{false, true} {
			t.Run(fmt.Sprintf("code=%t/assume=%t", code, assume), func(t *testing.T) {
				f := newFakeCapsServer(t)
				for _, key := range []string{"secrets", "shell.secrets", "code.secrets"} {
					f.setFeature(key, apitypes.FeatureState{Supported: true, Enabled: true})
				}
				srv := httptest.NewServer(f)
				defer srv.Close()
				opts := Options{BaseURL: srv.URL, AssumeExecOptions: assume}
				c, err := New(opts)
				if err != nil {
					t.Fatal(err)
				}
				run := func(c *Client, refs map[string]string) error {
					if code {
						_, err := c.Code(context.Background(), apitypes.CodeRequest{Code: "print(1)", Language: "python", Secrets: refs})
						return err
					}
					_, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Secrets: refs})
					return err
				}
				refs := map[string]string{"KEY": "test-key"}
				if err := run(c, refs); err != nil {
					t.Fatal(err)
				}
				f.mu.Lock()
				f.caps = validCaps()
				f.caps.Features["future.optional"] = apitypes.FeatureState{Supported: true, Enabled: true}
				f.mu.Unlock()
				// Calls have drained; recreating the client discards its pre-deployment cache.
				c, err = New(opts)
				if err != nil {
					t.Fatal(err)
				}
				var capErr *CapabilityError
				if err := run(c, refs); !errors.As(err, &capErr) || capErr.Reason != CapabilityUnknown {
					t.Fatalf("downgraded service did not fail closed: %v", err)
				}
				path := shellPath
				if code {
					path = codePath
				}
				if f.count(capsPath) != 2 || f.count(path) != 1 {
					t.Fatal("downgrade reused a stale cache or executed a reference")
				}
				if err := run(c, nil); err != nil || f.count(path) != 2 {
					t.Fatalf("legacy call changed: %v", err)
				}
			})
		}
	}
}

func TestSecretReferencesPreserved(t *testing.T) {
	f := newFakeCapsServer(t)
	f.setFeature("shell.secrets", apitypes.FeatureState{Supported: true, Enabled: true})
	c, _ := newCapsClient(t, f, Options{AssumeExecOptions: true})
	refs := map[string]string{"KEY": "test-key", "ALIAS": "test-key"}
	if _, err := c.Shell(context.Background(), apitypes.ShellRequest{Command: "true", Secrets: refs}); err != nil {
		t.Fatal(err)
	}
	body := f.lastExecBody()
	if !reflect.DeepEqual(body["secrets"], map[string]any{"KEY": "test-key", "ALIAS": "test-key"}) {
		t.Fatal("reference wire changed")
	}
}
