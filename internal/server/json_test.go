package server

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

type envelope struct {
	Name  *string `json:"name"`
	Count *int    `json:"count"`
}

func validateEnvelope(e *envelope) error {
	if e.Name == nil || *e.Name == "" {
		return invalidRequest("name is required")
	}
	if e.Count != nil && *e.Count < 0 {
		return invalidRequest("count must not be negative")
	}
	return nil
}

// decodeOutcome captures what a test handler observed.
func decodeOutcome(t *testing.T, body []byte, contentType, encoding string) (int, []byte, *envelope, int64) {
	var mutations atomic.Int64
	srv := newTestServer(t, &mutations)
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/test-envelope", strings.NewReader(string(body)))
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if encoding != "" {
		req.Header.Set("Content-Encoding", encoding)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil, nil, 0
	}
	defer mustClose(t, resp.Body)
	data, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		t.Fatalf("read response: %v", readErr)
	}
	return resp.StatusCode, data, nil, mutations.Load()
}

func newTestServer(t *testing.T, mutations *atomic.Int64) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var env envelope
		if err := decodeRequest(w, r, 128, &env); err != nil {
			writeTestError(w, r, err)
			return
		}
		if err := validateEnvelope(&env); err != nil {
			writeTestError(w, r, err)
			return
		}
		mutations.Add(1)
		w.Header().Set("Content-Type", "application/json")
		writeTestBody(w, []byte(`{"status":"ok"}`))
	}))
}

func writeTestBody(w http.ResponseWriter, body []byte) {
	if _, err := w.Write(body); err != nil {
		return
	}
}

func writeTestError(w http.ResponseWriter, r *http.Request, err error) {
	apiErr := asAPIError(err)
	body, marshalErr := json.Marshal(errorEnvelope{Error: errorBody{
		Code:      apiErr.Code,
		Message:   apiErr.Message,
		Retryable: apiErr.Retryable,
		RequestID: "test-request-id",
		Details:   map[string]string{},
	}})
	if marshalErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(apiErr.Status)
	writeTestBody(w, body)
	_ = r
}

func TestStrictDecodeRejectsHostileInput(t *testing.T) {
	marker := "do-not-echo-me-1337"
	cases := []struct {
		name        string
		body        []byte
		contentType string
		encoding    string
		wantStatus  int
		wantCode    string
	}{
		{"valid", []byte(`{"name":"ash","count":3}`), "application/json", "", 200, ""},
		{"valid charset", []byte(`{"name":"ash"}`), "application/json; charset=utf-8", "", 200, ""},
		{"duplicate member", []byte(`{"name":"a","name":"b"}`), "application/json", "", 400, "invalid_request"},
		{"unknown member", []byte(`{"name":"a","extra":1}`), "application/json", "", 400, "invalid_request"},
		{"secret unknown member", []byte(`{"name":"a","token":"` + marker + `"}`), "application/json", "", 400, "invalid_request"},
		{"wrong case member", []byte(`{"Name":"a"}`), "application/json", "", 400, "invalid_request"},
		{"null document", []byte(`null`), "application/json", "", 400, "invalid_request"},
		{"array document", []byte(`[1,2]`), "application/json", "", 400, "invalid_request"},
		{"missing required", []byte(`{"count":1}`), "application/json", "", 400, "invalid_request"},
		{"empty required", []byte(`{"name":""}`), "application/json", "", 400, "invalid_request"},
		{"two values", []byte(`{"name":"a"} {"name":"b"}`), "application/json", "", 400, "invalid_request"},
		{"trailing garbage", []byte(`{"name":"a"} xyz`), "application/json", "", 400, "invalid_request"},
		{"malformed", []byte(`{"name":`), "application/json", "", 400, "invalid_request"},
		{"invalid utf8", []byte("{\"name\":\"\xff\xfe\"}"), "application/json", "", 400, "invalid_request"},
		{"empty body", []byte(``), "application/json", "", 400, "invalid_request"},
		{"wrong type", []byte(`{"name":42}`), "application/json", "", 400, "invalid_request"},
		{"text content type", []byte(`{"name":"a"}`), "text/plain", "", 415, "unsupported_media_type"},
		{"missing content type", []byte(`{"name":"a"}`), "", "", 415, "unsupported_media_type"},
		{"bad charset", []byte(`{"name":"a"}`), "application/json; charset=latin1", "", 415, "unsupported_media_type"},
		{"gzip encoding", []byte(`{"name":"a"}`), "application/json", "gzip", 415, "unsupported_media_type"},
		{"oversized", []byte(`{"name":"` + strings.Repeat("x", 500) + `"}`), "application/json", "", 413, "payload_too_large"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, body, _, mutations := decodeOutcome(t, tc.body, tc.contentType, tc.encoding)
			if status != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", status, tc.wantStatus, body)
			}
			if tc.wantStatus == 200 {
				if mutations != 1 {
					t.Errorf("mutations = %d, want 1", mutations)
				}
				return
			}
			if mutations != 0 {
				t.Errorf("mutations = %d, want 0 (rejected input must not mutate)", mutations)
			}
			if strings.Contains(string(body), marker) {
				t.Errorf("error response echoed request marker: %s", body)
			}
			var env errorEnvelope
			if err := json.Unmarshal(body, &env); err != nil {
				t.Fatalf("error body is not the envelope: %v (%s)", err, body)
			}
			if env.Error.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if env.Error.Details == nil {
				t.Error("details is null or missing, want an empty object")
			}
		})
	}
}

func FuzzDecodeEnvelope(f *testing.F) {
	seeds := []string{
		`{"name":"ash","count":1}`,
		`{"name":"a","name":"b"}`,
		`{"Name":"a"}`,
		`null`,
		`{}`,
		`{"name":}`,
		``,
		`{"name":"a"} {"name":"b"}`,
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		var mutations atomic.Int64
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var env envelope
			if err := decodeRequest(w, r, 4096, &env); err != nil {
				writeTestError(w, r, err)
				return
			}
			if err := validateEnvelope(&env); err != nil {
				writeTestError(w, r, err)
				return
			}
			mutations.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL+"/fuzz", strings.NewReader(input))
		if err != nil {
			t.Fatalf("request build: %v", err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer mustClose(t, resp.Body)
		if _, copyErr := io.Copy(io.Discard, resp.Body); copyErr != nil {
			t.Fatalf("read fuzz response: %v", copyErr)
		}
		if resp.StatusCode == http.StatusOK && mutations.Load() != 1 {
			t.Fatalf("200 but mutations = %d", mutations.Load())
		}
	})
}
