package apitypes

// SecretInfo is write-only Secret metadata. It never contains a value, value
// length, digest, mask, nonce or ciphertext. ETag is opaque, including quotes.
type SecretInfo struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Version     int64  `json:"version"`
	CreatedAt   string `json:"created_at"`
	UpdatedAt   string `json:"updated_at"`
	ETag        string `json:"etag"`
}

type SecretList struct {
	Items []SecretInfo `json:"items"`
}
