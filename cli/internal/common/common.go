// Package common holds cross-service primitives: the API error envelope, JSON
// request/response helpers, and small id/crypto utilities. Error shapes match the
// hosted altengine API exactly, so client SDKs written against production behave
// identically against the emulator.
package common

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
)

// APIError is the emulator's structured API error. The global handler
// serializes it to {"error":{"code","message","details?}} with the given HTTP status.
type APIError struct {
	Status  int            `json:"-"`
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}

func (e *APIError) Error() string { return fmt.Sprintf("%d %s: %s", e.Status, e.Code, e.Message) }

// NewError builds an APIError. Code defaults to INVALID_ARGUMENT when empty.
func NewError(status int, message, code string) *APIError {
	if code == "" {
		code = "INVALID_ARGUMENT"
	}
	return &APIError{Status: status, Code: code, Message: message}
}

func (e *APIError) WithDetails(d map[string]any) *APIError { e.Details = d; return e }

// Common constructors matching the hosted API's status/code pairs.
func BadRequest(msg string) *APIError {
	return NewError(http.StatusBadRequest, msg, "INVALID_ARGUMENT")
}
func Unauthenticated(msg string) *APIError {
	return NewError(http.StatusUnauthorized, msg, "UNAUTHENTICATED")
}
func PermissionDenied(msg string) *APIError {
	return NewError(http.StatusForbidden, msg, "PERMISSION_DENIED")
}
func NotFound(msg string) *APIError { return NewError(http.StatusNotFound, msg, "NOT_FOUND") }
func AlreadyExists(msg string) *APIError {
	return NewError(http.StatusConflict, msg, "ALREADY_EXISTS")
}
func Precondition(msg string) *APIError {
	return NewError(http.StatusConflict, msg, "PRECONDITION_FAILED")
}

// WriteError renders any error as the standard envelope. Non-APIError becomes a 500 INTERNAL.
func WriteError(w http.ResponseWriter, err error) {
	var ae *APIError
	if !errors.As(err, &ae) {
		ae = NewError(http.StatusInternalServerError, "internal error", "INTERNAL")
	}
	if ae.Status == http.StatusTooManyRequests {
		w.Header().Set("Retry-After", "1")
	}
	body := map[string]any{"error": map[string]any{"code": ae.Code, "message": ae.Message}}
	if ae.Details != nil {
		body["error"].(map[string]any)["details"] = ae.Details
	}
	WriteJSON(w, ae.Status, body)
}

// HandlerFunc is an http handler that returns an error, rendered via WriteError.
type HandlerFunc func(w http.ResponseWriter, r *http.Request) error

// Wrap adapts a HandlerFunc to http.HandlerFunc, writing the error envelope on failure.
func Wrap(h HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := h(w, r); err != nil {
			WriteError(w, err)
		}
	}
}

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

// MaxJSONBody is the largest JSON request body the emulator reads.
const MaxJSONBody = 8 << 20

// ReadJSON decodes the request body into v, returning a 400 on malformed JSON and a 413 on a body
// over MaxJSONBody. An empty body decodes to the zero value (the hosted API is tolerant the same
// way).
func ReadJSON(r *http.Request, v any) error { return ReadJSONLimited(r, v, MaxJSONBody) }

// PageLimit reads a `limit` query parameter as hosted: anything that is not a finite number
// of at least 1 is the default — never "no limit" — and the result is capped at max.
func PageLimit(raw string, def, max int) int {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 1 {
		return def
	}
	if v > float64(max) {
		return max
	}
	return int(v)
}

// ReadShaped reads a JSON body, checks its shape with validate (which sees the body as
// generic JSON, so a wrong type is named rather than failing the decode), then decodes it
// into out. An empty body decodes to the zero value, as ReadJSON does.
func ReadShaped(r *http.Request, out any, validate func(any) error) error {
	var raw json.RawMessage
	if err := ReadJSON(r, &raw); err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	var shape any
	if err := json.Unmarshal(raw, &shape); err != nil {
		return BadRequest("invalid JSON body")
	}
	if err := validate(shape); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return BadRequest("invalid JSON body")
	}
	return nil
}

// ReadJSONLimited is ReadJSON with a smaller cap, for public routes whose bodies are small by
// nature: a body over maxBytes is a 413, refused up front from Content-Length when it says so.
func ReadJSONLimited(r *http.Request, v any, maxBytes int) error {
	tooLarge := NewError(http.StatusRequestEntityTooLarge, fmt.Sprintf("request body exceeds %d bytes", maxBytes), "INVALID_ARGUMENT")
	if r.ContentLength > int64(maxBytes) {
		return tooLarge
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, int64(maxBytes)+1))
	if err != nil {
		return BadRequest("could not read request body")
	}
	// Said as what it is: a body cut at the cap used to fail as "invalid JSON".
	if len(data) > maxBytes {
		return tooLarge
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil
	}
	if err := json.Unmarshal(data, v); err != nil {
		return BadRequest("invalid JSON body")
	}
	return nil
}

// versionedLabel is `{name}--v{n}`. A version is a positive integer without leading zeros, so each
// version has exactly one address.
var versionedLabel = regexp.MustCompile(`^(.+)--v([1-9][0-9]{0,8})$`)

// ParseVersionedName splits `myapp--v3` into ("myapp", 3). Hosted this is the instance label of a
// `{slug}--v{n}-{fn|web}` hostname; locally it is the instance segment of a public path, which
// stands in for that hostname. ok is false for anything that is not exactly that shape — `v0`,
// `v03`, a bare `my--app`.
func ParseVersionedName(label string) (base string, version int, ok bool) {
	m := versionedLabel.FindStringSubmatch(label)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	return m[1], n, true
}

// RandID returns n bytes of randomness as base64url (no padding).
func RandID(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// UUID returns a random RFC-4122 v4 UUID string.
func UUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// Base62 returns a base62 string of length n (used for search doc ids).
func Base62(n int) string {
	const alphabet = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	b := make([]byte, n)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// ListCursor is the keyset position a paged listing hands back: the (created, sort) of the
// last row it returned. The hosted API encodes it the same way — base64url of [created, sort] —
// so a client that follows a cursor from the emulator follows one from production unchanged.
//
// A cursor is a position, not a credential. Decoding is forgiving by design: anything that does
// not parse means "start at the beginning" rather than an error, because a truncated cursor in a
// URL should not fail a listing.
func EncodeListCursor(created int64, sort string) string {
	raw, err := json.Marshal([]any{created, sort})
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeListCursor returns the position and whether there was one to read.
func DecodeListCursor(cursor string) (created int64, sort string, ok bool) {
	if cursor == "" {
		return 0, "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(cursor, "="))
	if err != nil {
		return 0, "", false
	}
	var parts []any
	if err := json.Unmarshal(raw, &parts); err != nil || len(parts) != 2 {
		return 0, "", false
	}
	c, isNum := parts[0].(float64)
	s, isStr := parts[1].(string)
	if !isNum || !isStr {
		return 0, "", false
	}
	return int64(c), s, true
}

// AfterCursor reports whether a row at (created, sort) falls after the cursor position, in the
// newest-first order these listings use. Same comparison the hosted API makes in SQL.
func AfterCursor(created int64, sort string, cCreated int64, cSort string) bool {
	return created < cCreated || (created == cCreated && sort > cSort)
}

type triggerKey struct{}

// WithTrigger marks an in-process request to a function as a platform trigger ("container",
// "automation"). It rides the request context, which no caller over the network can set.
func WithTrigger(r *http.Request, trigger string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), triggerKey{}, trigger))
}

// Trigger is what invoked a function request: the trigger WithTrigger set, else "http".
func Trigger(r *http.Request) string {
	if t, ok := r.Context().Value(triggerKey{}).(string); ok && t != "" {
		return t
	}
	return "http"
}

type depthKey struct{}

// WithTriggerDepth records the trigger-chain depth an in-process request runs at: a function run
// by a task carries the task's depth, and every write it makes through its env bindings carries
// it on, so the event that write fires is one deeper. Context only — no caller over the network
// can set or read it.
func WithTriggerDepth(ctx context.Context, depth int) context.Context {
	if depth <= 0 {
		return ctx
	}
	return context.WithValue(ctx, depthKey{}, depth)
}

// TriggerDepth is the depth WithTriggerDepth set, else 0.
func TriggerDepth(ctx context.Context) int {
	if d, ok := ctx.Value(depthKey{}).(int); ok && d > 0 {
		return d
	}
	return 0
}

type callerKey struct{}

// WithCaller names the surface an in-process request comes from ("function", "mcp") — a task
// records where it was added, as hosted. Context only, so no network caller can claim one.
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

// Caller is the surface WithCaller set, else "".
func Caller(ctx context.Context) string {
	c, _ := ctx.Value(callerKey{}).(string)
	return c
}

type servicePathKey struct{}

// WithServicePath carries the path and query a function's `env.container.request` sends to a
// container service. Context rather than the request's own URL, because the emulator's router
// cleans a path before a handler sees it and a function's request must reach the service as it
// was written. Context only, so no network caller can set one.
func WithServicePath(ctx context.Context, pathAndQuery string) context.Context {
	return context.WithValue(ctx, servicePathKey{}, pathAndQuery)
}

// ServicePath is the path and query WithServicePath set.
func ServicePath(ctx context.Context) (string, bool) {
	p, ok := ctx.Value(servicePathKey{}).(string)
	return p, ok
}
