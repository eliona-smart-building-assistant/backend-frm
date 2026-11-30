// This file is part of the eliona project.
// Copyright © 2020-2022 LEICOM iTEC AG. All Rights Reserved.
// Copyright © 2022-2026 IoTEC AG. All Rights Reserved.
// Authors: Eliona Team
//
// THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR IMPLIED, INCLUDING
// BUT NOT LIMITED  TO THE WARRANTIES OF MERCHANTABILITY, FITNESS FOR A PARTICULAR PURPOSE AND
// NONINFRINGEMENT. IN NO EVENT SHALL THE AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM,
// DAMAGES OR OTHER LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
// OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE SOFTWARE.

// Package mailbox provides an ordered, single-consumer mailbox with safe
// close semantics. It is the plumbing layer of the actor-style "config
// mailbox" pattern: an unbounded FIFO queue of commands that one worker
// goroutine consumes, integrated into Go's select statement via a
// signal-style channel.
//
// Design contract (frozen surface):
//
//   - Ordering: FIFO, single logical consumer. Multiple concurrent Recv
//     callers do not corrupt the mailbox, but the intended use is exactly
//     one consumer (the worker goroutine) plus any number of producers.
//   - Close: idempotent. Send returns false once closed (never panics),
//     Recv and TryRecv drain all remaining items and then report closed.
//   - Wakeup safety: the notify channel underlying Ready is a *hint*,
//     never the source of truth. Invariant: whenever the queue is
//     non-empty, a token is pending or about to be delivered. A stale
//     token (queue empty) may fire Ready once; consumers must treat
//     every wake as "look again", not "item exists". Recv never infers
//     state from tokens — it re-checks under the mutex after every wake.
//   - Disposal is the caller's: drain-to-recycle or drop is service
//     policy, expressed by whether the caller drains after Close.
//
// The mailbox carries no policy: no priority levels, no bounds (queue
// growth is the caller's problem), no retry, no metrics. Callers read
// Len() themselves if they need a backlog gauge.
package mailbox

import (
	"context"
	"sync"
)

// Mailbox is an ordered, unbounded, close-safe queue of T intended for a
// single consumer. The zero value is not usable; construct with New.
type Mailbox[T any] struct {
	mu     sync.Mutex
	queue  []T
	notify chan struct{} // capacity 1; wakeup hint, see package docs
	closed bool
}

// New creates an empty, open Mailbox.
func New[T any]() *Mailbox[T] {
	return &Mailbox[T]{
		notify: make(chan struct{}, 1),
	}
}

// Send enqueues v. It returns false if the mailbox is closed or gets closed
// concurrently with the send, in which case v is discarded. Send never
// blocks and never panics, including under concurrent Close.
func (m *Mailbox[T]) Send(v T) bool {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return false
	}
	m.queue = append(m.queue, v)
	nonEmpty := len(m.queue) > 0
	m.mu.Unlock()

	// Signal after unlock. The notify channel has capacity 1, so this
	// send is dropped if a token is already pending — which is correct:
	// a pending token already tells consumers to look again. The
	// nonEmpty check preserves the invariant in the single edge case
	// where a concurrent receive drained the queue between unlock and
	// here (a re-signal then happens inside that receive's critical
	// section, under the mutex).
	if nonEmpty {
		m.signal()
	}
	return true
}

// TryRecv returns the next item without blocking. The bool is false if the
// mailbox is empty (open) or closed and fully drained. Items enqueued
// before Close are still delivered by TryRecv and Recv after Close.
func (m *Mailbox[T]) TryRecv() (T, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.recvLocked()
}

// recvLocked removes and returns the head of the queue, restoring the
// wakeup invariant (ensureTokenLocked) for the items that remain. It is
// the one place a receive happens, shared by TryRecv and Recv, so the
// lost-wakeup guard cannot drift between them.
//
// The mutex must be held.
func (m *Mailbox[T]) recvLocked() (T, bool) {
	if len(m.queue) == 0 {
		var zero T
		return zero, false
	}
	v := m.queue[0]
	var zero T
	m.queue[0] = zero
	m.queue = m.queue[1:]
	m.ensureTokenLocked()
	return v, true
}

// Recv blocks until an item is available, the mailbox is closed and
// drained, or ctx is done. It returns the item and true, or the zero
// value of T and false.
//
// Recv never infers state from notify tokens: after every wake it
// re-checks the queue and closed flag under the mutex. A stale token
// (queue empty) simply causes another wait; the closed check terminates
// the loop. This is what makes Close reliable even when its wake token
// is dropped because another token was pending.
func (m *Mailbox[T]) Recv(ctx context.Context) (T, bool) {
	for {
		m.mu.Lock()
		if v, ok := m.recvLocked(); ok {
			m.mu.Unlock()
			return v, true
		}
		if m.closed {
			m.mu.Unlock()
			var zero T
			return zero, false
		}
		m.mu.Unlock()

		select {
		case <-m.notify:
			// Wake (possibly stale): loop and re-check state.
		case <-ctx.Done():
			var zero T
			return zero, false
		}
	}
}

// Ready returns a channel that is receivable whenever the mailbox may
// have items. It is intended as a select arm:
//
//	select {
//	case <-m.Ready():
//	    for { v, ok := m.TryRecv(); if !ok { break }; handle(v) }
//	// ... other arms ...
//	}
//
// The returned channel is the same on every call; its lifetime is the
// mailbox's. Ready is a hint, not a guarantee: a wake means "look
// again". The consumer should drain via TryRecv in a loop after a wake —
// the inner loop both batches and preserves the wakeup invariant.
// Spurious wakes (token with empty queue) fire at most once per token.
func (m *Mailbox[T]) Ready() <-chan struct{} {
	return m.notify
}

// DrainBatch returns up to max items in FIFO order without blocking. It
// returns nil if nothing is available; max <= 0 also returns nil. It does
// not observe closed state: use it after Close when drain-to-empty is the
// desired disposal policy.
func (m *Mailbox[T]) DrainBatch(max int) []T {
	if max <= 0 {
		return nil
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	n := min(max, len(m.queue))
	if n == 0 {
		return nil
	}
	batch := make([]T, n)
	copy(batch, m.queue[:n])
	clear(m.queue[:n])
	m.queue = m.queue[n:]
	m.ensureTokenLocked()
	return batch
}

// Len returns the current number of queued items. It is a snapshot for
// metrics and monitoring; do not use it for coordination.
func (m *Mailbox[T]) Len() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.queue)
}

// Close closes the mailbox. It is idempotent and safe to call concurrently
// with Send and Recv. After Close: Send returns false; Recv and TryRecv
// first deliver all remaining items, then report closed (false).
//
// Close delivers a wake token so blocked Recv waiters observe the closed
// flag; if a token is already pending, no new one is needed — the pending
// token wakes the waiter, and Recv's state re-check (not the token)
// discovers the close.
func (m *Mailbox[T]) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	m.mu.Unlock()
	m.signal()
}

// signal sends a non-blocking token on the notify channel. A dropped
// token is always safe: one is already pending, and pending tokens
// already instruct consumers to look again.
func (m *Mailbox[T]) signal() {
	select {
	case m.notify <- struct{}{}:
	default:
	}
}

// ensureTokenLocked restores the wakeup invariant after a receive removed
// an item: while the queue is non-empty, a token must be pending (or
// delivered by the caller's signal). This is the lost-wakeup guard: a
// consumer that received one item of several must find Ready still
// signaled, or its outer select would block with items queued.
//
// Tokens are never consumed here. A stale token (queue became empty) is
// harmless: it fires Ready once, the consumer's TryRecv returns false,
// and the consumer's own select receive consumes it. Consuming tokens
// here instead would eat Close's wake token and hang blocked Recv
// waiters — a bug this package's tests regress against.
//
// The mutex must be held.
func (m *Mailbox[T]) ensureTokenLocked() {
	if len(m.queue) > 0 {
		select {
		case m.notify <- struct{}{}:
		default:
		}
	}
}
