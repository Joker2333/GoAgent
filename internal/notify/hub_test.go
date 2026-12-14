package notify

import (
	"sync"
	"testing"
)

func TestHubKeyedAndCancelled(t *testing.T) {
	var h Hub
	a, offA := h.Watch("a")
	a2, offA2 := h.Watch("a")
	b, offB := h.Watch("b")
	defer offB()
	offA()
	offA()
	h.Notify("a")
	select {
	case <-a:
	default:
		t.Fatal("first a not notified")
	}
	select {
	case <-a2:
	default:
		t.Fatal("second a not notified")
	}
	select {
	case <-b:
		t.Fatal("unrelated key notified")
	default:
	}
	offA2()
	_, off := h.Watch("cancelled")
	off()
	if len(h.Keys()) != 1 {
		t.Fatalf("cancel leaked registration: %v", h.Keys())
	}
	h.Close()
	h.Close()
	select {
	case <-b:
	default:
		t.Fatal("close did not wake b")
	}
	c, offC := h.Watch("after-close")
	defer offC()
	select {
	case <-c:
	default:
		t.Fatal("closed hub accepted dormant watcher")
	}
}

func TestHubConcurrentWatchNotifyCancel(t *testing.T) {
	var h Hub
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_, off := h.Watch("shared")
				h.Notify("shared")
				off()
			}
		}()
	}
	wg.Wait()
	if len(h.Keys()) != 0 {
		t.Fatalf("registrations leaked: %v", h.Keys())
	}
}
