// SPDX-FileCopyrightText: 2026 Philipp Schröer
//
// SPDX-License-Identifier: MIT

package llmproxy

import (
	"errors"
	"io"
	"net/http"
	"sync/atomic"
)

// The proxy must validate the complete JSON object before forwarding it and
// replay the same bytes on retries. Share capacity across all in-flight calls
// instead of multiplying a large per-call allowance by the concurrency limit.
// This accounts for input buffers, not total process RSS.
type bodyPool struct {
	limit int64
	used  atomic.Int64
}

var (
	errBusy     = errors.New("request buffers busy")
	errTooLarge = errors.New("request exceeds proxy buffer capacity")
)

func (p *bodyPool) read(r *http.Request) ([]byte, func(), error) {
	var held int64
	release := func() { p.used.Add(-held) }
	reserve := func(n int64) error {
		if n > p.limit {
			return errTooLarge
		}
		delta := n - held
		for {
			old := p.used.Load()
			if delta > p.limit-old {
				return errBusy
			}
			if p.used.CompareAndSwap(old, old+delta) {
				held = n
				return nil
			}
		}
	}
	if r.ContentLength >= 0 {
		if err := reserve(r.ContentLength); err != nil {
			return nil, release, err
		}
		b := make([]byte, r.ContentLength)
		_, err := io.ReadFull(r.Body, b)
		return b, release, err
	}
	// No length (chunked): grow only as bytes arrive. At the exact limit
	// one more read distinguishes EOF from a body that is too large.
	var b []byte
	var chunk [32 << 10]byte
	for {
		n, err := r.Body.Read(chunk[:])
		if n > 0 {
			need := len(b) + n
			if need > cap(b) {
				size := min(p.limit, max(int64(need), 2*int64(cap(b))))
				if int64(need) > size {
					return nil, release, errTooLarge
				}
				// Under contention, grow into the remaining space rather than
				// refusing a body only because doubling would exceed capacity.
				size = max(int64(need), min(size, held+p.limit-p.used.Load()))
				if e := reserve(size); e != nil {
					return nil, release, e
				}
				next := make([]byte, len(b), size)
				copy(next, b)
				b = next
			}
			b = append(b, chunk[:n]...)
		}
		if err == io.EOF {
			return b, release, nil
		}
		if err != nil {
			return nil, release, err
		}
	}
}

// SetBufferMiB optionally overrides the shared input budget before serving.
// Avoid an overflow when allocating a byte slice on this architecture.
func (p *Proxy) SetBufferMiB(mib int) {
	if mib > 0 && mib <= int(^uint(0)>>1)>>20 {
		p.buffers.limit = int64(mib) << 20
	}
}
