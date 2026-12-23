package fstypes

// ErrorType classifies a failure independently of the transport that reports
// it. The MCP adapter renders it as text, the REST adapter maps it to an HTTP
// status, and the agc client branches on it; none needs to inspect the wrapped
// error.
type ErrorType string

const (
	TypeDenied     ErrorType = "permission_denied"
	TypeNotFound   ErrorType = "not_found"
	TypeInvalidArg ErrorType = "invalid_argument"
	TypeNotDir     ErrorType = "not_a_directory"
	TypeIsDir      ErrorType = "is_a_directory"
	TypeExists     ErrorType = "already_exists"
	TypeTooLarge   ErrorType = "too_large"
	TypeDecode     ErrorType = "decode_error"
	TypeIO         ErrorType = "io_error"
)
