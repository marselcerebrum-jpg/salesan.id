package wa

import (
	"testing"
	"time"
)

func TestIncomingRetryDelaysGrowAndStop(t *testing.T) {
	want := []time.Duration{5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute, 5 * time.Minute}
	for i, w := range want {
		if got := incomingRetryDelay(i + 1); got != w {
			t.Errorf("retry %d waits %v, want %v", i+1, got, w)
		}
	}
	if incomingRetryDelay(99) != 5*time.Minute || incomingRetryDelay(0) != 5*time.Second {
		t.Error("out-of-range attempts must clamp, not panic")
	}
}

func TestRetryQueueIsBoundedAndNeverBlocks(t *testing.T) {
	c := newSlotCounter(2)
	if !c.tryAcquire() || !c.tryAcquire() {
		t.Fatal("first two slots should be free")
	}
	if c.tryAcquire() {
		t.Fatal("a full queue must refuse, not block or grow")
	}
	c.release()
	if !c.tryAcquire() {
		t.Fatal("a released slot should be reusable")
	}
	var none *slotCounter
	if none.tryAcquire() {
		t.Fatal("a missing counter must refuse rather than panic")
	}
	none.release()
}

func TestRestoreIsStaggered(t *testing.T) {
	if restoreDelay(0) != 0 {
		t.Error("the first number should not wait")
	}
	if restoreDelay(1) != restoreStagger || restoreDelay(44) != 44*restoreStagger {
		t.Error("each number should wait one step longer than the one before")
	}
	if restoreDelay(44) > 2*time.Minute {
		t.Errorf("45 numbers take %v to come back, too slow", restoreDelay(44))
	}
}
