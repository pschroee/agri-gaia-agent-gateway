// SPDX-FileCopyrightText: 2026 Philipp Schröer
// SPDX-License-Identifier: MIT
package store

import (
	"context"
	"encoding/json"
	"testing"
)

func TestQuotaLedger(t *testing.T) {
	s := open(t)
	for i := 0; i < 2; i++ {
		err := s.UpdateQuota(context.Background(), "example.org", func(raw []byte) ([]byte, error) {
			var v struct{ N int }
			if e := json.Unmarshal(raw, &v); e != nil {
				return nil, e
			}
			if v.N != i {
				t.Fatalf("got %d expected %d", v.N, i)
			}
			v.N++
			return json.Marshal(v)
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
