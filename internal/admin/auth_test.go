package admin

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSessionCreateAndValidate(t *testing.T) {
	sm := NewSessionManager("secret", time.Hour)
	token, err := sm.CreateSession()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !sm.ValidateSession(token) {
		t.Error("expected valid session")
	}
}

func TestSessionRejectsPreviousManager(t *testing.T) {
	previous := NewSessionManager("unchanged-instance-token", time.Hour)
	previousCookie, err := previous.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	current := NewSessionManager("unchanged-instance-token", time.Hour)
	if !previous.ValidateSession(previousCookie) {
		t.Fatal("original manager rejected its own valid session")
	}
	if current.ValidateSession(previousCookie) {
		t.Fatal("replacement manager accepted a session from the previous boot")
	}
	currentCookie, err := current.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	if !current.ValidateSession(currentCookie) || previous.ValidateSession(currentCookie) {
		t.Fatal("new session did not remain confined to its issuing manager")
	}
}

func TestNewSessionManager_DefaultMaxAge(t *testing.T) {
	sm := NewSessionManager("secret", 0)
	if sm.maxAge != 24*time.Hour {
		t.Errorf("expected default 24h maxAge, got %v", sm.maxAge)
	}
}

func TestValidateSession_Invalid(t *testing.T) {
	sm := NewSessionManager("secret", time.Hour)

	if sm.ValidateSession("!!!not-base64!!!") {
		t.Error("expected invalid for bad base64")
	}
	if sm.ValidateSession("AAAA") {
		t.Error("expected invalid for too-short token")
	}

	token, err := sm.CreateSession()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.URLEncoding.DecodeString(token)
	if err != nil {
		t.Fatal(err)
	}
	// Flip decoded bytes, not base64 padding bits. Changing a nonce byte keeps
	// the timestamp valid, so only signature verification can reject it.
	for name, index := range map[string]int{"payload": 8, "signature": 24} {
		t.Run(name, func(t *testing.T) {
			changed := append([]byte(nil), raw...)
			changed[index] ^= 1
			tampered := base64.URLEncoding.EncodeToString(changed)
			if tampered == token {
				t.Fatal("test did not change the token")
			}
			if sm.ValidateSession(tampered) {
				t.Fatal("accepted a tampered " + name)
			}
		})
	}

	// different secret -> signature mismatch
	other := NewSessionManager("different", time.Hour)
	if other.ValidateSession(token) {
		t.Error("expected invalid session with different secret")
	}
}

func TestValidateSession_Expired(t *testing.T) {
	sm := NewSessionManager("secret", time.Nanosecond)
	token, _ := sm.CreateSession()
	time.Sleep(2 * time.Millisecond)
	if sm.ValidateSession(token) {
		t.Error("expected expired session to be invalid")
	}
}

func TestAPIMiddleware(t *testing.T) {
	sm := NewSessionManager("secret", time.Hour)
	nextCalled := false
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		nextCalled = true
		w.WriteHeader(http.StatusOK)
	})
	h := sm.APIMiddleware()(next)

	// A rejected request must be a 401 with a JSON body, not a redirect: fetch
	// follows a 302 and reports the resulting HTML page as a success.
	assertRejected := func(t *testing.T, rec *httptest.ResponseRecorder) {
		t.Helper()
		if nextCalled {
			t.Error("expected the wrapped handler not to run")
		}
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("expected 401, got %d", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Errorf("expected a JSON error body, got Content-Type %q", ct)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not JSON: %v", err)
		}
		if body["error"] == "" {
			t.Error("expected an error message in the body")
		}
	}

	nextCalled = false
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil))
	assertRejected(t, rec)

	nextCalled = false
	req := httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: "bad"})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	assertRejected(t, rec)

	nextCalled = false
	token, _ := sm.CreateSession()
	req = httptest.NewRequest(http.MethodGet, "/admin/api/overview", nil)
	req.AddCookie(&http.Cookie{Name: "session", Value: token})
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if !nextCalled || rec.Code != http.StatusOK {
		t.Errorf("expected next with valid cookie, got %d called=%v", rec.Code, nextCalled)
	}
}

func TestHandleLogin(t *testing.T) {
	sm := NewSessionManager("secret", time.Hour)
	handler := sm.HandleLogin("secret")

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/admin/api/login", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler(rec, req)
		return rec
	}
	assertJSONError := func(t *testing.T, rec *httptest.ResponseRecorder, want int) {
		t.Helper()
		if rec.Code != want {
			t.Errorf("expected %d, got %d", want, rec.Code)
		}
		var body map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("body is not JSON: %v", err)
		}
		if body["error"] == "" {
			t.Error("expected an error message in the body")
		}
		for _, c := range rec.Result().Cookies() {
			if c.Name == "session" && c.Value != "" {
				t.Error("expected no session cookie on a failed login")
			}
		}
	}

	assertJSONError(t, post(`{"token":"wrong"}`), http.StatusUnauthorized)
	assertJSONError(t, post(`not json`), http.StatusBadRequest)

	rec := post(`{"token":"secret"}`)
	if rec.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d", rec.Code)
	}
	var session *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == "session" {
			session = c
		}
	}
	if session == nil || session.Value == "" {
		t.Fatal("expected session cookie set")
	}
	if !sm.ValidateSession(session.Value) {
		t.Error("expected the issued cookie to validate")
	}
	if !session.HttpOnly {
		t.Error("expected the session cookie to be HttpOnly")
	}
}

func TestHandleLogout(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "/admin/api/logout", nil)
	rec := httptest.NewRecorder()
	HandleLogout(rec, req)
	if rec.Code != http.StatusNoContent {
		t.Errorf("expected 204, got %d", rec.Code)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == "session" && c.MaxAge >= 0 {
			t.Error("expected session cookie cleared (MaxAge < 0)")
		}
	}
}
