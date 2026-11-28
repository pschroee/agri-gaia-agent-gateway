// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package llmproxy

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Upstream outages in an experiment run (BM9, issue #282): the pilot of 3 Nov 2026 got "503 Service is too busy"
// from the model provider on four calls within 16 seconds; the turn ended and the run with it, 90 minutes into a
// training. On 28 Nov 2026 a model farm answered a single call with HTTP 404 (also on its model list) for under a
// minute, and a run that had worked for 9.8 hours ended with it. A run must not depend on how reliable a provider
// is for a few minutes, so the proxy repeats a call that failed before the first byte of the answer, with growing
// waits, a limited number of times. This holds for every model and provider alike.
//
// Repeated: a connection error or timeout before the response headers arrived, and the statuses 404, 408, 429,
// 500, 502, 503, 504 (and 529, "overloaded"). Never repeated: an answer that has started (a stream that breaks
// midway stays as it is) and any other status. The failed attempts carry no tokens, so nothing is billed or
// counted twice; they are listed in request_meta of the call that finally went through (or failed), and the wait
// counts into the run's duration and is shown separately (request_meta.retry_wait_ms).

// RetryConfig is the policy of the repetition. Max 0 turns it off.
type RetryConfig struct {
	Max    int           // repetitions after the first attempt
	Base   time.Duration // wait before the first repetition; doubles each time
	Cap    time.Duration // longest single wait; a Retry-After or rate-limit reset above it is ignored
	Budget time.Duration // longest total wait
}

// DefaultRetry: at most 6 repetitions, waits of 10, 20, 40, 80, 160 and 240 s (550 s, about 9 minutes in all).
func DefaultRetry() RetryConfig {
	return RetryConfig{Max: 6, Base: 10 * time.Second, Cap: 240 * time.Second, Budget: 10 * time.Minute}
}

func (c RetryConfig) String() string {
	return fmt.Sprintf("max=%d base=%s cap=%s budget=%s", c.Max, c.Base, c.Cap, c.Budget)
}

// RetryConfigFromEnv reads AGW_LLM_RETRY_MAX (integer, 0 = off), AGW_LLM_RETRY_BASE, AGW_LLM_RETRY_CAP and
// AGW_LLM_RETRY_BUDGET (Go durations such as 10s or 10m); unset or empty keeps the default.
func RetryConfigFromEnv(getenv func(string) string) (RetryConfig, error) {
	c := DefaultRetry()
	if v := strings.TrimSpace(getenv("AGW_LLM_RETRY_MAX")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 50 {
			return c, fmt.Errorf("AGW_LLM_RETRY_MAX: want an integer from 0 to 50, got %q", v)
		}
		c.Max = n
	}
	for name, dst := range map[string]*time.Duration{"AGW_LLM_RETRY_BASE": &c.Base, "AGW_LLM_RETRY_CAP": &c.Cap, "AGW_LLM_RETRY_BUDGET": &c.Budget} {
		if v := strings.TrimSpace(getenv(name)); v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d <= 0 || d > 24*time.Hour {
				return c, fmt.Errorf("%s: want a duration like 10s or 10m, got %q", name, v)
			}
			*dst = d
		}
	}
	if c.Base > c.Cap {
		return c, fmt.Errorf("AGW_LLM_RETRY_BASE (%s) is above AGW_LLM_RETRY_CAP (%s)", c.Base, c.Cap)
	}
	return c, nil
}

// wait is the pause before repetition number attempt (0 based) without a hint of the provider.
func (c RetryConfig) wait(attempt int) time.Duration {
	d := c.Base
	for i := 0; i < attempt && d < c.Cap; i++ {
		d *= 2
	}
	return min(d, c.Cap)
}

// retryStatus: answers that say "try again" (route gone for a moment, timeout, rate limit, overloaded, bad
// gateway, unavailable). 404 is on the list because a model farm's router answered with it for under a minute.
func retryStatus(code int) bool {
	switch code {
	case http.StatusNotFound, http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout, 529:
		return true
	}
	return false
}

// hintedWait reads Retry-After (seconds or an HTTP date) or a rate-limit reset header (seconds or a Go duration)
// of a 429/503 answer. ok is false without a usable hint.
func hintedWait(h http.Header, now time.Time) (time.Duration, bool) {
	if v := strings.TrimSpace(h.Get("Retry-After")); v != "" {
		if s, err := strconv.ParseFloat(v, 64); err == nil && s >= 0 {
			return time.Duration(s * float64(time.Second)), true
		}
		if t, err := http.ParseTime(v); err == nil {
			return max(0, t.Sub(now)), true
		}
	}
	for _, name := range []string{"Ratelimit-Reset", "X-Ratelimit-Reset", "X-Ratelimit-Reset-Requests", "X-Ratelimit-Reset-Tokens"} {
		v := strings.TrimSpace(h.Get(name))
		if v == "" {
			continue
		}
		if s, err := strconv.ParseFloat(v, 64); err == nil && s >= 0 {
			return time.Duration(s * float64(time.Second)), true
		}
		if d, err := time.ParseDuration(v); err == nil && d >= 0 {
			return d, true
		}
	}
	return 0, false
}

// Retry is one failed attempt that was repeated.
type Retry struct {
	Status int    `json:"status"`          // 0: no answer (connection error, timeout)
	WaitMs int64  `json:"wait_ms"`         // the pause before the next attempt
	Error  string `json:"error,omitempty"` // for status 0
}

// retryTransport repeats a request whose answer is a transient error status or whose connection failed, as long
// as the policy allows. The request body is replayed from body. Retries lists the repeated attempts afterwards.
type retryTransport struct {
	base http.RoundTripper
	body func() io.ReadCloser
	log  string // provider, for the log
	cfg  RetryConfig
	chat string

	Retries []Retry
}

// waitedMs is the total pause of the repetitions.
func (t *retryTransport) waitedMs() int64 {
	var n int64
	for _, r := range t.Retries {
		n += r.WaitMs
	}
	return n
}

func (t *retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var waited time.Duration
	for attempt := 0; ; attempt++ {
		r := req
		if attempt > 0 {
			r = req.Clone(req.Context())
			r.Body = t.body()
		}
		resp, err := t.base.RoundTrip(r)
		if req.Context().Err() != nil || (err == nil && !retryStatus(resp.StatusCode)) || attempt >= t.cfg.Max {
			return resp, err
		}
		wait := t.cfg.wait(attempt)
		if err == nil {
			if h, ok := hintedWait(resp.Header, time.Now()); ok && h <= t.cfg.Cap {
				wait = h
			}
		}
		if waited+wait > t.cfg.Budget {
			return resp, err
		}
		rec := Retry{WaitMs: wait.Milliseconds()}
		if err == nil {
			rec.Status = resp.StatusCode
			io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
			resp.Body.Close()
		} else {
			rec.Error = err.Error()
		}
		t.Retries = append(t.Retries, rec)
		waited += wait
		slog.Warn("LLM proxy: transient upstream error, retrying", "provider", t.log, "chat", t.chat, "status", rec.Status,
			"error", err, "attempt", attempt+1, "of", t.cfg.Max, "wait", wait)
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(wait):
		}
	}
}

// metaWithRetries returns the request meta with the repeated attempts added (a copy; nil stays nil without any).
func metaWithRetries(meta map[string]any, t *retryTransport) map[string]any {
	if t == nil || len(t.Retries) == 0 {
		return meta
	}
	out := make(map[string]any, len(meta)+2)
	for k, v := range meta {
		out[k] = v
	}
	out["retries"] = append([]Retry(nil), t.Retries...)
	out["retry_wait_ms"] = t.waitedMs()
	return out
}
