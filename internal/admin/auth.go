package admin

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"time"

	"agentcomputer/internal/audit"
	"agentcomputer/internal/auth"
)

type SessionManager struct {
	secretKey []byte
	maxAge    time.Duration
}

func NewSessionManager(authToken string, maxAge time.Duration) *SessionManager {
	key := sha256.Sum256([]byte(authToken + "\x00" + rand.Text()))
	if maxAge == 0 {
		maxAge = 24 * time.Hour
	}
	return &SessionManager{secretKey: key[:], maxAge: maxAge}
}

func (s *SessionManager) CreateSession() (string, error) {
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}

	ts := make([]byte, 8)
	binary.BigEndian.PutUint64(ts, uint64(time.Now().Unix()))

	payload := append(ts, nonce...)

	mac := hmac.New(sha256.New, s.secretKey)
	mac.Write(payload)
	sig := mac.Sum(nil)

	token := append(payload, sig...)
	return base64.URLEncoding.EncodeToString(token), nil
}

func (s *SessionManager) ValidateSession(cookieValue string) bool {
	token, err := base64.URLEncoding.DecodeString(cookieValue)
	if err != nil || len(token) < 24+32 {
		return false
	}

	payload := token[:24]
	sig := token[24:]

	mac := hmac.New(sha256.New, s.secretKey)
	mac.Write(payload)
	expected := mac.Sum(nil)

	if !hmac.Equal(sig, expected) {
		return false
	}

	ts := binary.BigEndian.Uint64(payload[:8])
	created := time.Unix(int64(ts), 0)
	return time.Since(created) < s.maxAge
}

// APIMiddleware gates /admin/api/*. An unauthenticated request gets 401 with a
// JSON body rather than a redirect to the login page: the console talks to these
// endpoints with fetch, and a 302 leading to an HTML page arrives looking like a
// successful response, leaving no way to distinguish "logged out" from "here is
// your data". The SPA shell is served unauthenticated and routes to the login
// view when it sees this 401.
func (s *SessionManager) APIMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !s.auditSession(r) {
				writeError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (s *SessionManager) desktopLifetime(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// APIMiddleware already validated the cookie; upgraded streams must not outlive it.
		cookie, _ := r.Cookie("session")
		payload, _ := base64.URLEncoding.DecodeString(cookie.Value)
		created := time.Unix(int64(binary.BigEndian.Uint64(payload[:8])), 0)
		ctx, cancel := context.WithDeadline(r.Context(), created.Add(s.maxAge))
		defer cancel()
		next(w, r.WithContext(ctx))
	}
}

func (s *SessionManager) auditSession(r *http.Request) bool {
	cookie, err := r.Cookie("session")
	if err != nil || !s.ValidateSession(cookie.Value) {
		audit.Auth(r.Context(), "admin_session", "failed")
		return false
	}
	audit.Auth(r.Context(), "admin_session", "passed")
	return true
}

func (s *SessionManager) HandleLogin(token string) http.HandlerFunc {
	return s.handleLogin(token, false)
}

// secureCookie is fixed by the startup external origin, never proxy headers.
func (s *SessionManager) handleLogin(token string, secureCookie bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		audit.Auth(r.Context(), "bearer", "not_checked")
		var req struct {
			Token string `json:"token"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<13)).Decode(&req); err != nil {
			audit.Outcome(r.Context(), audit.Failure, "invalid_argument")
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}

		if !auth.VerifyBearerToken(req.Token, token) {
			audit.Auth(r.Context(), "bearer", "failed")
			writeError(w, http.StatusUnauthorized, "invalid token")
			return
		}
		audit.Auth(r.Context(), "bearer", "passed")

		session, err := s.CreateSession()
		if err != nil {
			writeError(w, http.StatusInternalServerError, "failed to create session")
			return
		}

		http.SetCookie(w, &http.Cookie{
			Name:     "session",
			Value:    session,
			Path:     "/admin",
			HttpOnly: true,
			Secure:   secureCookie || r.TLS != nil,
			SameSite: http.SameSiteStrictMode,
			MaxAge:   int(s.maxAge.Seconds()),
		})

		audit.Outcome(r.Context(), audit.Success, "")
		w.WriteHeader(http.StatusNoContent)
	}
}

func HandleLogout(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     "session",
		Value:    "",
		Path:     "/admin",
		HttpOnly: true,
		MaxAge:   -1,
	})
	audit.Outcome(r.Context(), audit.Success, "")
	w.WriteHeader(http.StatusNoContent)
}
