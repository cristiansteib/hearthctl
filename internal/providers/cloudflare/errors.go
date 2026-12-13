package cloudflare

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// ErrNotFound is returned (wrapped) when a lookup by name finds nothing.
var ErrNotFound = errors.New("cloudflare: not found")

// ErrAmbiguousZone is returned (wrapped) when more than one active zone has
// the requested name (the token can see several accounts' zones).
var ErrAmbiguousZone = errors.New("cloudflare: ambiguous zone")

// APIError is a failed Cloudflare API call. StatusCode is 0 for transport
// (network) failures. It never contains the API token.
type APIError struct {
	StatusCode int
	Code       int
	Message    string
	// RetryAfterHint is the server's Retry-After hint (0 if absent); read it via RetryAfter().
	RetryAfterHint time.Duration

	err error // underlying transport error, if any
}

func (e *APIError) Error() string {
	switch {
	case e.StatusCode == 0:
		return "cloudflare: " + e.Message
	case e.Code != 0:
		return fmt.Sprintf("cloudflare: HTTP %d (code %d): %s", e.StatusCode, e.Code, e.Message)
	default:
		return fmt.Sprintf("cloudflare: HTTP %d: %s", e.StatusCode, e.Message)
	}
}

// RetryAfter implements runtime.RetryAfterError.
func (e *APIError) RetryAfter() time.Duration { return e.RetryAfterHint }

func (e *APIError) Unwrap() error { return e.err }

// authCodes are Cloudflare error codes that mean "bad or insufficient credentials".
var authCodes = map[int]bool{
	1000:  true, // Invalid API Token (tokens/verify)
	6111:  true, // Invalid format for Authorization header
	9103:  true, // Unknown X-Auth-Key or X-Auth-Email
	9106:  true, // Missing X-Auth-Key / X-Auth-Email / Authorization
	9109:  true, // Invalid access token / unauthorized to access resource
	10000: true, // Authentication error
}

// IsAuth reports whether the error is an authentication/authorization failure.
func (e *APIError) IsAuth() bool {
	return e.StatusCode == http.StatusUnauthorized || e.StatusCode == http.StatusForbidden || authCodes[e.Code]
}

// IsTokenWide reports whether an auth failure means the token itself is bad
// (invalid, expired, malformed, or HTTP 401), so every later call fails too. A
// 403 / code 10000 alone is a permission error that may be scoped to one zone.
func (e *APIError) IsTokenWide() bool {
	if !e.IsAuth() {
		return false
	}
	switch e.Code {
	case 1000, 6111, 9103, 9106:
		return true
	}
	return e.StatusCode == http.StatusUnauthorized
}

// IsTokenWideError reports whether err is (or wraps) a token-wide auth failure.
func IsTokenWideError(err error) bool {
	ae, ok := AsAPIError(err)
	return ok && ae.IsTokenWide()
}

// Retryable reports whether retrying later may succeed: 429, 5xx, or a
// network failure that was not caused by context cancellation.
func (e *APIError) Retryable() bool {
	switch {
	case e.StatusCode == 0:
		return !errors.Is(e.err, context.Canceled)
	case e.StatusCode == http.StatusTooManyRequests, e.StatusCode >= 500:
		return true
	}
	return false
}

// IsNotFound reports whether the referenced object (zone/record) does not exist.
func (e *APIError) IsNotFound() bool {
	return e.StatusCode == http.StatusNotFound || e.Code == 7003 || e.Code == 81044
}

// AsAPIError unwraps err into an *APIError.
func AsAPIError(err error) (*APIError, bool) {
	var ae *APIError
	ok := errors.As(err, &ae)
	return ae, ok
}

// IsAuthError reports whether err is (or wraps) an authentication failure.
func IsAuthError(err error) bool {
	ae, ok := AsAPIError(err)
	return ok && ae.IsAuth()
}

// IsRetryable reports whether err is (or wraps) a retryable API error.
func IsRetryable(err error) bool {
	ae, ok := AsAPIError(err)
	return ok && ae.Retryable()
}

func parseRetryAfter(v string, now time.Time) time.Duration {
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}
