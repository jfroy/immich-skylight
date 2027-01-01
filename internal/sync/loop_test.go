package sync

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jfroy/immich-skylight/internal/config"
)

// startLoop runs the sync loop with a pass that only records when it started.
func startLoop(t *testing.T, interval time.Duration) (s *Syncer, passes func() []time.Duration) {
	t.Helper()
	s = &Syncer{cfg: &config.Config{Interval: interval}, log: slog.New(slog.DiscardHandler), trigger: make(chan struct{}, 1)}
	begin := time.Now()
	var starts []time.Duration
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.loop(ctx, func(context.Context) error {
			starts = append(starts, time.Since(begin))
			return nil
		})
	}()
	t.Cleanup(func() { cancel(); <-done })
	return s, func() []time.Duration {
		synctest.Wait()
		return starts
	}
}

func TestLoopRunsLoneTriggerAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, passes := startLoop(t, time.Hour)
		time.Sleep(time.Minute)
		s.Trigger()
		if got := passes(); len(got) != 2 || got[1] != time.Minute {
			t.Fatalf("passes at %v, want the second at 1m", got)
		}
	})
}

// Tagging many photos sends one webhook per photo.
func TestLoopSpacesOutTriggerStorm(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, passes := startLoop(t, time.Hour)
		time.Sleep(time.Minute)
		for range 1200 { // one minute at 20 webhooks/s
			s.Trigger()
			time.Sleep(50 * time.Millisecond)
		}
		last := time.Minute + 1199*50*time.Millisecond
		time.Sleep(time.Minute)

		got := passes()
		for i := 1; i < len(got); i++ {
			if d := got[i] - got[i-1]; d < triggerGap {
				t.Fatalf("passes %v apart, want at least %v", d, triggerGap)
			}
		}
		if want := int(time.Minute/triggerGap) + 2; len(got) > want {
			t.Errorf("%d passes, want at most %d", len(got), want)
		}
		if end := got[len(got)-1]; end < last {
			t.Errorf("last pass at %v misses the webhook at %v", end, last)
		}
	})
}

func TestLoopKeepsPolling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, passes := startLoop(t, 15*time.Minute)
		time.Sleep(time.Hour + time.Minute)
		if got := passes(); len(got) != 5 {
			t.Fatalf("passes at %v, want 5", got)
		}
	})
}
