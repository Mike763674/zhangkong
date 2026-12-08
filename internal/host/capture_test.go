//go:build windows

package host

import (
	"testing"
	"time"
)

// Where Desktop Duplication has never worked, two failed starts turn it
// off, for longer each time.
func TestDDANeverWorked(t *testing.T) {
	var d ddaHealth
	t0 := time.Now()
	if rest := d.failedStart(t0); rest != 0 {
		t.Fatalf("off after one failed start (%v)", rest)
	}
	if rest := d.failedStart(t0.Add(300 * time.Millisecond)); rest != ddaRest {
		t.Fatalf("after two failed starts: off for %v, want %v", rest, ddaRest)
	}
	if d.allowed(t0.Add(time.Minute)) {
		t.Fatal("allowed while it rests")
	}
	t1 := t0.Add(ddaRest + time.Second)
	if !d.allowed(t1) {
		t.Fatal("not allowed after the rest")
	}
	d.failedStart(t1)
	if rest := d.failedStart(t1.Add(300 * time.Millisecond)); rest != 2*ddaRest {
		t.Fatalf("the second time: off for %v, want %v", rest, 2*ddaRest)
	}
}

// Where it has worked, failed starts are taken for passing (the display is
// being set up): only when they go on for ddaGiveUp is it turned off.
func TestDDAFailsForAMoment(t *testing.T) {
	var d ddaHealth
	d.works()
	t0 := time.Now()
	for _, at := range []time.Duration{0, 250 * time.Millisecond, 650 * time.Millisecond, 1300 * time.Millisecond, 2550 * time.Millisecond} {
		if rest := d.failedStart(t0.Add(at)); rest != 0 {
			t.Fatalf("off %v after the first failed start (%v)", at, rest)
		}
	}
	d.works() // the display settled
	if !d.allowed(t0.Add(3 * time.Second)) {
		t.Fatal("not allowed although it works again")
	}

	// It keeps failing: off after ddaGiveUp.
	t1 := t0.Add(time.Minute)
	var rest time.Duration
	var at time.Duration
	for at = 0; rest == 0 && at < 20*time.Second; at += 500 * time.Millisecond {
		rest = d.failedStart(t1.Add(at))
	}
	if rest != ddaRest {
		t.Fatalf("off for %v, want %v", rest, ddaRest)
	}
	if got := at - 500*time.Millisecond; got < ddaGiveUp || got > ddaGiveUp+time.Second {
		t.Fatalf("given up after %v, want about %v", got, ddaGiveUp)
	}

	// Failed starts far apart do not add up.
	d = ddaHealth{}
	d.works()
	t2 := t0.Add(time.Hour)
	d.failedStart(t2)
	if rest := d.failedStart(t2.Add(ddaForget + ddaGiveUp)); rest != 0 {
		t.Fatalf("two failed starts %v apart turned it off", ddaForget+ddaGiveUp)
	}
}
