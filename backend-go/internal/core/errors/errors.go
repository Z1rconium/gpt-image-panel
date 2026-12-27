package errors

import (
	"fmt"
	"net/http"
)

// DomainError carries an HTTP status code, detail message, and optional response headers.
//
// Code optionally overrides the error_code the route writes, letting a service
// name a stable error classification the client can translate.
type DomainError struct {
	Status  int
	Detail  string
	Code    string
	Headers http.Header
	Err     error
}

// New creates a DomainError.
func New(status int, detail string) *DomainError {
	return &DomainError{Status: status, Detail: detail}
}

// StatusCode implements the HTTP status mapper interface.
func (e *DomainError) StatusCode() int {
	if e == nil || e.Status <= 0 {
		return http.StatusInternalServerError
	}
	return e.Status
}

// Error implements error.
func (e *DomainError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %v", e.Detail, e.Err)
	}
	return e.Detail
}

// Unwrap returns the wrapped error if any.
func (e *DomainError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
