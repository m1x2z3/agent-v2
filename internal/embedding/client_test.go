package embedding

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testModel  = "bge-m3:latest"
	testDigest = "7907646426070047a77226ac3e684fbbe8410524f7b4a74d02837e43f2146bab"
	testSecret = "private-input-or-upstream-secret"
)

func validConfig(base string) Config {
	return Config{BaseURL: base, Model: testModel, Digest: testDigest, Dimensions: 3, Timeout: 5 * time.Second}
}

func newTestClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.httpClient.CloseIdleConnections)
	return c
}

func tagsJSON(digest string) string {
	return fmt.Sprintf(`{"models":[{"name":%q,"digest":%q}]}`, testModel, digest)
}

func vectorsJSON(vectors string) string {
	return fmt.Sprintf(`{"model":%q,"embeddings":%s}`, testModel, vectors)
}

func requireFailure(t *testing.T, batch Batch, err error, code Code, status int) {
	t.Helper()
	if !reflect.DeepEqual(batch, Batch{}) {
		t.Fatal("failure returned a partial batch")
	}
	var failure *Error
	if !errors.As(err, &failure) || failure.Code != code || failure.HTTPStatus != status {
		t.Fatalf("error = %v, want %s (http %d)", err, code, status)
	}
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", failure)} {
		if strings.Contains(text, testSecret) {
			t.Fatal("public diagnostics exposed sensitive data")
		}
	}
}

func TestNewClientConfig(t *testing.T) {
	for _, base := range []string{
		"http://localhost", "http://127.0.0.1:11434", "http://[::1]:11434",
		"http://127.1.2.3/", "  http://LOCALHOST:11434/  ",
	} {
		t.Run(base, func(t *testing.T) {
			cfg := validConfig(base)
			cfg.Model = " " + testModel + " "
			cfg.Digest = " " + strings.ToUpper(testDigest) + " "
			c := newTestClient(t, cfg)
			if c.cfg.BaseURL != strings.TrimSuffix(strings.TrimSpace(base), "/") ||
				c.cfg.Model != testModel || c.cfg.Digest != testDigest {
				t.Fatal("configuration normalization failed")
			}
			cfg.Model = "changed"
			cfg.Dimensions = 999
			if c.cfg.Model != testModel || c.cfg.Dimensions != 3 {
				t.Fatal("client did not copy configuration")
			}
			transport, ok := c.httpClient.Transport.(*http.Transport)
			if !ok || transport.Proxy != nil || c.httpClient.Timeout != 0 {
				t.Fatal("transport must disable proxies and use context timeouts")
			}
		})
	}
}

func TestNewClientRejectsConfigWithoutLeakingValues(t *testing.T) {
	for _, base := range []string{
		"", "://bad", "http:///missing", "https://localhost", "ftp://localhost",
		"http://example.com", "http://localhost.evil", "http://0.0.0.0",
		"http://127.0.0.1/" + testSecret, "http://" + testSecret + "@localhost",
		"http://localhost?key=" + testSecret, "http://localhost?", "http://localhost#",
		"http://localhost#" + testSecret, "http://localhost/%3F", "http://localhost/%23",
		"http://localhost/%2F", "http://localhost/..", "http://localhost/%2e",
		"http://localhost//", "http://localhost:0", "http://localhost:65536",
		"http://localhost:", "http://localhost:bad", "http://localhost/%zz",
	} {
		t.Run(base, func(t *testing.T) {
			c, err := NewClient(validConfig(base))
			if err == nil || c != nil || !strings.Contains(err.Error(), "EMBEDDING_BASE_URL") {
				t.Fatalf("invalid URL accepted: client=%v error=%v", c, err)
			}
			if strings.Contains(err.Error(), testSecret) {
				t.Fatal("configuration error leaked a value")
			}
		})
	}
	for _, tc := range []struct {
		name   string
		change func(*Config)
		field  string
	}{
		{"empty model", func(c *Config) { c.Model = " " }, "EMBEDDING_MODEL"},
		{"invalid model UTF-8", func(c *Config) { c.Model = string([]byte{0xff}) }, "EMBEDDING_MODEL"},
		{"empty digest", func(c *Config) { c.Digest = "" }, "EMBEDDING_MODEL_DIGEST"},
		{"short digest", func(c *Config) { c.Digest = testDigest[:12] }, "EMBEDDING_MODEL_DIGEST"},
		{"invalid digest", func(c *Config) { c.Digest = strings.Repeat("z", 64) }, "EMBEDDING_MODEL_DIGEST"},
		{"zero dimensions", func(c *Config) { c.Dimensions = 0 }, "EMBEDDING_DIMENSIONS"},
		{"negative dimensions", func(c *Config) { c.Dimensions = -1 }, "EMBEDDING_DIMENSIONS"},
		{"zero timeout", func(c *Config) { c.Timeout = 0 }, "EMBEDDING_TIMEOUT"},
		{"negative timeout", func(c *Config) { c.Timeout = -time.Second }, "EMBEDDING_TIMEOUT"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := validConfig("http://localhost")
			tc.change(&cfg)
			c, err := NewClient(cfg)
			if err == nil || c != nil || !strings.Contains(err.Error(), tc.field) {
				t.Fatalf("invalid configuration accepted: %v", err)
			}
		})
	}
	cfg := validConfig("http://" + testSecret + "@localhost")
	cfg.Model, cfg.Digest = testSecret, testSecret
	for _, text := range []string{fmt.Sprint(cfg), fmt.Sprintf("%+v", cfg), fmt.Sprintf("%#v", cfg)} {
		if strings.Contains(text, testSecret) {
			t.Fatal("configuration formatting leaked a value")
		}
	}
}

func TestConstructionAndInvalidInputsDoNotCallUpstream(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	c := newTestClient(t, validConfig(server.URL))
	if calls.Load() != 0 {
		t.Fatal("construction contacted upstream")
	}
	for _, tc := range []struct {
		name   string
		inputs []string
	}{
		{"nil", nil}, {"empty batch", []string{}}, {"empty", []string{""}},
		{"blank", []string{" \t\r\n\u3000"}}, {"invalid UTF-8", []string{string([]byte{0xff})}},
		{"too many", make([]string, 17)}, {"oversized input", []string{strings.Repeat("x", maxInputBytes+1)}},
		{"byte not rune budget", []string{strings.Repeat("\u4e2d", maxInputBytes/3+1)}},
		{"oversized batch", append(repeatedInputs(8, maxInputBytes), "x")},
		{"invalid later item", []string{testSecret, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			batch, err := c.Embed(context.Background(), tc.inputs)
			requireFailure(t, batch, err, CodeInvalidRequest, 0)
		})
	}
	batch, err := c.Embed(nil, []string{"x"})
	requireFailure(t, batch, err, CodeInvalidRequest, 0)
	if calls.Load() != 0 {
		t.Fatal("invalid input contacted upstream")
	}
}

func repeatedInputs(count, size int) []string {
	inputs := make([]string, count)
	for i := range inputs {
		inputs[i] = strings.Repeat("x", size)
	}
	return inputs
}

func TestEmbedRequestAndBoundarySuccess(t *testing.T) {
	for _, inputs := range [][]string{
		{" \u4f60\u597d\n", testSecret}, repeatedInputs(16, 1),
		repeatedInputs(8, maxInputBytes),
	} {
		t.Run(fmt.Sprintf("%d inputs %d bytes", len(inputs), len(inputs[0])), func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				step := calls.Add(1)
				if r.Header.Get("Authorization") != "" || r.Header.Get("Accept") != "application/json" ||
					r.URL.RawQuery != "" {
					t.Error("unexpected headers or query")
				}
				switch r.URL.Path {
				case "/api/tags":
					if step != 1 || r.Method != http.MethodGet {
						t.Error("model check must be the first request")
					}
					_, _ = io.WriteString(w, tagsJSON(testDigest))
				case "/api/embed":
					if step != 2 || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
						t.Error("invalid embed request")
					}
					var request map[string]json.RawMessage
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
					}
					var gotInputs []string
					var model string
					_ = json.Unmarshal(request["input"], &gotInputs)
					_ = json.Unmarshal(request["model"], &model)
					if len(request) != 3 || string(request["truncate"]) != "false" ||
						model != testModel || !reflect.DeepEqual(gotInputs, inputs) {
						t.Error("input was changed or request fields differ from contract")
					}
					vectors := make([][]float32, len(inputs))
					for i := range vectors {
						vectors[i] = []float32{float32(i + 1), -2, 0}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{
						"model": testModel, "embeddings": vectors, "future_field": true,
					})
				default:
					t.Error("unexpected endpoint")
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer server.Close()
			c := newTestClient(t, validConfig(server.URL+"/"))
			batch, err := c.Embed(context.Background(), inputs)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 2 || batch.Model != testModel || batch.Digest != testDigest ||
				batch.Dimensions != 3 || len(batch.Vectors) != len(inputs) {
				t.Fatal("batch metadata or request count is incorrect")
			}
			for i, vector := range batch.Vectors {
				if !reflect.DeepEqual(vector, []float32{float32(i + 1), -2, 0}) {
					t.Fatal("vectors were normalized, reordered or modified")
				}
			}
		})
	}
}

func TestModelIdentityFailures(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       Code
	}{
		{"absent", `{"models":[]}`, CodeModelMismatch},
		{"other model", `{"models":[{"name":"other","digest":"` + testDigest + `"}]}`, CodeModelMismatch},
		{"changed digest", tagsJSON(strings.Repeat("a", 64)), CodeModelMismatch},
		{"missing digest", `{"models":[{"name":"bge-m3:latest"}]}`, CodeInvalidResponse},
		{"invalid digest", tagsJSON("short"), CodeInvalidResponse},
		{"duplicate model", `{"models":[{"name":"bge-m3:latest","digest":"` + testDigest + `"},{"name":"bge-m3:latest","digest":"` + testDigest + `"}]}`, CodeInvalidResponse},
		{"missing models", `{}`, CodeInvalidResponse},
		{"null models", `{"models":null}`, CodeInvalidResponse},
		{"null response", `null`, CodeInvalidResponse},
		{"wrong type", `{"models":"` + testSecret + `"}`, CodeInvalidResponse},
		{"trailing value", tagsJSON(testDigest) + `{}`, CodeInvalidResponse},
		{"garbage", tagsJSON(testDigest) + testSecret, CodeInvalidResponse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path != "/api/tags" {
					t.Error("model failure must not proceed to embeddings")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c := newTestClient(t, validConfig(server.URL))
			batch, err := c.Embed(context.Background(), []string{testSecret})
			requireFailure(t, batch, err, tc.code, http.StatusOK)
			if calls.Load() != 1 {
				t.Fatal("model failure retried or generated embeddings")
			}
		})
	}
}

func TestInvalidVectorsFailWholeBatch(t *testing.T) {
	for index, body := range []string{
		"", `null`, `{}`, `[]`, `{"model":null,"embeddings":[[1,0,0],[1,0,0]]}`,
		`{"model":"other","embeddings":[[1,0,0],[1,0,0]]}`,
		vectorsJSON(`null`), vectorsJSON(`[]`), vectorsJSON(`[[1,0,0]]`),
		vectorsJSON(`[[1,0,0],[1,0,0],[1,0,0]]`),
		vectorsJSON(`[[1,0,0],null]`), vectorsJSON(`[[1,0,0],[]]`),
		vectorsJSON(`[[1,0,0],[1,0]]`), vectorsJSON(`[[1,0,0],[1,0,0,0]]`),
		vectorsJSON(`[[1,0,0],[0,0,-0]]`), vectorsJSON(`[[1,0,0],[1,null,0]]`),
		vectorsJSON(`[[1,0,0],[1,true,0]]`), vectorsJSON(`[[1,0,0],[1,{},0]]`),
		vectorsJSON(`[[1,0,0],[1,"` + testSecret + `",0]]`),
		vectorsJSON(`[[1,0,0],[1,1e39,0]]`), vectorsJSON(`[[1,0,0],[1,NaN,0]]`),
		vectorsJSON(`[[1,0,0],[1,Infinity,0]]`), vectorsJSON(`[[1,0,0],[1,-Infinity,0]]`),
		vectorsJSON(`[[1,0,0],[0,1e-100,0]]`),
		vectorsJSON(`[[1,0,0],[1,0,0]]`) + `{}`,
		vectorsJSON(`[[1,0,0],[1,0,0]]`) + testSecret,
	} {
		t.Run(fmt.Sprintf("case-%02d", index), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/tags" {
					_, _ = io.WriteString(w, tagsJSON(testDigest))
					return
				}
				_, _ = io.WriteString(w, body)
			}))
			defer server.Close()
			c := newTestClient(t, validConfig(server.URL))
			batch, err := c.Embed(context.Background(), []string{testSecret, "second"})
			requireFailure(t, batch, err, CodeInvalidResponse, http.StatusOK)
		})
	}
}

func TestHTTPStatusClassificationAtBothEndpoints(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		for _, tc := range []struct {
			status int
			code   Code
		}{
			{201, CodeUpstream}, {204, CodeUpstream}, {301, CodeUpstream}, {302, CodeUpstream},
			{307, CodeUpstream}, {308, CodeUpstream}, {400, CodeUpstream}, {404, CodeUpstream},
			{401, CodeAuth}, {403, CodeAuth}, {408, CodeTimeout}, {429, CodeRateLimited},
			{500, CodeUpstream}, {503, CodeUpstream},
		} {
			t.Run(fmt.Sprintf("%s/%d", endpoint, tc.status), func(t *testing.T) {
				var failedCalls, redirected atomic.Int32
				target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					redirected.Add(1)
				}))
				defer target.Close()
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != endpoint {
						_, _ = io.WriteString(w, tagsJSON(testDigest))
						return
					}
					failedCalls.Add(1)
					w.Header().Set("Location", target.URL)
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, testSecret)
				}))
				defer server.Close()
				c := newTestClient(t, validConfig(server.URL))
				batch, err := c.Embed(context.Background(), []string{testSecret})
				requireFailure(t, batch, err, tc.code, tc.status)
				if failedCalls.Load() != 1 || redirected.Load() != 0 {
					t.Fatal("client retried or followed a redirect")
				}
			})
		}
	}
}

func TestResponseSizeLimitAtBothEndpoints(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		for _, extra := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/extra-%d", endpoint, extra), func(t *testing.T) {
				body := tagsJSON(testDigest)
				if endpoint == "/api/embed" {
					body = vectorsJSON(`[[1,0,0]]`)
				}
				body += strings.Repeat(" ", maxResponseBytes-len(body)+extra)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == endpoint {
						_, _ = io.WriteString(w, body)
					} else if r.URL.Path == "/api/tags" {
						_, _ = io.WriteString(w, tagsJSON(testDigest))
					} else {
						_, _ = io.WriteString(w, vectorsJSON(`[[1,0,0]]`))
					}
				}))
				defer server.Close()
				c := newTestClient(t, validConfig(server.URL))
				batch, err := c.Embed(context.Background(), []string{"x"})
				if extra == 0 {
					if err != nil || len(batch.Vectors) != 1 {
						t.Fatalf("exact size limit was rejected: %v", err)
					}
				} else {
					requireFailure(t, batch, err, CodeInvalidResponse, http.StatusOK)
				}
			})
		}
	}
}

func TestCanceledOrExpiredContextDoesNotCallUpstream(t *testing.T) {
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
	}))
	defer server.Close()
	c := newTestClient(t, validConfig(server.URL))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	batch, err := c.Embed(ctx, []string{"x"})
	requireFailure(t, batch, err, CodeCanceled, 0)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation cause was lost")
	}
	ctx, cancel = context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancel()
	batch, err = c.Embed(ctx, []string{"x"})
	requireFailure(t, batch, err, CodeTimeout, 0)
	if !errors.Is(err, context.DeadlineExceeded) || calls.Load() != 0 {
		t.Fatal("expired context was not handled before networking")
	}
}

func TestCancellationDuringHeadersAndBody(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		for _, bodyStarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/body-%t", endpoint, bodyStarted), func(t *testing.T) {
				entered, release := make(chan struct{}), make(chan struct{})
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != endpoint {
						_, _ = io.WriteString(w, tagsJSON(testDigest))
						return
					}
					if bodyStarted {
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, `{"`)
						w.(http.Flusher).Flush()
					}
					close(entered)
					<-release
				}))
				defer server.Close()
				defer close(release)
				c := newTestClient(t, validConfig(server.URL))
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				type result struct {
					batch Batch
					err   error
				}
				done := make(chan result, 1)
				go func() {
					batch, err := c.Embed(ctx, []string{"x"})
					done <- result{batch, err}
				}()
				select {
				case <-entered:
				case <-time.After(3 * time.Second):
					t.Fatal("request never reached the blocking handler")
				}
				cancel()
				select {
				case got := <-done:
					requireFailure(t, got.batch, got.err, CodeCanceled, 0)
					if !errors.Is(got.err, context.Canceled) {
						t.Fatal("cancellation cause was lost")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("cancellation did not unblock the call")
				}
			})
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(body string) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}

func TestOneDeadlineAcrossBothRequests(t *testing.T) {
	for _, callerFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("caller-first-%t", callerFirst), func(t *testing.T) {
			cfg := validConfig("http://localhost")
			cfg.Timeout = 100 * time.Millisecond
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if callerFirst {
				cancel()
				cfg.Timeout = 5 * time.Second
				ctx, cancel = context.WithTimeout(context.Background(), 100*time.Millisecond)
			}
			defer cancel()
			c := newTestClient(t, cfg)
			var firstDeadline time.Time
			var calls int
			c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				deadline, ok := r.Context().Deadline()
				if !ok {
					t.Error("request has no deadline")
				}
				if calls == 1 {
					firstDeadline = deadline
					return jsonResponse(tagsJSON(testDigest)), nil
				}
				if !deadline.Equal(firstDeadline) {
					t.Error("timeout budget was restarted for the second request")
				}
				if callerFirst {
					expected, _ := ctx.Deadline()
					if !deadline.Equal(expected) {
						t.Error("caller deadline was not preserved")
					}
				}
				<-r.Context().Done()
				return nil, r.Context().Err()
			})
			batch, err := c.Embed(ctx, []string{"x"})
			requireFailure(t, batch, err, CodeTimeout, 0)
			if calls != 2 || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal("deadline failure lost its cause or did not reach both requests")
			}
		})
	}
}

func TestHTTPTimeoutDuringHeadersAndBody(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		for _, bodyStarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/body-%t", endpoint, bodyStarted), func(t *testing.T) {
				release := make(chan struct{})
				var reached atomic.Bool
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != endpoint {
						_, _ = io.WriteString(w, tagsJSON(testDigest))
						return
					}
					if bodyStarted {
						w.WriteHeader(http.StatusOK)
						_, _ = io.WriteString(w, `{"`)
						w.(http.Flusher).Flush()
					}
					reached.Store(true)
					<-release
				}))
				defer server.Close()
				defer close(release)
				cfg := validConfig(server.URL)
				cfg.Timeout = 500 * time.Millisecond
				c := newTestClient(t, cfg)
				batch, err := c.Embed(context.Background(), []string{"x"})
				requireFailure(t, batch, err, CodeTimeout, 0)
				if !reached.Load() || !errors.Is(err, context.DeadlineExceeded) {
					t.Fatal("timeout did not exercise the intended HTTP boundary")
				}
			})
		}
	}
}

func TestFull1024DimensionBatch(t *testing.T) {
	vectors := make([][]float32, 16)
	for i := range vectors {
		vectors[i] = make([]float32, 1024)
		vectors[i][i] = 1
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			_, _ = io.WriteString(w, tagsJSON(testDigest))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"model": testModel, "embeddings": vectors})
	}))
	defer server.Close()
	cfg := validConfig(server.URL)
	cfg.Dimensions = 1024
	c := newTestClient(t, cfg)
	batch, err := c.Embed(context.Background(), repeatedInputs(16, 1))
	if err != nil || batch.Dimensions != 1024 || !reflect.DeepEqual(batch.Vectors, vectors) {
		t.Fatalf("1024-dimensional batch did not round trip: %v", err)
	}
}

type trackedBody struct {
	io.Reader
	closed bool
	reads  int
	err    error
}

func (b *trackedBody) Read(p []byte) (int, error) {
	b.reads++
	if b.err != nil {
		return 0, b.err
	}
	return b.Reader.Read(p)
}

func (b *trackedBody) Close() error { b.closed = true; return nil }

func TestBodyClosureAndTransportFailures(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		for _, mode := range []string{"success", "status", "invalid JSON", "oversized", "read failure", "connection failure"} {
			t.Run(endpoint+"/"+mode, func(t *testing.T) {
				c := newTestClient(t, validConfig("http://localhost"))
				cause := errors.New(testSecret)
				var bodies []*trackedBody
				var failedBody *trackedBody
				c.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					body := tagsJSON(testDigest)
					if r.URL.Path == "/api/embed" {
						body = vectorsJSON(`[[1,0,0]]`)
					}
					status := http.StatusOK
					var readErr error
					if r.URL.Path == endpoint {
						switch mode {
						case "connection failure":
							return nil, cause
						case "status":
							status, body = http.StatusServiceUnavailable, testSecret
						case "invalid JSON":
							body = testSecret
						case "oversized":
							body = strings.Repeat(" ", maxResponseBytes+1)
						case "read failure":
							readErr = cause
						}
					}
					tracked := &trackedBody{Reader: strings.NewReader(body), err: readErr}
					bodies = append(bodies, tracked)
					if r.URL.Path == endpoint {
						failedBody = tracked
					}
					return &http.Response{StatusCode: status, Body: tracked, Header: make(http.Header)}, nil
				})
				batch, err := c.Embed(context.Background(), []string{testSecret})
				switch mode {
				case "success":
					if err != nil {
						t.Fatal(err)
					}
				case "status":
					requireFailure(t, batch, err, CodeUpstream, http.StatusServiceUnavailable)
					if failedBody.reads != 0 {
						t.Fatal("non-200 response body was read")
					}
				case "invalid JSON", "oversized":
					requireFailure(t, batch, err, CodeInvalidResponse, http.StatusOK)
				default:
					requireFailure(t, batch, err, CodeTransport, 0)
					if !errors.Is(err, cause) {
						t.Fatal("transport cause was lost")
					}
				}
				for _, body := range bodies {
					if !body.closed {
						t.Fatal("response body was not closed")
					}
				}
			})
		}
	}
}

func TestTruncatedHTTPResponse(t *testing.T) {
	for _, endpoint := range []string{"/api/tags", "/api/embed"} {
		t.Run(endpoint, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != endpoint {
					_, _ = io.WriteString(w, tagsJSON(testDigest))
					return
				}
				w.Header().Set("Content-Length", "100")
				_, _ = io.WriteString(w, "{")
			}))
			defer server.Close()
			c := newTestClient(t, validConfig(server.URL))
			batch, err := c.Embed(context.Background(), []string{"x"})
			requireFailure(t, batch, err, CodeTransport, 0)
			if !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatal("truncated response lost its transport cause")
			}
		})
	}
}

func TestModelIdentityIsRecheckedOnEveryCall(t *testing.T) {
	var tagCalls, embedCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			digest := testDigest
			if tagCalls.Add(1) > 1 {
				digest = strings.Repeat("a", 64)
			}
			_, _ = io.WriteString(w, tagsJSON(digest))
			return
		}
		embedCalls.Add(1)
		_, _ = io.WriteString(w, vectorsJSON(`[[1,0,0]]`))
	}))
	defer server.Close()
	c := newTestClient(t, validConfig(server.URL))
	if _, err := c.Embed(context.Background(), []string{"x"}); err != nil {
		t.Fatal(err)
	}
	batch, err := c.Embed(context.Background(), []string{"x"})
	requireFailure(t, batch, err, CodeModelMismatch, http.StatusOK)
	if tagCalls.Load() != 2 || embedCalls.Load() != 1 {
		t.Fatal("model identity was cached or mismatch did not stop inference")
	}
}

func TestConcurrentReuseAndIndependentResults(t *testing.T) {
	var tagCalls, embedCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			tagCalls.Add(1)
			_, _ = io.WriteString(w, tagsJSON(testDigest))
		} else {
			embedCalls.Add(1)
			_, _ = io.WriteString(w, vectorsJSON(`[[1,0,0]]`))
		}
	}))
	defer server.Close()
	c := newTestClient(t, validConfig(server.URL))
	var wg sync.WaitGroup
	for range 24 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			batch, err := c.Embed(context.Background(), []string{"x"})
			if err != nil || len(batch.Vectors) != 1 || batch.Vectors[0][0] != 1 {
				t.Errorf("concurrent call failed: %v", err)
				return
			}
			batch.Vectors[0][0] = float32(math.NaN())
		}()
	}
	wg.Wait()
	if tagCalls.Load() != 24 || embedCalls.Load() != 24 {
		t.Fatal("concurrent request count differs from contract")
	}
}
