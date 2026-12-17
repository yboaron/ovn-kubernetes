// SPDX-FileCopyrightText: Copyright The OVN-Kubernetes Contributors
// SPDX-License-Identifier: Apache-2.0

package external

import (
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// APIError is a non-success response from the plugin.
//
// Retriable is decided per operation rather than per status code, because the
// contract gives 409 two opposite meanings: on register and allocate it is a
// terminal conflict the caller cannot resolve, while on deregister it only
// means this cluster's allocations have not drained yet and the caller is
// expected to keep retrying.
type APIError struct {
	// Op names the operation, for error messages only.
	Op string
	// StatusCode is the HTTP status that was returned.
	StatusCode int
	// Problem is the parsed problem+json body, nil when the server sent
	// none or sent something that did not parse. A malformed body must not
	// hide the status code, which is the part the client acts on.
	Problem *Problem
	// RetryAfter is the parsed Retry-After header, zero when absent.
	RetryAfter time.Duration
	// Retriable is whether the caller should back off and try again.
	Retriable bool
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("external IPAM %s failed: HTTP %d", e.Op, e.StatusCode)
	if e.Problem != nil {
		if e.Problem.Title != "" {
			msg += ": " + e.Problem.Title
		}
		if e.Problem.Detail != "" {
			msg += ": " + e.Problem.Detail
		}
	}
	if e.RetryAfter > 0 {
		msg += fmt.Sprintf(" (retry after %s)", e.RetryAfter)
	}
	return msg
}

// IsConflict reports whether err is a 409 from the plugin. Callers use it to
// tell a terminal allocation conflict (IP held by someone else, outside the
// pool, reference cap reached) apart from other failures.
func IsConflict(err error) bool {
	apiErr, ok := err.(*APIError)
	return ok && apiErr.StatusCode == http.StatusConflict
}

// IsNotFound reports whether err is a 404 from the plugin, meaning an unknown
// endpoint, network, or allocation.
func IsNotFound(err error) bool {
	apiErr, ok := err.(*APIError)
	return ok && apiErr.StatusCode == http.StatusNotFound
}

// IsRetriable reports whether err is worth retrying. Transport errors are
// retriable; they surface as something other than *APIError.
func IsRetriable(err error) bool {
	if err == nil {
		return false
	}
	if apiErr, ok := err.(*APIError); ok {
		return apiErr.Retriable
	}
	return true
}

// retriableStatus is the status-code part of the retry decision, shared by
// every operation. Callers layer their own exceptions on top, which today
// means only deregister's 409.
func retriableStatus(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable:
		return true
	default:
		return false
	}
}

// parseRetryAfter reads a Retry-After header, which the contract allows to be
// either delta-seconds or an HTTP-date. An unparsable or past value yields
// zero, which leaves the caller on its own backoff schedule.
func parseRetryAfter(value string, now time.Time) time.Duration {
	if value == "" {
		return 0
	}
	if seconds, err := strconv.Atoi(value); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds) * time.Second
	}
	if when, err := http.ParseTime(value); err == nil {
		if d := when.Sub(now); d > 0 {
			return d
		}
	}
	return 0
}
