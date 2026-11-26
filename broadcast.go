package main

import (
	"errors"
	"sync"
	"sync/atomic"
)

// WriteBroadcaster 保存有界历史并发送可丢弃通知；慢订阅者不能阻塞控制路径。
type WriteBroadcaster struct {
	sync.Mutex
	buf     []byte
	size    int
	writers map[string]*chanStrWriter
	closed  bool
	dropped atomic.Uint64
}

func NewWriteBroadcaster(size int) *WriteBroadcaster {
	if size <= 0 {
		size = 4096
	}
	return &WriteBroadcaster{size: size, writers: make(map[string]*chanStrWriter)}
}
func (w *WriteBroadcaster) Closed() bool { w.Lock(); defer w.Unlock(); return w.closed }
func (w *WriteBroadcaster) NewChanString(name string) chan string {
	w.Lock()
	defer w.Unlock()
	wr := NewChanStrWriter()
	if w.closed {
		wr.Close()
		return wr.C
	}
	if old := w.writers[name]; old != nil {
		old.Close()
	}
	w.writers[name] = wr
	if len(w.buf) > 0 {
		wr.Write(w.buf)
	}
	return wr.C
}
func (w *WriteBroadcaster) Bytes() []byte {
	w.Lock()
	defer w.Unlock()
	return append([]byte(nil), w.buf...)
}
func (w *WriteBroadcaster) Write(p []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	if w.closed {
		return 0, errors.New("broadcaster closed")
	}
	if len(p) >= w.size {
		w.buf = append(w.buf[:0], p[len(p)-w.size:]...)
	} else {
		excess := len(w.buf) + len(p) - w.size
		if excess > 0 {
			copy(w.buf, w.buf[excess:])
			w.buf = w.buf[:len(w.buf)-excess]
		}
		w.buf = append(w.buf, p...)
	}
	for _, wr := range w.writers {
		if !wr.offer(string(p)) {
			w.dropped.Add(1)
		}
	}
	return len(p), nil
}
func (w *WriteBroadcaster) CloseWriter(name string) {
	w.Lock()
	defer w.Unlock()
	if wr := w.writers[name]; wr != nil {
		wr.Close()
		delete(w.writers, name)
	}
}
func (w *WriteBroadcaster) CloseWriters() error {
	w.Lock()
	defer w.Unlock()
	for name, wr := range w.writers {
		wr.Close()
		delete(w.writers, name)
	}
	w.closed = true
	return nil
}
func (w *WriteBroadcaster) ListenerCount() int { w.Lock(); defer w.Unlock(); return len(w.writers) }
func (w *WriteBroadcaster) Dropped() uint64    { return w.dropped.Load() }

type chanStrWriter struct {
	C      chan string
	closed bool
	mu     sync.Mutex
}

func NewChanStrWriter() *chanStrWriter { return &chanStrWriter{C: make(chan string, 10)} }
func (c *chanStrWriter) offer(data string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return false
	}
	select {
	case c.C <- data:
		return true
	default:
		return false
	}
}
func (c *chanStrWriter) Write(p []byte) (int, error) { c.offer(string(p)); return len(p), nil }
func (c *chanStrWriter) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed {
		c.closed = true
		close(c.C)
	}
	return nil
}

// 所有写入均为有界内存操作，无需每个程序常驻一个转发协程。
type QuickLossBroadcastWriter struct{ *WriteBroadcaster }

func NewQuickLossBroadcastWriter(size int) *QuickLossBroadcastWriter {
	return &QuickLossBroadcastWriter{NewWriteBroadcaster(size)}
}
func (w *QuickLossBroadcastWriter) Close() error { return w.CloseWriters() }
