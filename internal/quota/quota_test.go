// SPDX-FileCopyrightText: 2026 Philipp Schröer
// SPDX-License-Identifier: MIT
package quota

import (
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestPeak(t *testing.T) {
	g, err := New("example.org,Europe/Berlin,10,18,266,0", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, month := range []time.Month{1, 7} {
		now := time.Date(2026, month, 12, 10, 0, 0, 0, g.zone).UTC()
		s := state{}
		if g.reserve(&s, now.Add(-time.Second)) != 0 || s.Peak.Until != 0 {
			t.Fatal(s)
		}
		s.Pending = false
		for range 266 {
			if g.reserve(&s, now) != 0 {
				t.Fatal(s)
			}
			s.Pending = false
		}
		end := now.Add(8 * time.Hour)
		if g.reserve(&s, now) != end.Unix() || g.reserve(&s, end) != 0 {
			t.Fatal(s)
		}
		s.Pending = false
		if g.reserve(&s, now.Add(24*time.Hour)) != 0 || s.Peak.Left != 265 {
			t.Fatal(s)
		}
	}
}
func TestHeaders(t *testing.T) {
	g, _ := New("example.org,Europe/Berlin,10,18,266,0", nil)
	now := time.Unix(1000, 0)
	s := state{}
	h := http.Header{}
	for k, n := range map[string]int{"10s": 10, "hour": 200, "day": 500} {
		h.Set("x-ratelimit-reset-requests-"+k, strconv.Itoa(n))
		h.Set("x-ratelimit-limit-requests-"+k, "50")
		h.Set("x-ratelimit-remaining-requests-"+k, "0")
	}
	observe(&s, now, &http.Response{Header: h, StatusCode: 200})
	if g.reserve(&s, now) != 1502 {
		t.Fatal(s)
	}
	h.Set("Retry-After", "700")
	observe(&s, now, &http.Response{Header: h, StatusCode: 429})
	if g.reserve(&s, now) != 1702 {
		t.Fatal(s)
	}
	if g.reserve(&s, time.Unix(1702, 0)) != 0 || g.reserve(&s, time.Unix(1702, 0)) == 0 {
		t.Fatal(s)
	}
}

func TestPacingAndSeparateWindows(t *testing.T) {
	g, err := New("example.org,Europe/Berlin,10,18,266,110,18,20,1,0", nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 19, 10, 0, 0, 0, g.zone)
	s := state{}
	if g.reserve(&s, now) != 0 {
		t.Fatal(s)
	}
	s.Pending = false
	if g.reserve(&s, now.Add(time.Second)) != now.Unix()+110 || s.Peak.Left != 265 {
		t.Fatal(s)
	}
	if g.reserve(&s, now.Add(110*time.Second)) != 0 {
		t.Fatal(s)
	}
	s.Pending = false
	if g.reserve(&s, now.Add(8*time.Hour)) != 0 || s.Peak.Left != 0 {
		t.Fatal(s)
	}
	s.Pending = false
	if g.reserve(&s, now.Add(9*time.Hour)) != now.Unix()+36000 {
		t.Fatal(s)
	}
	if _, err := New("example.org,Europe/Berlin,10,18,266,110,17,20,1,0", nil); err == nil {
		t.Fatal("overlap accepted")
	}
}
