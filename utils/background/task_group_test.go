package background

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestTaskGroupShutdownSealsAdmissionAndDrainsAcceptedTasks(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	started := make(chan struct{})
	release := make(chan struct{})
	if !group.Go("blocked", func() {
		close(started)
		<-release
	}) {
		t.Fatal("initial task was rejected")
	}
	<-started
	if active := group.Active(); active != 1 {
		t.Errorf("%d tasks are active, want 1", active)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := group.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Shutdown error = %v, want deadline exceeded", err)
	}
	if group.Go("late", func() {}) {
		t.Fatal("task was accepted after shutdown sealed the group")
	}

	close(release)
	ctx, cancel = context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := group.Shutdown(ctx); err != nil {
		t.Fatalf("second Shutdown returned error: %v", err)
	}
	if active := group.Active(); active != 0 {
		t.Errorf("%d tasks are active after the shutdown", active)
	}
}

func TestTaskGroupConcurrentAdmissionAndShutdownHasNoMissedTasks(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	const submissions = 256
	var accepted atomic.Int64
	var completed atomic.Int64
	start := make(chan struct{})
	var submitters sync.WaitGroup
	for range submissions {
		submitters.Add(1)
		go func() {
			defer submitters.Done()
			<-start
			if group.Go("race", func() { completed.Add(1) }) {
				accepted.Add(1)
			}
		}()
	}
	close(start)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := group.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	submitters.Wait()
	if got, want := completed.Load(), accepted.Load(); got != want {
		t.Fatalf("completed tasks = %d, accepted tasks = %d", got, want)
	}
	if group.Go("late", func() {}) {
		t.Fatal("late task was accepted")
	}
}

func TestTaskGroupRecoversTaskPanicAndStillDrains(t *testing.T) {
	t.Parallel()

	panicObserved := make(chan any, 1)
	group := NewTaskGroup(func(_ string, recovered any) {
		panicObserved <- recovered
	})
	if !group.Go("panic", func() { panic("boom") }) {
		t.Fatal("panic task was rejected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := group.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	select {
	case got := <-panicObserved:
		if got != "boom" {
			t.Fatalf("recovered panic = %v, want boom", got)
		}
	default:
		t.Fatal("panic handler was not called")
	}
}

func TestInlineRunnerRunsBeforeReturning(t *testing.T) {
	t.Parallel()

	run := false
	if !(InlineRunner{}).Go("inline", func() { run = true }) {
		t.Fatal("inline task was rejected")
	}
	if !run {
		t.Fatal("inline task did not finish before Go returned")
	}
}

func TestTaskGroupShuttingDownClosesWhenShutdownSeals(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	signal := ShutdownSignal(group)
	select {
	case <-signal:
		t.Fatal("shutdown signalled before Shutdown")
	default:
	}

	release := make(chan struct{})
	if !group.Go("blocked", func() { <-release }) {
		t.Fatal("task was rejected")
	}
	shutdownErr := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		shutdownErr <- group.Shutdown(ctx)
	}()
	select {
	case <-signal:
	case <-time.After(time.Second):
		t.Fatal("shutdown signal was not closed while draining")
	}
	close(release)
	if err := <-shutdownErr; err != nil {
		t.Fatalf("Shutdown returned error: %v", err)
	}
	// A repeated Shutdown must not close the signal twice.
	if err := group.Shutdown(context.Background()); err != nil {
		t.Fatalf("second Shutdown returned error: %v", err)
	}
}

func TestShutdownSignalForRunnersWithoutShutdown(t *testing.T) {
	t.Parallel()

	if ShutdownSignal(nil) != nil {
		t.Fatal("nil runner must not signal shutdown")
	}
	if ShutdownSignal(InlineRunner{}) != nil {
		t.Fatal("bare InlineRunner must not signal shutdown")
	}
	parent := make(chan struct{})
	if ShutdownSignal(InlineRunner{Shutdown: parent}) != (<-chan struct{})(parent) {
		t.Fatal("InlineRunner must report its parent's shutdown signal")
	}
}

func TestTaskGroupBeginShutdownRefusesNewCriticalSectionsButNotTasks(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	leave, ok := group.EnterCritical()
	if !ok || group.CriticalSections() != 1 {
		t.Fatalf("critical section refused before shutdown (open = %d)", group.CriticalSections())
	}
	group.BeginShutdown()
	select {
	case <-ShutdownSignal(group):
	default:
		t.Fatal("BeginShutdown did not signal the tasks")
	}
	if _, ok := EnterCritical(group); ok {
		t.Fatal("critical section opened after shutdown began")
	}
	done := make(chan struct{})
	if !group.Go("follow-up of a draining request", func() { close(done) }) {
		t.Fatal("task refused before the group was sealed")
	}
	<-done
	leave()
	leave()
	if got := group.CriticalSections(); got != 0 {
		t.Fatalf("open critical sections = %d, want 0 after leaving twice", got)
	}
}

func TestTaskGroupDrainWaitsForACriticalSectionBeyondTheOrdinaryTimeout(t *testing.T) {
	t.Parallel()

	const ordinary = 30 * time.Millisecond
	group := NewTaskGroup(nil)
	leave, _ := group.EnterCritical()
	var finished atomic.Bool
	release := make(chan struct{})
	group.Go("transfer", func() {
		defer leave()
		<-release
		finished.Store(true)
	})
	time.AfterFunc(5*ordinary, func() { close(release) })
	if err := group.Drain(ordinary, time.Now().Add(30*time.Second)); err != nil {
		t.Fatalf("Drain returned error: %v", err)
	}
	if !finished.Load() {
		t.Fatal("Drain returned while the critical section was open")
	}
}

func TestTaskGroupDrainDoesNotWaitLongForOrdinaryTasks(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	release := make(chan struct{})
	defer close(release)
	group.Go("hung", func() { <-release })
	started := time.Now()
	err := group.Drain(20*time.Millisecond, time.Now().Add(time.Minute))
	if !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrCriticalUnfinished) {
		t.Fatalf("Drain error = %v, want the ordinary deadline", err)
	}
	if elapsed := time.Since(started); elapsed > 20*time.Second {
		t.Fatalf("Drain took %s without a critical section", elapsed)
	}
}

func TestTaskGroupDrainGivesUpAtTheCriticalDeadline(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	leave, _ := group.EnterCritical()
	release := make(chan struct{})
	defer close(release)
	group.Go("stuck transfer", func() {
		defer leave()
		<-release
	})
	if err := group.Drain(time.Minute, time.Now().Add(20*time.Millisecond)); !errors.Is(err, ErrCriticalUnfinished) {
		t.Fatalf("Drain error = %v, want ErrCriticalUnfinished", err)
	}
}

func TestEnterCriticalForRunnersWithoutTracking(t *testing.T) {
	t.Parallel()

	for _, runner := range []Runner{nil, InlineRunner{}, InlineRunner{Shutdown: make(chan struct{})}} {
		leave, ok := EnterCritical(runner)
		if !ok {
			t.Fatalf("critical section refused by %T without a shutdown", runner)
		}
		leave()
	}
	stopped := make(chan struct{})
	close(stopped)
	if _, ok := EnterCritical(InlineRunner{Shutdown: stopped}); ok {
		t.Fatal("critical section opened after the parent signalled shutdown")
	}
}

// Work that follows from an admitted task is taken on after the group was
// sealed, and the drain waits for it, but only while a task is still running.
func TestTaskGroupTakesFollowUpsWhileATaskRuns(t *testing.T) {
	t.Parallel()

	group := NewTaskGroup(nil)
	sealed, proceed := make(chan struct{}), make(chan struct{})
	var followed atomic.Bool
	group.Go("parent", func() {
		<-sealed
		if group.Go("ordinary", func() {}) {
			t.Error("a sealed group took an ordinary task")
		}
		if !GoFollowUp(group, "follow-up", func() { <-proceed; followed.Store(true) }) {
			t.Error("the follow-up of a running task was refused")
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := group.Shutdown(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown = %v, want the canceled context", err)
	}
	close(sealed)
	drained := make(chan error, 1)
	go func() { drained <- group.Shutdown(t.Context()) }()
	close(proceed)
	if err := <-drained; err != nil || !followed.Load() {
		t.Fatalf("Shutdown = %v, follow-up finished = %v", err, followed.Load())
	}
	if GoFollowUp(group, "late", func() {}) {
		t.Fatal("a drained group took a follow-up")
	}
}

func TestGoFollowUpUsesPlainRunners(t *testing.T) {
	t.Parallel()

	ran := false
	if !GoFollowUp(InlineRunner{}, "inline", func() { ran = true }) || !ran {
		t.Fatal("inline runner did not run the task")
	}
	done := make(chan struct{})
	if !GoFollowUp(nil, "untracked", func() { close(done) }) {
		t.Fatal("untracked task refused")
	}
	<-done
	if GoFollowUp(nil, "nothing", nil) {
		t.Fatal("nil task accepted")
	}
}
