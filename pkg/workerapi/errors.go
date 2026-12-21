package workerapi

import (
	"errors"
	"fmt"
	"net/http"
)

// Reason classifies a Workerlet error. ApiServer decides on retries by Reason
// only, never by HTTP status, so a proxy answering with the same status code
// cannot be mistaken for a Workerlet decision.
type Reason string

const (
	ReasonInsufficientCapacity Reason = "InsufficientCapacity"
	ReasonNotFound             Reason = "NotFound"
	ReasonAlreadyExists        Reason = "AlreadyExists"
	ReasonInvalidArgument      Reason = "InvalidArgument"
	ReasonInternal             Reason = "Internal"
)

// Error is the JSON error body of every Workerlet API.
type Error struct {
	Reason  Reason `json:"reason"`
	Message string `json:"message"`
	// Exit is set on NotFound for a sandbox that exited on its own a short
	// while ago (ExitExited, ExitOOMKilled); empty for one that never existed
	// or was deleted.
	Exit string `json:"exit,omitempty"`
}

// Exit values: how a sandbox that exited on its own ended.
const (
	ExitExited    = "exited"     // its main process (or the sandbox) ended
	ExitOOMKilled = "oom_killed" // its cgroup hit the memory limit and the kernel killed it
)

// ExitOf returns the Exit of a Workerlet error ("" if none).
func ExitOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Exit
	}
	return ""
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s", e.Reason, e.Message) }

func Errorf(reason Reason, format string, args ...any) *Error {
	return &Error{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// HTTPStatus maps a reason to the HTTP status Workerlet answers with.
func (r Reason) HTTPStatus() int {
	switch r {
	case ReasonInsufficientCapacity:
		return http.StatusServiceUnavailable
	case ReasonNotFound:
		return http.StatusNotFound
	case ReasonAlreadyExists:
		return http.StatusConflict
	case ReasonInvalidArgument:
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// IsReason reports whether err is a Workerlet *Error with the given reason.
func IsReason(err error, reason Reason) bool {
	var e *Error
	return errors.As(err, &e) && e.Reason == reason
}
