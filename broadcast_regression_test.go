package main

import (
	"bytes"
	"fmt"
	"runtime"
	"sync"
	"testing"
	"time"
)

func waitRegression(t *testing.T, condition func() bool, detail string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal(detail)
}

func TestBroadcastRegressionUnconsumedBounded(t *testing.T) {
	w := NewQuickLossBroadcastWriter(64)
	defer w.Close()
	ch := w.NewChanString("slow")
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100000; i++ {
			if _, err := w.Write([]byte("0123456789")); err != nil {
				t.Error(err)
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("unconsumed subscriber blocked 100000 writes")
	}
	if got := w.Bytes(); !bytes.Equal(got, []byte("6789012345678901234567890123456789012345678901234567890123456789")) {
		t.Fatalf("history did not retain exact last 64 bytes: %q", got)
	}
	if len(ch) > cap(ch) || cap(ch) > 64 {
		t.Fatalf("unbounded subscriber queue: len=%d cap=%d", len(ch), cap(ch))
	}
	if w.Dropped() == 0 {
		t.Fatal("full subscriber did not report dropped messages")
	}
	copyOfHistory := w.Bytes()
	copyOfHistory[0] = 'x'
	if w.Bytes()[0] == 'x' {
		t.Fatal("Bytes exposed mutable internal history")
	}
}

func TestBroadcastRegressionConcurrentWriteCancelClose(t *testing.T) {
	baseline := runtime.NumGoroutine()
	w := NewQuickLossBroadcastWriter(128)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			name := fmt.Sprintf("listener-%d", worker)
			for i := 0; i < 1000; i++ {
				ch := w.NewChanString(name)
				w.Write([]byte("message"))
				w.CloseWriter(name)
				for range ch {
				}
			}
		}(worker)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		<-start
		for i := 0; i < 100; i++ {
			w.Close()
		}
	}()
	close(start)
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("concurrent write/cancel/close did not finish")
	}
	if w.ListenerCount() != 0 {
		t.Fatalf("listeners retained after close: %d", w.ListenerCount())
	}
	if _, err := w.Write([]byte("closed")); err == nil {
		t.Fatal("write after close succeeded")
	}
	waitRegression(t, func() bool { return runtime.NumGoroutine() <= baseline+2 }, "broadcast workers leaked goroutines")
}

func TestBroadcastRegressionSubscriptionChurn(t *testing.T) {
	w := NewWriteBroadcaster(64)
	defer w.CloseWriters()
	for i := 0; i < 1000; i++ {
		name := fmt.Sprintf("subscription-%d", i)
		ch := w.NewChanString(name)
		if w.ListenerCount() != 1 {
			t.Fatalf("iteration %d: listener not registered", i)
		}
		w.CloseWriter(name)
		if _, ok := <-ch; ok {
			t.Fatalf("iteration %d: cancelled channel remains open", i)
		}
		if w.ListenerCount() != 0 {
			t.Fatalf("iteration %d: listener retained", i)
		}
	}
}
