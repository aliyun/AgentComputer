package isolationerr

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestConstructorsCarryCodeAndSubCode(t *testing.T) {
	assert.Equal(t, "IsolationError", Code)
	cases := []struct {
		name    string
		err     *Error
		subCode string
	}{
		{"unavailable", NewUnavailable("no bwrap"), "IsolationUnavailable"},
		{"setup failed", NewSetupFailed("bad path"), "IsolationSetupFailed"},
		{"seccomp failed", NewSeccompFailed("no filter"), "IsolationSeccompFailed"},
		{"seccomp violation", NewSeccompViolation("killed"), "IsolationSeccompViolation"},
		{"timeout", NewTimeout("too slow"), "IsolationTimeout"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, Code, tc.err.Code)
			assert.Equal(t, tc.subCode, tc.err.SubCode)
			assert.NotEmpty(t, tc.err.Message)
		})
	}
}

func TestErrorStringIsCodeQualified(t *testing.T) {
	err := NewSetupFailed("path /tmp is reserved")
	assert.Equal(t, "IsolationError.IsolationSetupFailed: path /tmp is reserved", err.Error())
}

func TestMultipleMessagePartsAreJoined(t *testing.T) {
	err := NewTimeout("script exceeded 5s", "process tree killed")
	assert.Equal(t, "script exceeded 5s. process tree killed", err.Message)
}

func TestNoMessageProducesAnEmptyMessage(t *testing.T) {
	err := NewUnavailable()
	assert.Empty(t, err.Message)
	assert.Equal(t, "IsolationError.IsolationUnavailable: ", err.Error())
}
