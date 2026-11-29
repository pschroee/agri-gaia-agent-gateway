// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package llmproxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agw/internal/config"
)

func fast(max int) RetryConfig {
	return RetryConfig{Max: max, Base: 2 * time.Millisecond, Cap: 20 * time.Millisecond, Budget: time.Minute}
}

// retryProxy starts a stub upstream that fails `failures` times with `status` (header, if any) and then answers,
// and a proxy with the policy cfg in front of it.
func retryProxy(t *testing.T, rec *fakeRecorder, cfg RetryConfig, failures int32, status int, hdr http.Header) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits, bodies atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if string(b) == `{"model":"m1"}` {
			bodies.Add(1)
		}
		if hits.Add(1) <= failures {
			for k, v := range hdr {
				w.Header()[k] = v
			}
			w.WriteHeader(status)
			io.WriteString(w, `{"message":"Service is too busy"}`)
			return
		}
		w.WriteHeader(200)
		io.WriteString(w, `{"id":"r","model":"m1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
	}))
	t.Cleanup(up.Close)
	return proxyFor(t, rec, cfg, up.URL), &hits
}

func proxyFor(t *testing.T, rec *fakeRecorder, cfg RetryConfig, upstream string) *httptest.Server {
	t.Helper()
	t.Setenv("TEST_KEY", "sk")
	cat, err := config.ParseCatalog([]byte(`{"default":"p/m1","providers":[{"id":"p","upstream":"` + upstream + `","api":"openai-completions","api_key_env":"TEST_KEY","models":[{"id":"m1"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	px := New(cat)
	px.SetRecorder(rec)
	px.SetRetry(cfg)
	s := httptest.NewServer(px)
	t.Cleanup(s.Close)
	return s
}

func expRec() *fakeRecorder {
	return &fakeRecorder{chat: "chat-1", attr: Attribution{Experiment: true}}
}

// BM9: an experiment run gets through a short outage of the provider; the body is sent again in full.
func TestExperimentRetriesTransientUpstreamError(t *testing.T) {
	rec := expRec()
	srv, hits := retryProxy(t, rec, fast(6), 3, 503, nil)
	resp, body := postModel(t, srv, `{"model":"m1"}`)
	if resp.StatusCode != 200 || hits.Load() != 4 {
		t.Fatalf("status %d after %d hits: %s", resp.StatusCode, hits.Load(), body)
	}
	if len(rec.calls) != 1 || rec.calls[0].Status != 200 {
		t.Fatalf("only the answered call is recorded: %+v", rec.calls)
	}
}

// Issue #282: every transient status is repeated, and the call records the attempts without counting tokens twice.
func TestRetryStatusesAndRecord(t *testing.T) {
	for _, st := range []int{404, 408, 429, 500, 502, 503, 504, 529} {
		rec := expRec()
		srv, hits := retryProxy(t, rec, fast(6), 2, st, nil)
		resp, body := postModel(t, srv, `{"model":"m1"}`)
		if resp.StatusCode != 200 || hits.Load() != 3 {
			t.Fatalf("%d: status %d after %d hits: %s", st, resp.StatusCode, hits.Load(), body)
		}
		if len(rec.calls) != 1 {
			t.Fatalf("%d: %d calls recorded", st, len(rec.calls))
		}
		c := rec.calls[0]
		rs, _ := c.RequestMeta["retries"].([]Retry)
		if len(rs) != 2 || rs[0].Status != st || rs[1].Status != st || rs[0].WaitMs != 2 || rs[1].WaitMs != 4 {
			t.Fatalf("%d: retries %+v", st, c.RequestMeta)
		}
		if c.RequestMeta["retry_wait_ms"] != int64(6) || c.Usage.Input != 10 || c.Usage.Output != 5 || c.Duration < 6*time.Millisecond {
			t.Fatalf("%d: meta %+v usage %+v duration %s", st, c.RequestMeta, c.Usage, c.Duration)
		}
	}
}

// A product chat gets the provider's answer unchanged.
func TestProductChatIsNotRetried(t *testing.T) {
	rec := &fakeRecorder{chat: "chat-1"}
	srv, hits := retryProxy(t, rec, fast(6), 3, 503, nil)
	resp, _ := postModel(t, srv, `{"model":"m1"}`)
	if resp.StatusCode != 503 || hits.Load() != 1 {
		t.Fatalf("status %d after %d hits", resp.StatusCode, hits.Load())
	}
}

// When the outage outlasts the repetitions, the last answer goes through, and the attempts are recorded.
func TestRetryEndsAfterMax(t *testing.T) {
	rec := expRec()
	srv, hits := retryProxy(t, rec, fast(3), 1000, 404, nil)
	resp, _ := postModel(t, srv, `{"model":"m1"}`)
	if resp.StatusCode != 404 || hits.Load() != 4 {
		t.Fatalf("status %d after %d hits", resp.StatusCode, hits.Load())
	}
	rs, _ := rec.calls[0].RequestMeta["retries"].([]Retry)
	if len(rec.calls) != 1 || rec.calls[0].Status != 404 || len(rs) != 3 {
		t.Fatalf("calls %+v", rec.calls)
	}
}

func TestRetryOffAndBudget(t *testing.T) {
	srv, hits := retryProxy(t, expRec(), fast(0), 5, 503, nil)
	if resp, _ := postModel(t, srv, `{"model":"m1"}`); resp.StatusCode != 503 || hits.Load() != 1 {
		t.Fatalf("off: status %d hits %d", resp.StatusCode, hits.Load())
	}
	cfg := fast(10)
	cfg.Budget = 7 * time.Millisecond // waits 2, 4, then 8 would be 14 > 7
	srv, hits = retryProxy(t, expRec(), cfg, 1000, 503, nil)
	if resp, _ := postModel(t, srv, `{"model":"m1"}`); resp.StatusCode != 503 || hits.Load() != 3 {
		t.Fatalf("budget: status %d hits %d", resp.StatusCode, hits.Load())
	}
}

// A refusal that is no outage (400, 401, 403) is not repeated.
func TestRetryNotForClientErrors(t *testing.T) {
	for _, st := range []int{400, 401, 403, 413} {
		srv, hits := retryProxy(t, expRec(), fast(6), 5, st, nil)
		resp, _ := postModel(t, srv, `{"model":"m1"}`)
		if resp.StatusCode != st || hits.Load() != 1 {
			t.Fatalf("%d: status %d after %d hits", st, resp.StatusCode, hits.Load())
		}
	}
}

// Retry-After wins over the schedule when it is not longer than the longest wait; a longer one is ignored.
func TestRetryAfter(t *testing.T) {
	rec := expRec()
	srv, _ := retryProxy(t, rec, fast(6), 1, 429, http.Header{"Retry-After": {"0.01"}})
	postModel(t, srv, `{"model":"m1"}`)
	rs, _ := rec.calls[0].RequestMeta["retries"].([]Retry)
	if len(rs) != 1 || rs[0].WaitMs != 10 {
		t.Fatalf("hinted: %+v", rs)
	}
	rec = expRec()
	srv, _ = retryProxy(t, rec, fast(6), 1, 429, http.Header{"Retry-After": {"3600"}})
	postModel(t, srv, `{"model":"m1"}`)
	rs, _ = rec.calls[0].RequestMeta["retries"].([]Retry)
	if len(rs) != 1 || rs[0].WaitMs != 2 {
		t.Fatalf("too long, schedule instead: %+v", rs)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	for h, want := range map[string]time.Duration{
		"Retry-After: 5": 5 * time.Second, "Ratelimit-Reset: 7": 7 * time.Second, "X-Ratelimit-Reset-Requests: 1m6s": 66 * time.Second,
		"Retry-After: " + now.Add(9*time.Second).Format(http.TimeFormat): 9 * time.Second,
	} {
		k, v, _ := strings.Cut(h, ": ")
		got, ok := hintedWait(http.Header{http.CanonicalHeaderKey(k): {v}}, now)
		if !ok || got != want {
			t.Errorf("%s: %s %v", h, got, ok)
		}
	}
	if _, ok := hintedWait(http.Header{}, now); ok {
		t.Error("no header, no hint")
	}
}

// A connection that fails before any answer is repeated; if it never works, a 502 call carries the attempts.
func TestRetryConnectionError(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	rec := expRec()
	srv := proxyFor(t, rec, fast(2), url)
	resp, _ := postModel(t, srv, `{"model":"m1"}`)
	if resp.StatusCode != 502 || len(rec.calls) != 1 || rec.calls[0].Status != 502 {
		t.Fatalf("status %d calls %+v", resp.StatusCode, rec.calls)
	}
	rs, _ := rec.calls[0].RequestMeta["retries"].([]Retry)
	if len(rs) != 2 || rs[0].Status != 0 || rs[0].Error == "" {
		t.Fatalf("attempts: %+v", rs)
	}
}

// An answer that has started is never repeated: a stream cut midway stays as it is.
func TestRetryNotAfterFirstByte(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(200)
		io.WriteString(w, `{"id":"r"`)
	}))
	t.Cleanup(up.Close)
	srv := proxyFor(t, expRec(), fast(6), up.URL)
	http.Post(srv.URL+"/llm/p/chat/completions", "application/json", strings.NewReader(`{"model":"m1"}`))
	if hits.Load() != 1 {
		t.Fatalf("%d hits", hits.Load())
	}
}

func TestRetryConfigFromEnv(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if c, err := RetryConfigFromEnv(get(nil)); err != nil || c != DefaultRetry() {
		t.Fatalf("default: %+v %v", c, err)
	}
	d := DefaultRetry()
	var sum time.Duration
	for i := 0; i < d.Max; i++ {
		sum += d.wait(i)
	}
	if sum != 550*time.Second || sum > d.Budget {
		t.Fatalf("default schedule adds up to %s", sum)
	}
	c, err := RetryConfigFromEnv(get(map[string]string{"AGW_LLM_RETRY_MAX": "2", "AGW_LLM_RETRY_BASE": "1s", "AGW_LLM_RETRY_CAP": "3s", "AGW_LLM_RETRY_BUDGET": "5m"}))
	if err != nil || c.Max != 2 || c.wait(0) != time.Second || c.wait(5) != 3*time.Second || c.Budget != 5*time.Minute {
		t.Fatalf("set: %+v %v", c, err)
	}
	for name, m := range map[string]map[string]string{"max": {"AGW_LLM_RETRY_MAX": "x"}, "neg": {"AGW_LLM_RETRY_MAX": "-1"}, "dur": {"AGW_LLM_RETRY_CAP": "soon"},
		"zero": {"AGW_LLM_RETRY_BASE": "0s"}, "order": {"AGW_LLM_RETRY_BASE": "5m"}} {
		if _, err := RetryConfigFromEnv(get(m)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
