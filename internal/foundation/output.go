package foundation

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

type errorEnvelope struct {
	Error errorPayload `json:"error"`
}

type errorPayload struct {
	Code      int           `json:"code"`
	Category  ErrorCategory `json:"category"`
	Message   string        `json:"message"`
	Hint      string        `json:"hint,omitempty"`
	Retryable bool          `json:"retryable"`
}

// WriteJSON emits data as a single deterministic JSON document to w.
func WriteJSON(w io.Writer, data any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(data)
}

// WriteError renders err to stderr (JSON envelope in jsonMode, concise text
// otherwise), passing message and hint through redactFn before output.
func WriteError(w io.Writer, err error, jsonMode bool, redactFn func(string) string) error {
	if err == nil {
		return nil
	}
	payload := toErrorPayload(err, redactFn)
	if jsonMode {
		return WriteJSON(w, errorEnvelope{Error: payload})
	}
	if _, writeErr := fmt.Fprintf(w, "error [%s]: %s\n", payload.Category, payload.Message); writeErr != nil {
		return writeErr
	}
	if payload.Hint != "" {
		if _, writeErr := fmt.Fprintf(w, "hint: %s\n", payload.Hint); writeErr != nil {
			return writeErr
		}
	}
	return nil
}

func toErrorPayload(err error, redactFn func(string) string) errorPayload {
	clean := func(s string) string {
		if redactFn != nil {
			return redactFn(s)
		}
		return s
	}
	var appErr *AppError
	if errors.As(err, &appErr) {
		code := appErr.Code
		if code <= 0 {
			code = ExitUsage
		}
		cat := appErr.Category
		if cat == "" {
			cat = CategoryInternal
		}
		return errorPayload{
			Code:      code,
			Category:  cat,
			Message:   clean(appErr.Error()),
			Hint:      clean(appErr.Hint),
			Retryable: appErr.Retryable,
		}
	}
	return errorPayload{
		Code:     ExitUsage,
		Category: CategoryInternal,
		Message:  clean(err.Error()),
	}
}
