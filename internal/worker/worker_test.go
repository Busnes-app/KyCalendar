package worker

import (
	"context"
	"sync"
	"testing"
	"time"
)

// runs records when a job ran.
type runs struct {
	mu sync.Mutex
	at []time.Time
}

func (r *runs) add() {
	r.mu.Lock()
	r.at = append(r.at, time.Now())
	r.mu.Unlock()
}

func (r *runs) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.at)
}

func (r *runs) times() []time.Time {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]time.Time(nil), r.at...)
}

func start(t *testing.T, j Job) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); loop(ctx, j) }()
	t.Cleanup(func() { cancel(); <-done })
}

// A poll that finds nothing waits twice as long each time, up to Idle; a wake runs it at once
// and brings it back to Every.
func TestIdlePollBacksOffAndAWakeResetsIt(t *testing.T) {
	var r runs
	wake := make(chan struct{}, 1)
	start(t, Job{Name: "idle", Every: 20 * time.Millisecond, Idle: 160 * time.Millisecond, Wake: wake, AtStart: true,
		Poll: func(context.Context) bool { r.add(); return false }})
	time.Sleep(time.Second)
	// 20+40+80+160+160+... ms: about 9 runs in a second; a fixed 20 ms ticker would make 50.
	if n := r.count(); n < 5 || n > 12 {
		t.Fatalf("%d idle polls in a second, want about 9", n)
	}
	// Idle is the safety poll: no wait grows past it, so a lost wake only delays.
	for at, i := r.times(), 1; i < len(at); i++ {
		if d := at[i].Sub(at[i-1]); d > 200*time.Millisecond {
			t.Fatalf("idle polls %d and %d are %v apart, past Idle", i-1, i, d)
		}
	}
	before := r.count()
	woken := time.Now()
	wake <- struct{}{}
	time.Sleep(60 * time.Millisecond)
	at := r.times()
	if len(at) <= before || at[before].Sub(woken) > 30*time.Millisecond {
		t.Fatalf("a wake did not run the job at once: %d runs after %d", len(at), before)
	}
	// Back at Every: the next empty poll follows 40 ms later, not 320 ms.
	if len(at) < before+2 || at[before+1].Sub(at[before]) > 70*time.Millisecond {
		t.Fatalf("after a wake the job did not poll again at its fast interval: %v", at[before:])
	}
}

// A poll that finds work keeps the fast interval.
func TestBusyPollKeepsItsInterval(t *testing.T) {
	var r runs
	start(t, Job{Name: "busy", Every: 20 * time.Millisecond, Idle: time.Second,
		Poll: func(context.Context) bool { r.add(); return true }})
	time.Sleep(500 * time.Millisecond)
	if n := r.count(); n < 18 {
		t.Fatalf("%d busy polls in 500 ms, want about 25", n)
	}
}

// Wakes never run a job sooner than Every after its last run, however many arrive.
func TestWakesNeverRunFasterThanEvery(t *testing.T) {
	var r runs
	wake := make(chan struct{}, 1)
	start(t, Job{Name: "woken", Every: 50 * time.Millisecond, Idle: time.Minute, Wake: wake,
		Poll: func(context.Context) bool { r.add(); return false }})
	stop := time.After(500 * time.Millisecond)
	for spam := true; spam; {
		select {
		case <-stop:
			spam = false
		case wake <- struct{}{}:
		default:
			time.Sleep(time.Millisecond)
		}
	}
	at := r.times()
	if len(at) < 7 || len(at) > 11 {
		t.Fatalf("%d runs in 500 ms of wakes, want about 10", len(at))
	}
	for i := 1; i < len(at); i++ {
		if d := at[i].Sub(at[i-1]); d < 45*time.Millisecond {
			t.Fatalf("runs %d and %d only %v apart", i-1, i, d)
		}
	}
}

// A Run job keeps its fixed interval.
func TestRunJobKeepsItsInterval(t *testing.T) {
	var r runs
	start(t, Job{Name: "fixed", Every: 20 * time.Millisecond, Run: func(context.Context) { r.add() }})
	time.Sleep(500 * time.Millisecond)
	if n := r.count(); n < 18 || n > 26 {
		t.Fatalf("%d runs in 500 ms, want about 25", n)
	}
}
