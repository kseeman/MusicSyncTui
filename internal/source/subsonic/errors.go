package subsonic

import (
	"errors"
	"fmt"
)

// ErrorCode is a Subsonic API error code as returned in the error.code field
// of a failed subsonic-response. The standard codes are defined by the
// Subsonic API specification and implemented by Navidrome.
type ErrorCode int

// Standard Subsonic API error codes.
const (
	// CodeGeneric is a generic error (code 0).
	CodeGeneric ErrorCode = 0
	// CodeMissingParameter indicates a required parameter is missing (10).
	CodeMissingParameter ErrorCode = 10
	// CodeClientTooOld indicates the client must upgrade (20).
	CodeClientTooOld ErrorCode = 20
	// CodeServerTooOld indicates the server must upgrade (30).
	CodeServerTooOld ErrorCode = 30
	// CodeWrongCredentials indicates a bad username or password (40).
	CodeWrongCredentials ErrorCode = 40
	// CodeTokenAuthNotSupported indicates token auth is disabled for the
	// user, e.g. an LDAP-backed account (41).
	CodeTokenAuthNotSupported ErrorCode = 41
	// CodeNotAuthorized indicates the user is not authorized for the
	// operation (50).
	CodeNotAuthorized ErrorCode = 50
	// CodeTrialExpired indicates the server trial period is over (60).
	CodeTrialExpired ErrorCode = 60
	// CodeNotFound indicates the requested data was not found (70).
	CodeNotFound ErrorCode = 70
)

// Error is a typed Subsonic API error: a request reached the server but it
// answered with status "failed" and an error code/message.
type Error struct {
	Code    ErrorCode
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("subsonic: server error %d: %s", int(e.Code), e.Message)
}

// Is lets callers match any *Error with errors.Is(err, &subsonic.Error{}) and
// match a specific code with errors.Is(err, &subsonic.Error{Code: ...}). A
// zero target Code (CodeGeneric) matches any code so the sentinel form works.
func (e *Error) Is(target error) bool {
	t, ok := target.(*Error)
	if !ok {
		return false
	}
	if t.Code == CodeGeneric {
		return true
	}
	return t.Code == e.Code
}

// ErrSubsonic is a sentinel matching any server-side Subsonic error via
// errors.Is, regardless of the specific code.
var ErrSubsonic = &Error{Code: CodeGeneric}

// errIs reports whether err is a *Error with the given code.
func errIs(err error, code ErrorCode) bool {
	var se *Error
	return errors.As(err, &se) && se.Code == code
}
