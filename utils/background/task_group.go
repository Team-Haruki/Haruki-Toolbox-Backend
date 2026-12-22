package background

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"
)

// Runner accepts asynchronous work. A false return means the task was not
// started, normally because the process is already draining background work.
type Runner interface {
	Go(name string, task func()) bool
}

// ShutdownNotifier is implemented by runners that can tell long-lived tasks,
// such as a retry loop waiting out a backoff, that shutdown has started. The
// returned channel is closed once shutdown begins; a nil channel means shutdown
// is never signalled.
type ShutdownNotifier interface {
	ShuttingDown() <-chan struct{}
}

// ShutdownSignal returns runner's shutdown channel, or nil when runner cannot
// signal shutdown. Receiving from a nil channel blocks forever, so callers can
// select on the result unconditionally.
func ShutdownSignal(runner Runner) <-chan struct{} {
	if notifier, ok := runner.(ShutdownNotifier); ok {
		return notifier.ShuttingDown()
	}
	return nil
}

// CriticalRunner is implemented by runners that can hold up the end of the
// process for work that must not be cut off once it has begun, such as the
// steps that follow an irreversible call to another service.
type CriticalRunner interface {
	// EnterCritical marks the calling task as past a point of no return until
	// leave is called. ok is false once shutdown has started: the caller must
	// then not begin the irreversible work. leave may be called repeatedly.
	EnterCritical() (leave func(), ok bool)
}

// EnterCritical enters a critical section on runner. A runner that cannot
// track critical sections still refuses them after it signalled shutdown.
func EnterCritical(runner Runner) (leave func(), ok bool) {
	if critical, supported := runner.(CriticalRunner); supported {
		return critical.EnterCritical()
	}
	select {
	case <-ShutdownSignal(runner):
		return func() {}, false
	default:
		return func() {}, true
	}
}

// ErrCriticalUnfinished is returned by Drain when a critical section was still
// running at its deadline.
var ErrCriticalUnfinished = errors.New("critical background work did not finish in time")

// FollowUpRunner is implemented by runners that still take on work which follows
// from their running tasks when they no longer accept anything else.
type FollowUpRunner interface {
	// GoFollowUp is Go, except that it also succeeds during a shutdown for as
	// long as an admitted task is running.
	GoFollowUp(name string, task func()) bool
}

// GoFollowUp starts task on runner, as a follow-up where runner knows them. A nil
// runner runs it untracked. A task that must not outlive the group's limits is
// still bound by them: the wait of a shutdown does not become longer.
func GoFollowUp(runner Runner, name string, task func()) bool {
	if task == nil {
		return false
	}
	if runner == nil {
		go Guard("background task "+name, task)
		return true
	}
	if followUps, ok := runner.(FollowUpRunner); ok {
		return followUps.GoFollowUp(name, task)
	}
	return runner.Go(name, task)
}

// PanicHandler observes a panic recovered at a task boundary. It runs on the
// panicking goroutine, so debug.Stack() inside it still shows where the panic
// was raised.
type PanicHandler func(name string, recovered any)

// TaskGroup tracks process-owned background work without the Add/Wait race of
// a WaitGroup shared between request handlers and shutdown. Admission, sealing,
// and the active count all change under one mutex; once Shutdown seals the
// group, only a follow-up of a task that is still running can increment that
// count, so it never leaves zero again.
type TaskGroup struct {
	mu        sync.Mutex
	accepting bool
	active    int
	drained   chan struct{}

	// stopping is set, and shuttingDown closed, by BeginShutdown.
	stopping     bool
	shuttingDown chan struct{}

	// critical counts the open critical sections; criticalIdle is closed while
	// there are none. Admission and the count change under mu, so no section
	// can open after BeginShutdown returned.
	critical     int
	criticalIdle chan struct{}

	panicHandler PanicHandler
}

// NewTaskGroup returns an accepting, empty task group.
func NewTaskGroup(panicHandler PanicHandler) *TaskGroup {
	drained := make(chan struct{})
	close(drained)
	criticalIdle := make(chan struct{})
	close(criticalIdle)
	return &TaskGroup{
		accepting:    true,
		drained:      drained,
		shuttingDown: make(chan struct{}),
		criticalIdle: criticalIdle,
		panicHandler: panicHandler,
	}
}

// Go starts task when the group is still accepting work. The task is counted
// before its goroutine is created, so a concurrent Shutdown cannot miss it.
func (g *TaskGroup) Go(name string, task func()) bool {
	return g.start(name, task, false)
}

// GoFollowUp implements FollowUpRunner. A sealed group whose tasks have all
// finished refuses it: its shutdown is over.
func (g *TaskGroup) GoFollowUp(name string, task func()) bool {
	return g.start(name, task, true)
}

func (g *TaskGroup) start(name string, task func(), followUp bool) bool {
	if g == nil || task == nil {
		return false
	}

	g.mu.Lock()
	if !g.accepting && (!followUp || g.active == 0) {
		g.mu.Unlock()
		return false
	}
	if g.active == 0 {
		g.drained = make(chan struct{})
	}
	g.active++
	g.mu.Unlock()

	go g.run(name, task)
	return true
}

func (g *TaskGroup) run(name string, task func()) {
	defer g.taskDone()
	if g.panicHandler != nil {
		defer func() {
			if recovered := recover(); recovered != nil {
				g.panicHandler(name, recovered)
			}
		}()
	}
	// With no handler installed, do not recover: a panic keeps normal Go
	// semantics instead of being silently swallowed. Production injects a
	// process logger as its handler.
	task()
}

func (g *TaskGroup) taskDone() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.active--
	if g.active == 0 {
		close(g.drained)
	}
}

// EnterCritical implements CriticalRunner. Drain waits for open sections much
// longer than for ordinary tasks.
func (g *TaskGroup) EnterCritical() (leave func(), ok bool) {
	if g == nil {
		return func() {}, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopping {
		return func() {}, false
	}
	if g.critical == 0 {
		g.criticalIdle = make(chan struct{})
	}
	g.critical++
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.critical--
		if g.critical == 0 {
			close(g.criticalIdle)
		}
	}), true
}

// Active returns how many tasks are running.
func (g *TaskGroup) Active() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// CriticalSections returns how many critical sections are open.
func (g *TaskGroup) CriticalSections() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.critical
}

// BeginShutdown tells tasks that the process is stopping and refuses new
// critical sections. The group still accepts tasks, because requests that are
// being drained may hand over follow-up work; Shutdown and Drain seal it.
func (g *TaskGroup) BeginShutdown() {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.beginShutdownLocked()
}

func (g *TaskGroup) beginShutdownLocked() {
	if g.stopping {
		return
	}
	g.stopping = true
	if g.shuttingDown != nil {
		close(g.shuttingDown)
	}
}

func (g *TaskGroup) seal() (drained, criticalIdle <-chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.beginShutdownLocked()
	g.accepting = false
	return g.drained, g.criticalIdle
}

// Shutdown atomically stops admission and waits for every task admitted before
// that point. It is safe to call repeatedly; after a timeout, a later call may
// continue waiting on the same sealed group.
func (g *TaskGroup) Shutdown(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if ctx == nil {
		return fmt.Errorf("background task shutdown context is nil")
	}

	drained, _ := g.seal()
	select {
	case <-drained:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Drain is Shutdown with two limits. While a critical section is open it waits
// until criticalDeadline; from the moment none is open (at once, in the usual
// case) the remaining tasks get timeout. An ordinary task that hangs therefore
// never holds up a restart for longer than timeout.
func (g *TaskGroup) Drain(timeout time.Duration, criticalDeadline time.Time) error {
	if g == nil {
		return nil
	}
	_, criticalIdle := g.seal()
	select {
	case <-criticalIdle:
	default:
		timer := time.NewTimer(time.Until(criticalDeadline))
		defer timer.Stop()
		select {
		case <-criticalIdle:
		case <-timer.C:
			return fmt.Errorf("%w: %w", ErrCriticalUnfinished, context.DeadlineExceeded)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return g.Shutdown(ctx)
}

// ShuttingDown returns a channel that is closed when shutdown begins, so
// admitted tasks that wait (for example between retries) can stop early
// instead of holding up the drain.
func (g *TaskGroup) ShuttingDown() <-chan struct{} {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.shuttingDown
}

// InlineRunner runs accepted work in the caller. It is used by an already
// tracked parent task when all of its follow-up work must remain inside that
// parent's lifetime instead of attempting admission after shutdown has sealed
// the application task group.
type InlineRunner struct {
	// Shutdown, when set, is reported by ShuttingDown so inline work can
	// observe the parent's shutdown (see ShutdownSignal).
	Shutdown <-chan struct{}
}

// ShuttingDown returns the parent's shutdown channel, or nil when unset.
func (r InlineRunner) ShuttingDown() <-chan struct{} {
	return r.Shutdown
}

func (InlineRunner) Go(_ string, task func()) bool {
	if task == nil {
		return false
	}
	task()
	return true
}
