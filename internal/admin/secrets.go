package admin

import (
	"net/http"
	"net/url"
	"strings"

	"agentcomputer/internal/api"
	"agentcomputer/internal/secrets"
)

// SetSecrets supplies the same startup service used by REST and execution.
func (h *AdminHandler) SetSecrets(service *secrets.Service) { h.secrets = service }

func secretWriteOrigin(adminOrigin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			path := r.URL.Path
			isSecret := path == "/admin/api/secrets" || strings.HasPrefix(path, "/admin/api/secrets/")
			write := r.Method == "POST" || r.Method == "PATCH" || r.Method == "DELETE"
			if isSecret && write && !trustedSecretOrigin(r, adminOrigin) {
				api.WriteSecretsError(w, r, &secrets.Error{Status: 403, Type: "forbidden", Message: "same-origin request required"})
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// Proxy claims never override the startup Origin or the actual listener boundary.
func trustedSecretOrigin(r *http.Request, adminOrigin string) bool {
	origins := r.Header.Values("Origin")
	if len(origins) != 1 {
		return false
	}
	if adminOrigin != "" {
		return origins[0] == adminOrigin
	}
	origin, err := url.Parse(origins[0])
	if err != nil || origin.User != nil || origin.Opaque != "" || origin.RawQuery != "" || origin.ForceQuery || origin.Fragment != "" || origin.Path != "" || origins[0] != origin.Scheme+"://"+origin.Host {
		return false
	}
	protocol := "http"
	if r.TLS != nil {
		protocol = "https"
	}
	return origin.Scheme == protocol && origin.Host == r.Host && origin.Host != ""
}
