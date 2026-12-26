package provider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	maxErrorBody    = 64 * 1024
	maxErrorMessage = 512
)

// ErrContextLengthExceeded is a request the upstream refused because the
// prompt does not fit the model's context window. It is also an
// ErrInvalidRequest, so a caller that does not tell the two apart still
// answers 400.
var ErrContextLengthExceeded = fmt.Errorf("%w: context window exceeded", ErrInvalidRequest)

// upstreamError is what a non-200 body says went wrong, already truncated and
// credential-redacted. It feeds the log and the error classification only: the
// returned error text stays free of upstream bodies so a provider can never
// dictate what modelgate reports to its own callers.
type upstreamError struct {
	Type      string
	Code      string
	Message   string
	RequestID string
	// The rest is OpenRouter's error.metadata; other providers send none.
	// Flagged is a prompt its moderation or a guardrail refused, which it
	// reports without an ErrorType.
	ErrorType   string
	LimitSource string
	Flagged     bool
}

// upstreamErrorBody is the wire form of the error object. Code is a string
// from OpenAI and the numeric status from OpenRouter.
type upstreamErrorBody struct {
	Type     string          `json:"type"`
	Code     json.RawMessage `json:"code"`
	Message  string          `json:"message"`
	Metadata struct {
		ErrorType    string          `json:"error_type"`
		LimitSource  string          `json:"limit_source"`
		Reasons      json.RawMessage `json:"reasons"`
		FlaggedInput json.RawMessage `json:"flagged_input"`
		Patterns     json.RawMessage `json:"patterns"`
	} `json:"metadata"`
}

func (b upstreamErrorBody) sanitized() upstreamError {
	var code string
	_ = json.Unmarshal(b.Code, &code)
	return upstreamError{
		Type:        sanitize(b.Type),
		Code:        sanitize(code),
		Message:     sanitize(b.Message),
		ErrorType:   sanitize(b.Metadata.ErrorType),
		LimitSource: sanitize(b.Metadata.LimitSource),
		Flagged:     b.Metadata.Reasons != nil || b.Metadata.FlaggedInput != nil || b.Metadata.Patterns != nil,
	}
}

// status is the numeric code of an error carried inside a 200, or 502 when
// it names no failing status.
func (b upstreamErrorBody) status() int {
	var status int
	if json.Unmarshal(b.Code, &status) != nil || status < http.StatusBadRequest || status > 599 {
		return http.StatusBadGateway
	}
	return status
}

func readUpstreamError(body io.Reader) upstreamError {
	raw, err := io.ReadAll(io.LimitReader(body, maxErrorBody))
	if err != nil {
		return upstreamError{}
	}
	var parsed struct {
		Error     upstreamErrorBody `json:"error"`
		RequestID string            `json:"request_id"`
	}
	if json.Unmarshal(raw, &parsed) == nil && (parsed.Error.Message != "" || parsed.Error.Metadata.ErrorType != "") {
		upstream := parsed.Error.sanitized()
		upstream.RequestID = sanitize(parsed.RequestID)
		return upstream
	}
	return upstreamError{Message: sanitize(strings.TrimSpace(string(raw)))}
}

var contextWindowMessage = regexp.MustCompile(`(?i)prompt is too long|exceeds? (?:the )?context (?:window|limit)|maximum context length`)

func (e upstreamError) contextWindowExceeded() bool {
	return e.Code == "context_length_exceeded" || contextWindowMessage.MatchString(e.Message)
}

// classify maps a non-200 status to the error the gateway acts on, singling
// out the one 400 a caller can fix by shortening the conversation.
func (e upstreamError) classify(status int) error {
	if status == http.StatusBadRequest && e.contextWindowExceeded() {
		return fmt.Errorf("%w: status %d", ErrContextLengthExceeded, status)
	}
	return mapStatus(status)
}

// logsUpstreamMessage reports whether a status carries detail worth logging.
// A credential rejection does not: OpenAI's 401 body quotes part of the key it
// refused, and the status code already says everything it diagnoses.
func logsUpstreamMessage(status int) bool {
	return status != http.StatusUnauthorized && status != http.StatusForbidden
}

func sanitize(s string) string {
	return truncate(redactCredentials(s))
}

var credentialShaped = regexp.MustCompile(`(?i)(?:\bbearer\s+\S+|\bsk-[A-Za-z0-9._-]+)`)

func redactCredentials(s string) string {
	return credentialShaped.ReplaceAllString(s, "[redacted]")
}

func truncate(s string) string {
	if len(s) <= maxErrorMessage {
		return s
	}
	cut := maxErrorMessage
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…"
}
