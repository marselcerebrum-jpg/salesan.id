package wa

import (
	"context"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// Saving an incoming message can fail for a moment, most often right after a
// restart when every number reconnects at once and the database is busy. whatsmeow
// does not deliver the message a second time, so a failed save used to be a lost
// message: 20 on 1 Dec, 16 on 2 Dec, 2 on 10 Dec.
//
// A failed save is therefore tried again in the background. The insert ignores a
// message it already holds, so a retry can never produce a duplicate.
const (
	// incomingRetryMax bounds the attempts after the first one.
	incomingRetryMax = 5
	// incomingRetryQueue bounds how many messages may be waiting at once. Past it
	// the failure is only logged, as before: the retries must not themselves pile
	// load onto a database that is already struggling.
	incomingRetryQueue = 2000
)

// incomingRetryDelay is how long to wait before the given retry (1-based):
// 5s, 15s, 45s, 2m, 5m.
func incomingRetryDelay(attempt int) time.Duration {
	delays := [...]time.Duration{
		5 * time.Second, 15 * time.Second, 45 * time.Second, 2 * time.Minute, 5 * time.Minute,
	}
	if attempt < 1 {
		attempt = 1
	}
	if attempt > len(delays) {
		attempt = len(delays)
	}
	return delays[attempt-1]
}

// retryIncoming schedules another try at storing a message that failed to save.
func (s *Session) retryIncoming(evt *events.Message) {
	if !s.mgr.incomingRetrySlots.tryAcquire() {
		s.log.Error("incoming message retry queue full, message not saved", "wa_id", evt.Info.ID)
		return
	}

	s.mgr.wg.Add(1)
	go func() {
		defer s.mgr.wg.Done()
		defer s.mgr.incomingRetrySlots.release()

		for attempt := 1; attempt <= incomingRetryMax; attempt++ {
			select {
			case <-time.After(incomingRetryDelay(attempt)):
			case <-s.done:
				return
			case <-s.mgr.rootCtx.Done():
				return
			}

			ctx, cancel := context.WithTimeout(s.mgr.rootCtx, eventTimeout)
			_, err := s.persistMessage(ctx, evt, "")
			cancel()
			if err == nil {
				s.log.Info("incoming message saved on retry", "wa_id", evt.Info.ID, "attempt", attempt)
				return
			}
			if attempt == incomingRetryMax {
				s.log.Error("incoming message not saved after retries",
					"wa_id", evt.Info.ID, "attempts", attempt, "err", err)
			}
		}
	}()
}

// slotCounter is a counting limit that never blocks.
type slotCounter struct{ slots chan struct{} }

func newSlotCounter(n int) *slotCounter { return &slotCounter{slots: make(chan struct{}, n)} }

func (c *slotCounter) tryAcquire() bool {
	if c == nil {
		return false
	}
	select {
	case c.slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func (c *slotCounter) release() {
	if c != nil {
		<-c.slots
	}
}
