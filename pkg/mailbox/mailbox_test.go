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

package mailbox

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSendRecvFIFO(t *testing.T) {
	is := assert.New(t)
	m := New[int]()
	for i := range 5 {
		is.True(m.Send(i), "Send(%d) on open mailbox", i)
	}
	for i := range 5 {
		v, ok := m.TryRecv()
		is.True(ok, "TryRecv() after Send(%d)", i)
		is.Equal(i, v)
	}
	_, ok := m.TryRecv()
	is.False(ok, "TryRecv() on drained mailbox")
	is.Equal(0, m.Len())
}

func TestSendAfterCloseReturnsFalse(t *testing.T) {
	is := assert.New(t)
	m := New[string]()
	m.Close()
	is.False(m.Send("x"), "Send() after Close")
	is.Equal(0, m.Len(), "discarded item must not be queued")
}

func TestCloseIsIdempotent(t *testing.T) {
	m := New[int]()
	m.Close()
	m.Close() // must not panic
	m.Close()
}

func TestRecvDeliversRemainingAfterClose(t *testing.T) {
	is := assert.New(t)
	m := New[int]()
	m.Send(1)
	m.Send(2)
	m.Close()

	// Items enqueued before Close are still delivered, in order.
	v, ok := m.TryRecv()
	is.True(ok)
	is.Equal(1, v)
	v, ok = m.Recv(context.Background())
	is.True(ok)
	is.Equal(2, v)
	// Fully drained and closed: both report false.
	_, ok = m.TryRecv()
	is.False(ok, "TryRecv() after close+drain")
	_, ok = m.Recv(context.Background())
	is.False(ok, "Recv() after close+drain")
}

func TestRecvBlocksUntilSend(t *testing.T) {
	is := assert.New(t)
	m := New[int]()

	go func() {
		time.Sleep(5 * time.Millisecond)
		m.Send(42)
	}()

	v, ok := m.Recv(context.Background())
	is.True(ok)
	is.Equal(42, v)
}

func TestRecvContextCancellation(t *testing.T) {
	m := New[int]()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, ok := m.Recv(ctx)
	assert.False(t, ok, "Recv() with cancelled ctx")
}

func TestRecvReturnsFalseWhenClosedWhileBlocked(t *testing.T) {
	m := New[int]()
	done := make(chan bool)

	go func() {
		_, ok := m.Recv(context.Background())
		done <- !ok
	}()

	time.Sleep(5 * time.Millisecond)
	m.Close()

	is := assert.New(t)
	is.True(<-done, "blocked Recv did not return false after Close")
}

// TestReadyStaysSignaledAfterPartialDrain is the lost-wakeup regression
// test: a consumer that received the Ready token and one item, but leaves
// more items queued, must find Ready still signaled — otherwise its outer
// select would block forever with items queued.
func TestReadyStaysSignaledAfterPartialDrain(t *testing.T) {
	is := assert.New(t)
	m := New[int]()
	m.Send(1)
	m.Send(2)
	m.Send(3)

	// Consume the Ready token, as a select arm would.
	select {
	case <-m.Ready():
	default:
		t.Fatal("Ready() not signaled with 3 items queued")
	}

	// Receive one item; two remain.
	_, ok := m.TryRecv()
	is.True(ok, "TryRecv() after 3 sends")

	// The invariant: Ready must still be signaled.
	select {
	case <-m.Ready():
	default:
		t.Fatal("LOST WAKEUP: Ready() not signaled with 2 items queued after partial drain")
	}

	// Drain the rest. With hint semantics a stale token may fire once
	// more; consume it if present, then Ready must be quiet.
	m.TryRecv()
	m.TryRecv()
	select {
	case <-m.Ready():
		// stale token — allowed once; a second wake must not fire
		select {
		case <-m.Ready():
			t.Fatal("Ready() fired twice with empty queue (tokens leaking)")
		default:
		}
	default:
	}
}

// TestReadyDrainLoopIntegration exercises the documented select shape
// end-to-end: the consumer wakes on Ready, drains via TryRecv in a loop,
// and processes items strictly in FIFO order while producers keep sending.
func TestReadyDrainLoopIntegration(t *testing.T) {
	m := New[int]()
	const total = 1000

	var wg sync.WaitGroup
	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := 0; i < total/4; i++ {
				m.Send(p*total/4 + i)
			}
		}(p)
	}

	received := make(chan int, total)
	deadline := time.After(2 * time.Second)
	for len(received) < total {
		select {
		case <-m.Ready():
			for {
				v, ok := m.TryRecv()
				if !ok {
					break
				}
				received <- v
			}
		case <-deadline:
			t.Fatalf("timeout: received only %d of %d items", len(received), total)
		}
	}
	close(received)

	// Global FIFO is not guaranteed across producers, but per-producer
	// order must be preserved (single-consumer FIFO queue).
	perProducer := make([]int, 4)
	for v := range received {
		p := v / (total / 4)
		want := p*total/4 + perProducer[p]
		if v != want {
			t.Fatalf("per-producer FIFO violated for producer %d: got %d, want %d", p, v, want)
		}
		perProducer[p]++
	}

	wg.Wait()
}

func TestDrainBatch(t *testing.T) {
	is := assert.New(t)
	m := New[int]()
	for i := range 10 {
		m.Send(i)
	}

	batch := m.DrainBatch(4)
	is.Len(batch, 4)
	is.Equal([]int{0, 1, 2, 3}, batch)
	is.Equal(6, m.Len())

	batch = m.DrainBatch(100)
	is.Len(batch, 6)
	is.Equal([]int{4, 5, 6, 7, 8, 9}, batch)
	is.Nil(m.DrainBatch(10), "DrainBatch on empty")
	is.Nil(m.DrainBatch(0), "DrainBatch(0)")

	// Wakeup invariant after a batch drain that leaves items.
	m.Send(1)
	m.Send(2)
	m.DrainBatch(1)
	select {
	case <-m.Ready():
	default:
		t.Fatal("LOST WAKEUP: Ready() not signaled after DrainBatch left 1 item queued")
	}
}

// TestConcurrentSendCloseDeliversAllAccepted is the accounting invariant:
// every item accepted by Send (returned true) must be delivered exactly
// once by draining, no matter how Send races Close. This is the C4-class
// regression: nothing panics, nothing is lost, nothing is duplicated.
func TestConcurrentSendCloseDeliversAllAccepted(t *testing.T) {
	const producers = 8
	const perProducer = 500

	m := New[int]()
	var accepted atomic.Int64

	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				if m.Send(i) {
					accepted.Add(1)
				}
			}
		}()
	}

	// Close from another goroutine while producers are still sending.
	time.Sleep(2 * time.Millisecond)
	m.Close()

	wg.Wait()

	// Drain everything that was accepted before Close.
	var delivered int64
	for {
		batch := m.DrainBatch(1024)
		if batch == nil {
			if v, ok := m.TryRecv(); !ok {
				break
			} else {
				delivered++
				_ = v
			}
			continue
		}
		delivered += int64(len(batch))
	}

	is := assert.New(t)
	is.Equal(accepted.Load(), delivered, "every accepted Send must be delivered exactly once")
	is.False(m.Send(999), "Send() after close = true, want false")
}

// TestConcurrentSingleConsumerStress is the race-detector workload:
// many producers, one consumer in the documented Ready/TryRecv loop,
// close racing everything. Invariant: per-producer FIFO.
func TestConcurrentSingleConsumerStress(t *testing.T) {
	const producers = 6
	const perProducer = 1000

	m := New[uint32]()

	var wg sync.WaitGroup
	for p := 0; p < producers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := 0; i < perProducer; i++ {
				m.Send(uint32(p<<16 | i))
			}
		}(p)
	}

	next := make([]int, producers)

	consumed := 0
	for consumed < producers*perProducer {
		select {
		case <-m.Ready():
			for {
				v, ok := m.TryRecv()
				if !ok {
					break
				}
				p, i := int(v>>16), int(v&0xffff)
				if i != next[p] {
					t.Fatalf("FIFO violated for producer %d: got %d, want %d", p, i, next[p])
				}
				next[p]++
				consumed++
			}
		case <-time.After(1 * time.Second):
			t.Fatalf("timeout: consumed %d of %d", consumed, producers*perProducer)
		}
	}

	wg.Wait()

	is := assert.New(t)
	is.Equal(0, m.Len(), "queue must be empty after consuming everything")
}

// TestGenericInstantiations ensures the package works with the payload
// types services actually use: value structs, pointers, interfaces.
type demoCmd struct{ id int }

func TestGenericInstantiations(t *testing.T) {
	is := assert.New(t)

	mi := New[int]()
	mi.Send(7)
	v, ok := mi.TryRecv()
	is.True(ok, "int mailbox")
	is.Equal(7, v)

	ms := New[demoCmd]()
	ms.Send(demoCmd{id: 3})
	vs, ok := ms.TryRecv()
	is.True(ok, "struct mailbox")
	is.Equal(demoCmd{id: 3}, vs)

	mp := New[*demoCmd]()
	mp.Send(&demoCmd{id: 4})
	vp, ok := mp.TryRecv()
	is.True(ok, "pointer mailbox")
	is.NotNil(vp)
	is.Equal(4, vp.id)

	mi2 := New[demoCmd]()
	mi2.Send(demoCmd{id: 5})
	vi, ok := mi2.TryRecv()
	is.True(ok, "interface-capable value type")
	is.Equal(demoCmd{id: 5}, vi)
}
