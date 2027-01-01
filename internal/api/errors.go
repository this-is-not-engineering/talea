package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/this-is-not-engineering/talea/internal/access"
	"github.com/this-is-not-engineering/talea/internal/db"
	"github.com/this-is-not-engineering/talea/internal/format"
	"github.com/this-is-not-engineering/talea/internal/gitcopy"
	"github.com/this-is-not-engineering/talea/internal/merge"
	"github.com/this-is-not-engineering/talea/internal/store"
)

// apiError is the error object of reading.md, "Registration and errors".
type apiError struct {
	Code         string         `json:"code"`
	Message      string         `json:"message"`
	Retry        bool           `json:"retry"`
	RetryAfterMS int64          `json:"retry_after_ms,omitempty"`
	Details      map[string]any `json:"details,omitempty"`

	status    int
	cause     string // for the log only
	challenge string // WWW-Authenticate in place of the plain one
}

func (e *apiError) Error() string { return e.Code + ": " + e.Message }

// The codes and their statuses.
var statuses = map[string]int{
	"invalid": 400, "denied": 403, "not_found": 404, "conflict": 409, "checks_missing": 409, "behind": 409,
	"too_large": 413, "rate_limited": 429, "unavailable": 503,
}

const (
	unavailableWait = 2 * time.Second
	maxMessage      = 1000 // of a message; a schema error repeats the value that it refuses
)

func invalidError(message string) *apiError {
	return &apiError{Code: "invalid", Message: message, status: http.StatusBadRequest}
}

// unauthorized is "denied" without a valid credential.
func unauthorized(message string) *apiError {
	return &apiError{Code: "denied", Message: message, status: http.StatusUnauthorized}
}

func (e *apiError) wait(d time.Duration) *apiError {
	if d > 0 {
		e.Retry, e.RetryAfterMS = true, max(1, d.Milliseconds())
	}
	return e
}

// limited is a limit on calls, for which waiting helps.
func limited(name string, budgets []access.Budget, wait time.Duration) *apiError {
	most := int64(math.MaxInt64)
	for _, b := range budgets {
		most = min(most, b.Max)
	}
	return (&apiError{Code: "rate_limited", Message: fmt.Sprintf("the limit %s is %d", name, most),
		Details: map[string]any{"limit": name, "max": most}, status: http.StatusTooManyRequests}).wait(wait)
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…"
}

// codes of the errors of the packages below.
var codes = []struct {
	err  error
	code string
}{
	{access.ErrNotFound, "not_found"}, {access.ErrDenied, "denied"}, {access.ErrConflict, "conflict"},
	{access.ErrRateLimited, "rate_limited"}, {format.ErrInvalid, "invalid"}, {format.ErrTooLarge, "too_large"},
	{store.ErrChecksMissing, "checks_missing"}, {merge.ErrBehind, "behind"},
}

func codeOf(err error) string {
	for _, c := range codes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return ""
}

func coded(code, message string, details map[string]any) *apiError {
	return &apiError{Code: code, Message: cut(strings.TrimPrefix(message, code+": "), maxMessage),
		Details: details, status: statuses[code]}
}

// Remote is the answer to an error as it travels between servers: what toError
// lets a caller see. The home of a repository makes it with Describe, and the
// server that got the call returns it as an error.
type Remote struct {
	Code, Message string
	Retry         bool
	RetryAfter    time.Duration
	Details       map[string]any
	Cause         string // for the log of the home; it does not travel
}

func (r *Remote) Error() string { return r.Code + ": " + r.Message }

// Is gives the errors of the packages below that have the code.
func (r *Remote) Is(target error) bool {
	for _, c := range codes {
		if c.err == target {
			return c.code == r.Code
		}
	}
	return false
}

// Describe is toError for an error that another server answers with.
func Describe(err error) Remote {
	e := (&api{}).toError(nil, err)
	return Remote{e.Code, e.Message, e.Retry, time.Duration(e.RetryAfterMS) * time.Millisecond, e.Details, e.cause}
}

// toError is the only way from an error to an answer. An error that it does not
// know says nothing to the caller: its text may hold paths, SQL or addresses.
func (a *api) toError(st *request, err error) *apiError {
	var (
		known   *apiError
		remote  *Remote
		refused *merge.Error
		count   *store.LimitError
		removed *store.RemovedError
		short   *store.NotFullID
		moved   *store.MoveError
		git     *gitcopy.Error
		path    *fs.PathError
		link    *os.LinkError
	)
	internal := errors.Is(err, db.ErrUnavailable) || errors.Is(err, format.ErrDamaged) || errors.Is(err, format.ErrUnknown) ||
		errors.As(err, &git) || errors.As(err, &path) || errors.As(err, &link)
	switch {
	case errors.As(err, &known): // one of this package
		return known
	case errors.As(err, &remote): // of the home, which has been through here
		status := statuses[remote.Code]
		if status == 0 { // a code of a later release
			status = http.StatusServiceUnavailable
		}
		return &apiError{Code: remote.Code, Message: remote.Message, Retry: remote.Retry,
			RetryAfterMS: remote.RetryAfter.Milliseconds(), Details: remote.Details, status: status, cause: remote.Cause}
	case errors.As(err, &refused) && codeOf(refused.Code) != "":
		e := coded(codeOf(refused.Code), refused.Message, refused.Details)
		return e.wait(refused.RetryAfter)
	case errors.Is(err, store.ErrNotLive):
		return (&apiError{Code: "unavailable", Message: "no live server has this name", status: 503}).wait(unavailableWait)
	case errors.Is(err, store.ErrBlocked):
		return (&apiError{Code: "unavailable", Message: "a removal blocks this", status: 503}).wait(unavailableWait)
	case internal:
	case errors.As(err, &moved) && codeOf(moved.Code) != "": // of MoveRefs and events
		return coded(codeOf(moved.Code), moved.Message, moved.Details)
	case errors.Is(err, access.ErrToken):
		e := unauthorized(access.ErrToken.Error())
		var why *access.Refused
		if errors.As(err, &why) {
			e.cause = why.Reason
		}
		return e
	case errors.As(err, &count):
		return coded("rate_limited", fmt.Sprintf("the limit %s is %d", count.Limit, count.Max),
			map[string]any{"limit": count.Limit, "max": count.Max})
	case errors.As(err, &removed):
		details := map[string]any{"reason": "removed", "removal_id": removed.Removal}
		var paths []string
		for _, p := range removed.Paths {
			paths = append(paths, string(p))
		}
		if len(paths) > 0 {
			details["paths"] = paths[:min(len(paths), 100)]
		}
		return coded("denied", "this content or name was removed from the server", details)
	case errors.As(err, &short):
		details := map[string]any{"reason": "not_full_id"}
		if short.Full != (format.ID{}) {
			details["full_id"] = short.Full
		}
		return coded("invalid", err.Error(), details)
	case codeOf(err) != "":
		return coded(codeOf(err), err.Error(), nil)
	}
	e := &apiError{Code: "unavailable", Message: "the server cannot answer now", status: 503, cause: err.Error()}
	return e.wait(unavailableWait)
}

func writeError(w http.ResponseWriter, e *apiError) {
	if e.RetryAfterMS > 0 {
		w.Header().Set("Retry-After", strconv.FormatInt((e.RetryAfterMS+999)/1000, 10))
	}
	if e.challenge != "" {
		w.Header().Set("WWW-Authenticate", e.challenge)
	} else if e.status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	data, err := json.Marshal(map[string]*apiError{"error": e})
	if err != nil { // details are maps of plain values
		data = []byte(`{"error":{"code":"unavailable","message":"the server cannot answer now","retry":true}}`)
	}
	writeJSON(w, e.status, data)
}
