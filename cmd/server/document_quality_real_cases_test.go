package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type qualityRoundTrip func(*http.Request) (*http.Response, error)

func (f qualityRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// 只替换转发器底层传输，不访问真实供应商。原样转发和拒绝越界分别可核验。
func TestDocumentQualityRealRelay(t *testing.T) {
	for _, name := range []string{"success", "upstream429", "transport", "wrong_key", "wrong_path", "budget"} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			gateway := &qualityRealDialogue{key: "private-test-key"}
			const payload = `{"choices":[{"message":{"content":"private-answer"}}]}`
			gateway.client = &http.Client{Transport: qualityRoundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.String() != "https://api.deepseek.com/v1/chat/completions" ||
					r.Header.Get("Authorization") != "Bearer private-test-key" {
					t.Fatal("real relay target or authentication differs")
				}
				if name == "transport" {
					return nil, errors.New("private-transport-detail")
				}
				status := 200
				if name == "upstream429" {
					status = 429
				}
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(payload))}, nil
			})}
			path, key := "/v1/chat/completions", "private-test-key"
			switch name {
			case "wrong_key":
				key = "wrong"
			case "wrong_path":
				path = "/arbitrary"
			case "budget":
				gateway.calls = 180
			}
			request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"messages":[{"content":"private-prompt"}]}`))
			request.Header.Set("Authorization", "Bearer "+key)
			w := httptest.NewRecorder()
			gateway.ServeHTTP(w, request)
			wantStatus := 502
			switch name {
			case "success":
				wantStatus = 200
			case "upstream429":
				wantStatus = 429
			}
			if w.Code != wantStatus {
				t.Fatal("real relay status differs")
			}
			if wantStatus == 502 {
				if w.Body.Len() != 0 {
					t.Fatal("real relay exposed internal error")
				}
			} else if w.Body.String() != payload || calls != 1 {
				t.Fatal("real relay changed or retried upstream response")
			}
			if (name == "wrong_key" || name == "wrong_path" || name == "budget") && (calls != 0 || !gateway.invalid) {
				t.Fatal("real relay sent unauthorized or over-budget request")
			}
			if name == "transport" && calls != 1 {
				t.Fatal("real relay retried transport failure")
			}
		})
	}
}

func TestDocumentQualityCollectionOriginGuard(t *testing.T) {
	data := qualityDatasetFixture(t)
	if _, err := collectDocumentQuality(t.Context(), data, nil, nil, nil, "unknown"); !errors.Is(err, errQualityResults) {
		t.Fatal("invalid result origin must fail before I/O")
	}
	results := newQualityResults(data, "real")
	if results.Origin != "real" || len(results.Rows) != 90 {
		t.Fatal("real collection must never initialize as Fake")
	}
}
