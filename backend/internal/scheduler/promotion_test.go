package scheduler

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/LooLookProject/foodbox/backend/internal/writerlock"
)

type delayClock struct {
	mutex  sync.Mutex
	now    time.Time
	delays []time.Duration
}

func (clock *delayClock) Now() time.Time {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	return clock.now
}

func (clock *delayClock) NewTimer(delay time.Duration) Timer {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	clock.delays = append(clock.delays, delay)
	return &fakeTimer{channel: make(chan time.Time, 1)}
}

func (clock *delayClock) firstDelay() (time.Duration, bool) {
	clock.mutex.Lock()
	defer clock.mutex.Unlock()
	if len(clock.delays) == 0 {
		return 0, false
	}
	return clock.delays[0], true
}

func TestStandbyPromotionSchedulesFromPromotionTime(t *testing.T) {
	location := SeoulLocation()
	for _, test := range []struct {
		name      string
		promoted  time.Time
		wantDelay time.Duration
	}{
		{name: "before 09:00 runs today", promoted: time.Date(2026, time.July, 27, 8, 59, 0, 0, location), wantDelay: time.Minute},
		{name: "at 09:00 waits for tomorrow", promoted: time.Date(2026, time.July, 27, 9, 0, 0, 0, location), wantDelay: 24 * time.Hour},
		{name: "after 09:00 waits for tomorrow", promoted: time.Date(2026, time.July, 27, 9, 30, 0, 0, location), wantDelay: 23*time.Hour + 30*time.Minute},
	} {
		t.Run(test.name, func(t *testing.T) {
			directory := t.TempDir()
			holder := writerlock.New(directory)
			if acquired, err := holder.TryAcquire(); err != nil || !acquired {
				t.Fatalf("holder TryAcquire = %v, %v", acquired, err)
			}

			clock := &delayClock{now: test.promoted.Add(-time.Hour)}
			var role writerlock.Role
			var startups, dailies atomic.Int32
			runner, err := NewRunner(Options{
				Clock:    clock,
				Location: location,
				Startup: func(context.Context) error {
					if !role.IsWriter() {
						t.Error("startup refresh ran on a standby")
					}
					startups.Add(1)
					return nil
				},
				Daily: func(context.Context) error { dailies.Add(1); return nil },
			})
			if err != nil {
				t.Fatal(err)
			}
			ready := make(chan struct{})
			close(ready)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			lock := writerlock.New(directory)
			done := make(chan error, 1)
			go func() {
				done <- writerlock.Run(ctx, lock, &role, 5*time.Millisecond, nil, func(workContext context.Context) error {
					return runner.Run(workContext, ready)
				})
			}()

			time.Sleep(50 * time.Millisecond)
			if _, scheduled := clock.firstDelay(); scheduled || startups.Load() != 0 {
				t.Fatal("standby scheduled work before promotion")
			}

			clock.mutex.Lock()
			clock.now = test.promoted
			clock.mutex.Unlock()
			if err := holder.Release(); err != nil {
				t.Fatal(err)
			}

			deadline := time.Now().Add(2 * time.Second)
			delay, scheduled := clock.firstDelay()
			for !scheduled && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
				delay, scheduled = clock.firstDelay()
			}
			if !scheduled {
				t.Fatal("promoted writer did not schedule the daily job")
			}
			if delay != test.wantDelay {
				t.Fatalf("first daily delay = %v, want %v", delay, test.wantDelay)
			}
			for startups.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("writerlock.Run = %v", err)
			}
			if startups.Load() != 1 || dailies.Load() != 0 {
				t.Fatalf("startup=%d daily=%d, want 1 and 0", startups.Load(), dailies.Load())
			}
			_ = lock.Release()
			_ = holder.Release()
		})
	}
}

func TestPromotionDuringRefreshWindowQueuesDailyAfterStartup(t *testing.T) {
	location := SeoulLocation()
	directory := t.TempDir()
	clock := &fakeClock{now: time.Date(2026, time.July, 27, 8, 59, 59, 0, location)}
	var role writerlock.Role
	startupRelease := make(chan struct{})
	startupStarted := make(chan struct{})
	var active, maximum, dailies atomic.Int32
	track := func() func() {
		current := active.Add(1)
		for {
			seen := maximum.Load()
			if current <= seen || maximum.CompareAndSwap(seen, current) {
				break
			}
		}
		return func() { active.Add(-1) }
	}
	runner, err := NewRunner(Options{
		Clock:    clock,
		Location: location,
		Startup: func(context.Context) error {
			defer track()()
			close(startupStarted)
			<-startupRelease
			return nil
		},
		Daily: func(context.Context) error {
			defer track()()
			dailies.Add(1)
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	close(ready)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	lock := writerlock.New(directory)
	defer lock.Release()
	done := make(chan error, 1)
	go func() {
		done <- writerlock.Run(ctx, lock, &role, 5*time.Millisecond, nil, func(workContext context.Context) error {
			return runner.Run(workContext, ready)
		})
	}()

	<-startupStarted
	waitForTimers(t, clock, 1)
	clock.fire(time.Date(2026, time.July, 27, 9, 0, 0, 0, location))
	time.Sleep(20 * time.Millisecond)
	if dailies.Load() != 0 {
		t.Fatal("daily notification overlapped the startup refresh")
	}
	close(startupRelease)

	deadline := time.Now().Add(time.Second)
	for dailies.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("writerlock.Run = %v", err)
	}
	if dailies.Load() != 1 || maximum.Load() != 1 {
		t.Fatalf("daily=%d maximum concurrent jobs=%d, want 1 and 1", dailies.Load(), maximum.Load())
	}
}
