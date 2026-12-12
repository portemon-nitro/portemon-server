package server

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"
)

// defaultBodyLimit bounds ordinary JSON requests.
const defaultBodyLimit int64 = 64 << 10

// decodeRequest reads exactly one strict JSON object from the request
// body into dst, enforcing media type, charset, content encoding, and a
// byte limit. Required-field validation is the caller's job; this
// boundary classifies transport and syntax failures and guarantees no
// partial value is treated as success by callers that check the error.
func decodeRequest(w http.ResponseWriter, r *http.Request, limit int64, dst any) error {
	if dst == nil {
		return internalError()
	}
	if err := validateContentType(r); err != nil {
		return err
	}
	if encoding := strings.TrimSpace(r.Header.Get("Content-Encoding")); encoding != "" && !strings.EqualFold(encoding, "identity") {
		return unsupportedMediaError()
	}
	if limit <= 0 {
		limit = defaultBodyLimit
	}
	if r.ContentLength > limit {
		return payloadTooLargeError()
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return payloadTooLargeError()
		}
		// A truncated or canceled body is malformed input, not a
		// server fault worth leaking.
		return invalidRequest("request body could not be read")
	}
	if !utf8.Valid(body) {
		return invalidRequest("request body is not valid UTF-8")
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return invalidRequest("request body must be a JSON object")
	}
	// encoding/json/v2 strict defaults reject duplicate members and
	// case-varied member names; RejectUnknownMembers rejects the rest.
	// Unmarshal also rejects trailing data after the first value.
	if err := json.Unmarshal(body, dst, json.RejectUnknownMembers(true)); err != nil {
		return invalidRequest("request body is not a valid request object")
	}
	return nil
}

func validateContentType(r *http.Request) error {
	header := r.Header.Get("Content-Type")
	if header == "" {
		return unsupportedMediaError()
	}
	mediaType, params, err := mime.ParseMediaType(header)
	if err != nil {
		return unsupportedMediaError()
	}
	if !strings.EqualFold(mediaType, "application/json") {
		return unsupportedMediaError()
	}
	for key, value := range params {
		if !strings.EqualFold(key, "charset") || !strings.EqualFold(strings.TrimSpace(value), "utf-8") {
			return unsupportedMediaError()
		}
	}
	return nil
}

// encodeJSON marshals v completely before writing headers, so an
// encoding failure can still be reported as an error envelope.
func encodeJSON(w http.ResponseWriter, status int, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return fmt.Errorf("marshal response: %w", err)
	}
	body = append(body, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, err = w.Write(body)
	return err
}
