// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package llmproxy

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agw/internal/config"
)

// A tool image takes 4 MiB as base64. Reuse the padding across frames and
// attempts so the fixture itself never needs a second 68 MiB buffer.
func TestLargeImageHistory(t *testing.T) {
	padding := strings.Repeat("A", (4<<20)-4)
	requestBody := func(fields string) (io.Reader, int64) {
		var parts []io.Reader
		var size int64
		add := func(s string) {
			parts = append(parts, strings.NewReader(s))
			size += int64(len(s))
		}
		add(`{"model":"m1","messages":[`)
		for i := 0; i < 17; i++ {
			if i > 0 {
				add(",")
			}
			add(fmt.Sprintf(`{"role":"user","content":[{"type":"text","text":"Tool result %d"},{"type":"image_url","image_url":{"url":"data:image/png;base64,%04d`, i, i))
			add(padding)
			add(`"}}]}`)
		}
		add("]" + fields + "}")
		return io.MultiReader(parts...), size
	}
	for _, tc := range []struct {
		name              string
		chunked           bool
		fields, forwarded string
		status, attempts  int
	}{
		{"unchanged", false, "", "", 200, 1},
		{"chunked experiment retry", true, `,"temperature":1,"seed":5,"tags":["wrong"]`, `,"temperature":0.25,"seed":42,"tags":["fixed"]`, 200, 2},
		{"duplicate model at end", false, `,"model":"m1"`, "", 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantBody, wantSize := requestBody(tc.forwarded)
			wantHash := sha256.New()
			if _, err := io.Copy(wantHash, wantBody); err != nil {
				t.Fatal(err)
			}
			var hits atomic.Int32
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempt := hits.Add(1)
				got := sha256.New()
				n, err := io.Copy(got, r.Body)
				if err != nil || n != wantSize || !bytes.Equal(got.Sum(nil), wantHash.Sum(nil)) {
					t.Errorf("attempt %d: body differs, got %d bytes, want %d, error %v", attempt, n, wantSize, err)
				}
				if attempt < int32(tc.attempts) {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"local","model":"m1","choices":[],"usage":{"prompt_tokens":10,"completion_tokens":5}}`)
			}))
			defer up.Close()
			rec := expRec()
			rec.attr.Model = "p/m1"
			model := config.Model{ID: "m1", Input: []string{"text", "image"}}
			if tc.forwarded != "" {
				rec.attr.Temperature, rec.attr.Seed = 0.25, 42
				model.Sampling = &config.Sampling{Temperature: true, Seed: true}
				model.RequestTags = []string{"fixed"}
			}
			proxy := New(&config.Catalog{Default: "p/m1", Providers: []config.Provider{{ID: "p", Upstream: up.URL, API: "openai-completions", Models: []config.Model{model}}}})
			proxy.SetRecorder(rec)
			proxy.SetRetry(fast(1))
			srv := httptest.NewServer(proxy)
			defer srv.Close()

			body, size := requestBody(tc.fields)
			req, err := http.NewRequest(http.MethodPost, srv.URL+"/llm/p/chat/completions", body)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			if !tc.chunked {
				req.ContentLength = size
			}
			resp, err := srv.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			if _, err := io.Copy(io.Discard, resp.Body); err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || int(hits.Load()) != tc.attempts {
				t.Fatalf("got status %d and %d attempts, want %d and %d", resp.StatusCode, hits.Load(), tc.status, tc.attempts)
			}
			rec.mu.Lock()
			defer rec.mu.Unlock()
			if tc.attempts == 0 {
				if len(rec.calls) != 0 {
					t.Fatal("refusal recorded as a forwarded call")
				}
				return
			}
			if len(rec.calls) != 1 || rec.calls[0].RequestBytes != wantSize {
				t.Fatalf("wrong call count or byte attribution: %+v", rec.calls)
			}
			if tc.attempts == 2 {
				retries, _ := rec.calls[0].RequestMeta["retries"].([]Retry)
				if len(retries) != 1 || retries[0].Status != 503 {
					t.Fatalf("wrong retries: %v", retries)
				}
			}
		})
	}
}

func TestSharedBufferCapacity(t *testing.T) {
	p := New(nil)
	p.SetBufferMiB(1)
	if p.buffers.limit != 1<<20 {
		t.Fatal("buffer configuration ignored")
	}
	for _, chunked := range []bool{false, true} {
		read := func(s string) ([]byte, func(), error) {
			r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(s))
			if chunked {
				r.ContentLength = -1
			}
			return p.buffers.read(r)
		}
		exact := strings.Repeat("x", 1<<20)
		body, done, err := read(exact)
		if err != nil || string(body) != exact {
			t.Fatalf("exact limit: %d %v", len(body), err)
		}
		_, free, err := read("x")
		free()
		if err != errBusy {
			t.Fatalf("concurrent body: %v", err)
		}
		done()
		_, free, err = read(exact + "x")
		free()
		if err != errTooLarge || p.buffers.used.Load() != 0 {
			t.Fatalf("over limit: %v, held %d", err, p.buffers.used.Load())
		}
	}
}

func TestBufferReadFailure(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("abc"))
	r.ContentLength = 12
	p := New(nil)
	_, free, err := p.buffers.read(r)
	free()
	if err != io.ErrUnexpectedEOF || p.buffers.used.Load() != 0 {
		t.Fatalf("short input: %v", err)
	}
}

func TestMessageDelimiters(t *testing.T) {
	for _, body := range []string{
		`{"input":[{"a":",\"},]","x":[["a",{}]]}],"model":"m1"}`,
		` { "k:\\": true, "m\u006fdel" : "m1" , "z":null } `,
	} {
		if m, err := modelOf([]byte(body)); err != nil || m != "m1" {
			t.Fatalf("model %q: %v", m, err)
		}
	}
	for _, bad := range []string{`{"model":"m1"}{}`, `{"model":"m1","m\u006fdel":"m1"}`, `{"model":"m1"`, "", "null"} {
		if _, err := modelOf([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestChunkedFitsRemainingCapacity(t *testing.T) {
	p := bodyPool{limit: 64 << 10}
	p.used.Store(20 << 10)
	r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(strings.Repeat("x", 44<<10)))
	r.ContentLength = -1
	b, free, err := p.read(r)
	free()
	if err != nil || len(b) != 44<<10 || p.used.Load() != 20<<10 {
		t.Fatalf("body %d, held %d, error %v", len(b), p.used.Load(), err)
	}
}
