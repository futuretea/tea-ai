package foundation

import (
	"errors"
	"fmt"
	"runtime"
	"time"
)

const (
	ExitOK          = 0
	ExitUsage       = 1
	ExitInternal    = 1
	ExitUpstream    = 2
	ExitDaemon      = 3
	ExitSecurity    = 4
	ExitNotFound    = 5
	ExitInterrupted = 130
)

type ErrorCategory string

const (
	CategoryUsage    ErrorCategory = "usage"
	CategoryConfig   ErrorCategory = "config"
	CategorySecurity ErrorCategory = "security"
	CategoryVault    ErrorCategory = "vault"
	CategoryNotFound ErrorCategory = "not_found"
	CategoryUpstream ErrorCategory = "upstream"
	CategoryDaemon   ErrorCategory = "daemon"
	CategoryInternal ErrorCategory = "internal"
)

type AppError struct {
	Code      int           `json:"code"`
	Category  ErrorCategory `json:"category"`
	Message   string        `json:"message"`
	Hint      string        `json:"hint,omitempty"`
	Retryable bool          `json:"retryable"`
	Err       error         `json:"-"`
}

func (e *AppError) Error() string {
	if e == nil {
		return ""
	}
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return string(e.Category)
}

func (e *AppError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

func NewError(code int, category ErrorCategory, message string) *AppError {
	return &AppError{
		Code:     code,
		Category: category,
		Message:  message,
	}
}

func (e *AppError) WithHint(hint string) *AppError {
	e.Hint = hint
	return e
}

func (e *AppError) WithRetryable(v bool) *AppError {
	e.Retryable = v
	return e
}

func (e *AppError) WithCause(err error) *AppError {
	e.Err = err
	return e
}

// ExitCode extracts the semantic process exit code from err.
func ExitCode(err error) int {
	if err == nil {
		return ExitOK
	}
	var appErr *AppError
	if errors.As(err, &appErr) && appErr.Code > 0 {
		return appErr.Code
	}
	return ExitUsage
}

// WaitGoroutineLeak waits up to timeout for runtime.NumGoroutine() to drop to
// at most baseline, returning a stack trace dump if goroutines remain leaked.
func WaitGoroutineLeak(baseline int, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		cur := runtime.NumGoroutine()
		if cur <= baseline {
			return nil
		}
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<18)
			n := runtime.Stack(buf, true)
			return fmt.Errorf("goroutine leak: baseline=%d current=%d\n%s", baseline, cur, string(buf[:n]))
		}
		time.Sleep(15 * time.Millisecond)
	}
}
