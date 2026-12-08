//go:build windows

package win

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// These tests run comWorker without COM (no start hook sets it up); the
// object a thread's jobs get is the thread's id, and its stop hook says
// which thread ended.

func testWorker(stuck time.Duration, most int) (*comWorker, chan uintptr) {
	stops := make(chan uintptr, 8)
	w := &comWorker{
		name:  "test",
		stuck: stuck,
		most:  most,
		open:  func() uintptr { return uintptr(windows.GetCurrentThreadId()) },
		stop:  func(obj uintptr) { stops <- obj },
		jobs:  make(chan *comJob),
	}
	return w, stops
}

// within runs fn in a goroutine and reports whether it returned in d.
func within(d time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() {
		fn()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// block starts a job that waits for release (untimed, in a goroutine) and
// returns once it runs, with its thread; ended is closed when its call
// returns.
func block(t *testing.T, w *comWorker) (thread uintptr, release func(), ended chan struct{}) {
	t.Helper()
	running := make(chan uintptr)
	free := make(chan struct{})
	ended = make(chan struct{})
	go func() {
		w.call(0, func(obj uintptr) {
			running <- obj
			<-free
		})
		close(ended)
	}()
	select {
	case thread = <-running:
	case <-time.After(5 * time.Second):
		t.Fatal("the job did not start")
	}
	return thread, func() { close(free) }, ended
}

func TestCOMWorkerRunsJobsInOrderOnOneThread(t *testing.T) {
	w, _ := testWorker(0, 0)
	var order []int
	var threads []uintptr
	for i := 0; i < 20; i++ {
		if !w.call(0, func(obj uintptr) {
			order = append(order, i)
			threads = append(threads, obj)
		}) {
			t.Fatal("an untimed call did not finish")
		}
	}
	for i := range order {
		if order[i] != i || threads[i] != threads[0] {
			t.Fatalf("job %d ran as %d on thread %d (the first on %d)", i, order[i], threads[i], threads[0])
		}
	}
	if threads[0] == uintptr(windows.GetCurrentThreadId()) {
		t.Error("the jobs ran on the caller's thread")
	}
}

// A timed call to a busy worker gives up, and its job is not run later.
func TestCOMWorkerTimedCallToBusyWorker(t *testing.T) {
	w, _ := testWorker(0, 0) // never gives up on a thread
	_, release, _ := block(t, w)
	var ran atomic.Bool
	t0 := time.Now()
	if w.call(150*time.Millisecond, func(uintptr) { ran.Store(true) }) {
		t.Fatal("a call to a busy worker finished")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("the call waited %v", d)
	}
	release()
	if !w.call(0, func(uintptr) {}) {
		t.Fatal("an untimed call did not finish")
	}
	if ran.Load() {
		t.Error("the job given up on ran after all")
	}
}

// On a worker that never gives up on a thread (deskCOM), a caller that
// stops waiting (onCOMWithin) before its job began takes the job out of
// the queue: the jobs queued behind it run when the thread is free, in
// their order, and it never runs.
func TestCOMWorkerTimedCallKeepsOrder(t *testing.T) {
	w, _ := testWorker(0, 0)
	_, release, _ := block(t, w)
	var mu sync.Mutex
	var ran []string
	job := func(name string) func(uintptr) {
		return func(uintptr) {
			mu.Lock()
			ran = append(ran, name)
			mu.Unlock()
		}
	}
	queue := func(name string, wait time.Duration) chan bool {
		ok := make(chan bool, 1)
		go func() { ok <- w.call(wait, job(name)) }()
		time.Sleep(50 * time.Millisecond) // queued before the next one
		return ok
	}
	fit := queue("fit", 0)
	gaveUp := queue("snapshot", 100*time.Millisecond)
	restore := queue("restore", 0)
	select {
	case ok := <-gaveUp:
		if ok {
			t.Fatal("a call behind a busy thread finished")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a timed call did not return")
	}
	release()
	for _, ok := range []chan bool{fit, restore} {
		select {
		case <-ok:
		case <-time.After(5 * time.Second):
			t.Fatal("a queued call did not finish")
		}
	}
	// The snapshot was queued between the two: had it run, it would have
	// run before the restore ended.
	mu.Lock()
	defer mu.Unlock()
	if len(ran) != 2 || ran[0] != "fit" || ran[1] != "restore" {
		t.Errorf("ran %v, not [fit restore]", ran)
	}
}

// A timed call whose job runs too long returns at its time; the job runs
// to its end, and the worker goes on after it.
func TestCOMWorkerTimedCallToSlowJob(t *testing.T) {
	w, _ := testWorker(0, 0)
	var finished atomic.Bool
	t0 := time.Now()
	if w.call(50*time.Millisecond, func(uintptr) {
		time.Sleep(400 * time.Millisecond)
		finished.Store(true)
	}) {
		t.Fatal("the slow job counted as finished in time")
	}
	if d := time.Since(t0); d >= 400*time.Millisecond {
		t.Errorf("the call returned after %v, with its job", d)
	}
	if !w.call(0, func(uintptr) {}) {
		t.Fatal("an untimed call did not finish")
	}
	if !finished.Load() {
		t.Error("the next job ran before the slow one ended")
	}
}

// A job that does not return costs its thread: a new one takes the work
// after it, and the old one ends when the job returns, with its object.
func TestCOMWorkerGivesUpOnStuckThread(t *testing.T) {
	w, stops := testWorker(50*time.Millisecond, 4)
	first, release, ended := block(t, w)
	var second uintptr
	if !within(5*time.Second, func() { w.call(0, func(obj uintptr) { second = obj }) }) {
		t.Fatal("no new thread took the work after a stuck job")
	}
	if second == 0 || second == first {
		t.Fatalf("the next job ran on thread %d, the stuck one on %d", second, first)
	}
	release()
	select {
	case <-ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the stuck job's call did not return once it did")
	}
	select {
	case obj := <-stops:
		if obj != first {
			t.Errorf("thread %d ended, not %d", obj, first)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the thread given up on did not end")
	}
	var third uintptr
	w.call(0, func(obj uintptr) { third = obj })
	if third != second {
		t.Errorf("the work went on on thread %d, not %d", third, second)
	}
	w.mu.Lock()
	lost := w.lost
	w.mu.Unlock()
	if lost != 0 {
		t.Errorf("%d threads given up on still counted", lost)
	}
}

// With most threads given up on already the worker waits, and goes on as
// soon as one of them ends.
func TestCOMWorkerWaitsWithMostThreadsGivenUpOn(t *testing.T) {
	w, stops := testWorker(50*time.Millisecond, 1)
	a, releaseA, _ := block(t, w)
	b, releaseB, _ := block(t, w) // on a new thread, once a's is given up on
	defer releaseB()
	if b == a {
		t.Fatal("the second job ran on the stuck thread")
	}
	time.Sleep(200 * time.Millisecond) // past the time to give up on b's thread too
	if w.call(150*time.Millisecond, func(uintptr) {}) {
		t.Fatal("a third thread was started")
	}
	releaseA()
	select {
	case obj := <-stops:
		if obj != a {
			t.Errorf("thread %d ended, not %d", obj, a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the first thread given up on did not end")
	}
	var c uintptr
	if !within(5*time.Second, func() { w.call(0, func(obj uintptr) { c = obj }) }) {
		t.Fatal("the worker did not go on once a thread given up on ended")
	}
	// (Not compared with a: Windows may give an ended thread's id to a new one.)
	if c == 0 || c == b {
		t.Errorf("the job ran on thread %d, b's stuck one on %d", c, b)
	}
}

// The object is made on the worker's thread before a job, again while it
// is 0; a job that panics still counts as done, and the worker goes on.
func TestCOMWorkerObjectAndPanic(t *testing.T) {
	opens := 0
	w := &comWorker{name: "test", jobs: make(chan *comJob), open: func() uintptr {
		opens++
		if opens < 2 {
			return 0
		}
		return 7
	}}
	var got []uintptr
	for i := 0; i < 3; i++ {
		w.call(0, func(obj uintptr) { got = append(got, obj) })
	}
	if len(got) != 3 || got[0] != 0 || got[1] != 7 || got[2] != 7 || opens != 2 {
		t.Fatalf("jobs got %v after %d tries to make the object", got, opens)
	}
	if !w.call(0, func(uintptr) { panic("job") }) {
		t.Fatal("a job that panicked did not count as done")
	}
	var after uintptr
	if !within(5*time.Second, func() { w.call(0, func(obj uintptr) { after = obj }) }) || after != 7 {
		t.Fatalf("after a panic: %d", after)
	}
}

// comCall's arguments are often the addresses of the caller's variables
// (results), as uintptrs. Unless those variables are on the heap, a stack
// that grows inside comCall moves them and the results go to the old stack
// (they were lost so, before comCall had uintptrescapes). Here a "method"
// that writes a result is called at many stack depths, so that the stack
// grows in comCall at some of them: FileTimeToSystemTime, which takes the
// object's first 8 bytes (its vtable's address) for a FILETIME of some day
// in 1601.
func TestComCallResultsSurviveStackGrowth(t *testing.T) {
	proc := windows.NewLazySystemDLL("kernel32.dll").NewProc("FileTimeToSystemTime")
	if err := proc.Find(); err != nil {
		t.Skip(err)
	}
	fakeVtbl[3] = proc.Addr()
	obj := uintptr(unsafe.Pointer(&fakeObj))
	type systemTime struct{ Year, Month, DayOfWeek, Day, Hour, Minute, Second, Milliseconds uint16 }
	lost := 0
	for n := 0; n < 320; n++ {
		for m := 0; m < 4; m++ {
			ok := make(chan bool)
			go wide(n, func() {
				narrow(m, func() {
					var st systemTime
					r := comCall(obj, 3, uintptr(unsafe.Pointer(&st)))
					ok <- r != 0 && st.Year == 1601
				})
			})
			if !<-ok {
				lost++
			}
		}
	}
	if lost > 0 {
		t.Errorf("results lost at %d of %d stack depths", lost, 320*4)
	}
}

var (
	fakeVtbl [64]uintptr
	fakeObj  = struct{ vtbl *[64]uintptr }{&fakeVtbl}
)

// wide calls f n frames of some 100 bytes down the stack, narrow m small
// frames down: together they put comCall at many places in a stack.
//
//go:noinline
func wide(n int, f func()) uintptr {
	var pad [8]uintptr
	pad[n%8] = uintptr(n)
	if n > 0 {
		return wide(n-1, f) + pad[n%8]
	}
	f()
	return pad[0]
}

//go:noinline
func narrow(m int, f func()) {
	if m > 0 {
		narrow(m-1, f)
		return
	}
	f()
}
