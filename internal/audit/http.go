package audit

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/felixge/httpsnoop"
)

type requestKey struct{}

type RequestInfo struct {
	ID      string
	PeerIP  string
	Started time.Time
}

func Request(ctx context.Context) RequestInfo {
	info, _ := ctx.Value(requestKey{}).(RequestInfo)
	return info
}

func RequestContext(ctx context.Context, r *http.Request) context.Context {
	if Request(ctx).ID != "" {
		return ctx
	}
	peer := r.RemoteAddr
	if host, _, err := net.SplitHostPort(peer); err == nil {
		peer = host
	}
	return context.WithValue(ctx, requestKey{}, RequestInfo{ID: newID(), PeerIP: peer, Started: time.Now()})
}

func HTTPContextMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := RequestContext(r.Context(), r)
		w.Header().Set("X-Request-ID", Request(ctx).ID)
		r = r.WithContext(ctx)
		next.ServeHTTP(w, r)
	})
}

type HTTPPolicy struct {
	Action       string
	Route        string
	Skip         bool
	FailuresOnly bool
}

func HTTP(recorder *Recorder, source string, resolve func(*http.Request) HTTPPolicy) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return HTTPContextMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			policy := resolve(r)
			if policy.Skip {
				next.ServeHTTP(w, r)
				return
			}
			ctx, span := Begin(r.Context(), recorder, source, policy.Action)
			r = r.WithContext(ctx)
			Update(ctx, func(e *Event) {
				e.HTTPMethod, e.HTTPRoute = r.Method, policy.Route
			})
			status := 0
			writeFailed := false
			committed := func(code int) {
				if status == 0 && (code >= 200 || code == http.StatusSwitchingProtocols) {
					status = code
				}
			}
			wrapped := httpsnoop.Wrap(w, httpsnoop.Hooks{
				WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
					return func(code int) { committed(code); next(code) }
				},
				Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
					return func(p []byte) (int, error) {
						committed(http.StatusOK)
						n, err := next(p)
						writeFailed = writeFailed || err != nil || n != len(p)
						return n, err
					}
				},
				ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
					return func(src io.Reader) (int64, error) {
						committed(http.StatusOK)
						n, err := next(src)
						writeFailed = writeFailed || err != nil
						return n, err
					}
				},
				Flush: func(next httpsnoop.FlushFunc) httpsnoop.FlushFunc {
					return func() { committed(http.StatusOK); next() }
				},
			})
			defer func() {
				panicValue := recover()
				if status == 0 && panicValue == nil {
					status = http.StatusOK
				}
				emit := !policy.FailuresOnly || status >= 400 || panicValue != nil
				sensitive := false
				Update(ctx, func(e *Event) {
					e.HTTPStatus = status
					sensitive = strings.HasPrefix(e.Action, "secret.") || e.Details["secret_sensitive"] == true
					if panicValue != nil {
						e.Outcome, e.ErrorType = Failure, "panic"
					} else if writeFailed && (e.Outcome == Success || e.Outcome == Unknown || e.Outcome == Accepted) {
						e.Outcome, e.ErrorType = Failure, "transfer_failed"
					} else if status >= 400 && (e.Outcome == Unknown || e.Outcome == Success || e.Outcome == Accepted) {
						e.Outcome, e.ErrorType = httpFailure(status)
					}
					emit = emit || e.Outcome == Failure || e.Outcome == Denied || e.Outcome == Partial
				})
				if emit {
					_ = span.Finish()
				}
				if panicValue != nil {
					if sensitive {
						panic("secret-sensitive request failed")
					}
					panic(panicValue)
				}
			}()
			next.ServeHTTP(wrapped, r)
		}))
	}
}

func httpFailure(status int) (string, string) {
	switch status {
	case http.StatusUnauthorized:
		return Denied, "unauthenticated"
	case http.StatusForbidden:
		return Denied, "access_denied"
	case http.StatusBadRequest:
		return Failure, "invalid_argument"
	case http.StatusNotFound:
		return Failure, "not_found"
	case http.StatusMethodNotAllowed:
		return Failure, "method_not_allowed"
	case http.StatusRequestEntityTooLarge:
		return Failure, "too_large"
	case http.StatusConflict:
		return Failure, "conflict"
	case http.StatusServiceUnavailable, http.StatusNotImplemented:
		return Failure, "unavailable"
	default:
		return Failure, "http_error"
	}
}
