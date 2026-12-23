package secrets

import "errors"

// Error contains only a stable public classification. Error() and SafeError do
// not echo arbitrary Message contents, SQL errors, paths or wrapped causes.
type Error struct {
	Status  int
	Type    string
	Message string
}

func details(kind string) (int, string, string) {
	switch kind {
	case "invalid_argument":
		return 400, kind, "invalid secret argument"
	case "secret_not_found":
		return 404, kind, "referenced secret was not found"
	case "secret_already_exists":
		return 409, kind, "secret already exists"
	case "secret_limit_exceeded":
		return 409, kind, "secret record limit exceeded"
	case "secret_version_conflict":
		return 412, kind, "secret version conflict"
	case "secrets_unavailable":
		return 503, kind, "secrets unavailable; offline maintenance may be required"
	default:
		return 500, "internal_error", "internal error"
	}
}
func (e *Error) Error() string {
	if e == nil {
		return "internal error"
	}
	_, _, message := details(e.Type)
	return message
}
func problem(kind string) *Error {
	status, kind, message := details(kind)
	return &Error{Status: status, Type: kind, Message: message}
}
func unavailable() *Error { return problem("secrets_unavailable") }
func invalid() *Error     { return problem("invalid_argument") }
func SafeError(err error) (status int, errorType, message string) {
	var e *Error
	if errors.As(err, &e) && e != nil {
		return details(e.Type)
	}
	return 500, "internal_error", "internal error"
}
func safeStorage(err error) error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return unavailable()
}
