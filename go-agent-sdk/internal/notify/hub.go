// Package notify provides in-process wake-up hints. Durable records remain the
// source of truth; callers must register before reading and re-read after wake.
package notify

import "sync"

type entry struct {
	ch   chan struct{}
	refs int
}

// Hub is a keyed, one-shot notifier. Its zero value is ready for use.
// Cancel functions release registrations and are safe to call repeatedly.
type Hub struct {
	mu     sync.Mutex
	keys   map[string]*entry
	closed bool
}

func (h *Hub) Watch(key string) (<-chan struct{}, func()) {
	h.mu.Lock()
	if h.closed {
		ch := make(chan struct{})
		close(ch)
		h.mu.Unlock()
		return ch, func() {}
	}
	if h.keys == nil {
		h.keys = make(map[string]*entry)
	}
	e := h.keys[key]
	if e == nil {
		e = &entry{ch: make(chan struct{})}
		h.keys[key] = e
	}
	e.refs++
	h.mu.Unlock()
	var once sync.Once
	return e.ch, func() {
		once.Do(func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.keys[key] == e {
				e.refs--
				if e.refs == 0 {
					delete(h.keys, key)
				}
			}
		})
	}
}

// Keys returns only keys that currently have subscribers.
func (h *Hub) Keys() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	keys := make([]string, 0, len(h.keys))
	for key := range h.keys {
		keys = append(keys, key)
	}
	return keys
}

// Notify wakes current subscribers to key. A subsequent Watch gets a new channel.
func (h *Hub) Notify(key string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e := h.keys[key]; e != nil {
		delete(h.keys, key)
		close(e.ch)
	}
}

// Close wakes all subscribers and makes all future watches immediately ready.
func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for key, e := range h.keys {
		delete(h.keys, key)
		close(e.ch)
	}
}
