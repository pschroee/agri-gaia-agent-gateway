// SPDX-FileCopyrightText: 2026 Philipp Schröer
// SPDX-License-Identifier: MIT

// Package quota gates each upstream attempt, including retries and auxiliary calls.
package quota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

type Ledger interface {
	UpdateQuota(context.Context, string, func([]byte) ([]byte, error)) error
}
type Transport struct {
	Host  string
	zone  *time.Location
	rules []rule
	db    Ledger
	base  http.RoundTripper
	now   func() time.Time
}

type rule struct{ start, end, cap, gap int }

// Format: host,zone,start hour,end hour,maximum requests,min seconds[,start,end,maximum,seconds...].
func New(spec string, db Ledger) (*Transport, error) {
	p := strings.Split(spec, ",")
	invalid := errors.New("invalid AGW_LLM_QUOTA: expected host,zone,start,end,maximum,seconds")
	if len(p) < 6 || (len(p)-2)%4 != 0 || p[0] == "" || p[1] == "" {
		return nil, invalid
	}
	zone, e := time.LoadLocation(p[1])
	if e != nil {
		return nil, invalid
	}
	t := &Transport{Host: strings.ToLower(p[0]), zone: zone, db: db, base: http.DefaultTransport, now: time.Now}
	last := 0
	for i := 2; i < len(p); i += 4 {
		a, e1 := strconv.Atoi(p[i])
		b, e2 := strconv.Atoi(p[i+1])
		n, e3 := strconv.Atoi(p[i+2])
		gap, e4 := strconv.Atoi(p[i+3])
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || a < last || b <= a || b > 24 || n < 0 || gap < 0 || gap > 86400 {
			return nil, invalid
		}
		t.rules = append(t.rules, rule{a, b, n, gap})
		last = b
	}
	return t, nil
}

type window struct {
	Left  int
	Until int64
}
type state struct {
	Policy     string
	Peak       window
	Next       int64
	Maximum    map[string]int
	Limits     map[string]window
	Blocked    int64
	Pending    bool
	ReservedAt int64
}

func (t *Transport) update(ctx context.Context, fn func(*state) error) error {
	return t.db.UpdateQuota(ctx, t.Host, func(raw []byte) ([]byte, error) {
		var s state
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		if err := fn(&s); err != nil {
			return nil, err
		}
		return json.Marshal(s)
	})
}

// Publish the schedule for the runner without resetting any counters.
func (t *Transport) Publish(ctx context.Context, spec string) error {
	return t.update(ctx, func(s *state) error {
		if s.Policy != "" && s.Policy != spec && s.Peak.Until > t.now().Unix() {
			return errors.New("cannot change quota policy during a counted window")
		}
		s.Policy = spec
		return nil
	})
}

// Persist the reservation before sending. Never release a reservation on an ambiguous failure.
func (t *Transport) reserve(s *state, now time.Time) int64 {
	n := now.Unix()
	local := now.In(t.zone)
	if s.Pending && n-s.ReservedAt < 86430 {
		return n + 1
	}
	until := s.Blocked
	active := false
	gap := 0
	for _, r := range t.rules {
		if local.Hour() < r.start || local.Hour() >= r.end {
			continue
		}
		active = true
		gap = r.gap
		end := time.Date(local.Year(), local.Month(), local.Day(), r.end, 0, 0, 0, t.zone).Unix()
		if s.Peak.Until <= n {
			s.Peak = window{r.cap, end}
			s.Next = 0
		}
		until = max(until, min(s.Next, end))
		if s.Peak.Left <= 0 {
			until = max(until, end)
		}
	}
	for _, w := range s.Limits {
		if w.Left <= 0 {
			until = max(until, w.Until)
		}
	}
	if until > n {
		return until
	}
	if active {
		s.Next = min(s.Peak.Until, n+int64(gap))
		s.Peak.Left--
	}
	for k, w := range s.Limits {
		if w.Until > n {
			w.Left--
			s.Limits[k] = w
		}
	}
	s.ReservedAt = n
	s.Pending = true
	return 0
}

func observe(s *state, now time.Time, resp *http.Response) {
	s.Pending = false
	n := now.Unix()
	if resp == nil {
		s.Blocked = n + 60
		return
	}
	h := resp.Header
	if s.Limits == nil {
		s.Limits = map[string]window{}
	}
	exhausted := false
	for _, k := range []string{"10s", "hour", "day"} {
		read := func(field string) (int, error) { return strconv.Atoi(h.Get("X-RateLimit-" + field + "-Requests-" + k)) }
		left, e := read("Remaining")
		reset, e2 := read("Reset")
		limit, e3 := read("Limit")
		if e == nil && left == 0 {
			exhausted = true
			if e2 != nil || reset < 0 || reset > 7*86400 {
				reset = map[string]int{"10s": 60, "hour": 3600, "day": 86400}[k]
			}
			s.Blocked = max(s.Blocked, n+int64(reset)+2)
		}
		if e != nil || e2 != nil || e3 != nil || left < 0 || left > limit || reset < 0 || reset > 7*86400 {
			// A missing header must not cancel an existing restriction or allow a retry burst.
			s.Blocked = max(s.Blocked, n+60)
			continue
		}
		if s.Maximum == nil {
			s.Maximum = map[string]int{}
		}
		s.Maximum[k] = limit
		s.Limits[k] = window{left, n + int64(reset) + 2}
		exhausted = exhausted || left == 0
	}
	if resp.StatusCode == 429 || resp.StatusCode == 503 {
		v := h.Get("Retry-After")
		if sec, err := strconv.ParseInt(v, 10, 32); err == nil && sec > 0 {
			s.Blocked = max(s.Blocked, n+sec+2)
		} else if date, err := http.ParseTime(v); err == nil && date.After(now) {
			s.Blocked = max(s.Blocked, date.Unix()+2)
		} else if resp.StatusCode == 429 && !exhausted {
			s.Blocked = max(s.Blocked, n+300)
		}
	}
}
func (t *Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if !strings.EqualFold(strings.TrimSuffix(r.URL.Hostname(), "."), t.Host) {
		return t.base.RoundTrip(r)
	}
	ctx := r.Context()
	for {
		var until int64
		err := t.update(ctx, func(s *state) error { until = t.reserve(s, t.now()); return nil })
		if err != nil {
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, fmt.Errorf("quota reservation: %w", err)
		}
		if until == 0 {
			break
		}
		select {
		case <-ctx.Done():
			if r.Body != nil {
				r.Body.Close()
			}
			return nil, ctx.Err()
		case <-time.After(time.Unix(until, 0).Sub(t.now())):
		}
	}
	resp, err := t.base.RoundTrip(r)
	// The caller may have disconnected after the provider counted this attempt.
	save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if e := t.update(save, func(s *state) error { observe(s, t.now(), resp); return nil }); e != nil {
		if resp != nil && resp.Body != nil {
			resp.Body.Close()
		}
		return nil, fmt.Errorf("quota accounting: %w", e)
	}
	return resp, err
}
