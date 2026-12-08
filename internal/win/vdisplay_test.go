//go:build windows

package win

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Each size is written once, with its higher refresh rate as its own: High
// by default, 90 Hz for the sizes a phone with a 90 Hz screen asked for.
func TestDisplayRates(t *testing.T) {
	dir := t.TempDir()
	v := &VirtualDisplay{High: 120, ModesFile: filepath.Join(dir, "modes.json"), NoHighFile: filepath.Join(dir, "no-high-rate")}
	v.modes = [][2]int{{1100, 2300}, {2300, 1100}, {2200, 3000}, {3000, 2200}, {3840, 2160}}
	v.rates = map[[2]int]int{}
	if v.setRate(1100, 2300, 120) {
		t.Error("120 Hz for a size that has it by default changed something")
	}
	if !v.setRate(2200, 3000, 90) {
		t.Error("90 Hz for a size changed nothing")
	}
	if v.setRate(3000, 2200, 90) {
		t.Error("the same size turned was not set along with it")
	}
	xml := string(v.settings())
	for _, want := range []string{
		"<g_refresh_rate>60</g_refresh_rate></global>",
		"<width>1100</width><height>2300</height><refresh_rate>120</refresh_rate>",
		"<width>2200</width><height>3000</height><refresh_rate>90</refresh_rate>",
		"<width>3000</width><height>2200</height><refresh_rate>90</refresh_rate>",
		"<width>3840</width><height>2160</height><refresh_rate>120</refresh_rate>",
	} {
		if !strings.Contains(xml, want) {
			t.Errorf("%q is missing in the settings", want)
		}
	}
	if strings.Count(xml, "<g_refresh_rate>") != 1 || strings.Count(xml, "<resolution>") != len(v.modes) {
		t.Errorf("one global rate and one entry a size, got\n%s", xml)
	}
	// Remembered across a restart, and gone again when the phone asks for High.
	v.saveRates()
	v2 := &VirtualDisplay{High: 120, ModesFile: v.ModesFile}
	v2.loadRates()
	if v2.rateOf([2]int{2200, 3000}) != 90 || v2.rateOf([2]int{1100, 2300}) != 120 {
		t.Errorf("rates after a restart: %v", v2.rates)
	}
	if !v2.setRate(2200, 3000, 120) || len(v2.rates) != 0 {
		t.Errorf("back to 120 Hz: %v", v2.rates)
	}
	// Without a higher rate everything is 60 Hz.
	v3 := &VirtualDisplay{ModesFile: v.ModesFile}
	v3.modes = v.modes
	v3.loadRates()
	if v3.setRate(2200, 3000, 90) || strings.Contains(string(v3.settings()), "<refresh_rate>90") || strings.Contains(string(v3.settings()), "<refresh_rate>120") {
		t.Error("a display without a higher rate offers one")
	}
}

// The driver not taking the higher refresh rate leaves it off for a day the
// first time, a week the second time in a row, a month after that; the
// latest time counts.
func TestNoHighUntil(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	for _, c := range []struct {
		times []time.Time
		want  time.Time
	}{
		{[]time.Time{t0}, t0.Add(day)},
		{[]time.Time{t0.Add(-3 * day), t0}, t0.Add(7 * day)},
		{[]time.Time{t0, t0.Add(-3 * day)}, t0.Add(7 * day)},
		{[]time.Time{t0.Add(-40 * day), t0.Add(-20 * day), t0}, t0.Add(30 * day)},
	} {
		if got := noHighUntil(c.times); !got.Equal(c.want) {
			t.Errorf("%v: until %v, want %v", c.times, got, c.want)
		}
	}
	// The file: one RFC 3339 time a line; one without any counts once,
	// when it was written.
	written := t0.Add(-time.Hour)
	if got := noHighTimes([]byte("2026-12-05T02:00:00+02:00\n"), written); len(got) != 1 || !got[0].Equal(time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a file as hosts before wrote it: %v", got)
	}
	if got := noHighTimes([]byte("2026-12-05T08:00:00Z\r\nnot a time\n2026-12-06T08:00:00Z\n"), written); len(got) != 2 {
		t.Errorf("two times and a bad line: %v", got)
	}
	for _, b := range []string{"", "\n", "garbage"} {
		if got := noHighTimes([]byte(b), written); len(got) != 1 || !got[0].Equal(written) {
			t.Errorf("%q: %v, want the time it was written", b, got)
		}
	}
}

// What NoHighFile does to High, how it is written, and that it goes once
// the driver takes the higher rate again.
func TestNoHighFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "no-high-rate")
	v := &VirtualDisplay{High: 120, NoHighFile: file, Logf: t.Logf}
	if v.high() != 120 || v.highDue() {
		t.Fatalf("no file: high %d, due %v", v.high(), v.highDue())
	}
	v.noteNoHigh(120)
	if v.high() != 0 || v.highDue() {
		t.Fatalf("right after the driver did not take it: high %d, due %v", v.high(), v.highDue())
	}
	// A day later it is due to be tried again, by a phone that connects; it
	// stays off till then.
	old := time.Now().Add(-25 * time.Hour).Format(time.RFC3339)
	if err := os.WriteFile(file, []byte(old+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v.high() != 0 || !v.highDue() {
		t.Errorf("a day after it was not taken once: high %d, due %v", v.high(), v.highDue())
	}
	v.retry = true
	if v.high() != 120 {
		t.Error("tried again, and not at the higher rate")
	}
	v.retry = false
	// Not taken again: a week now, and at most three times are kept.
	v.noteNoHigh(120)
	if got := v.noHigh(); len(got) != 2 || v.high() != 0 || v.highDue() {
		t.Errorf("not taken twice: %v, high %d, due %v", got, v.high(), v.highDue())
	}
	v.noteNoHigh(120)
	v.noteNoHigh(120)
	if got := v.noHigh(); len(got) != 3 || noHighUntil(got).Before(time.Now().Add(29*24*time.Hour)) {
		t.Errorf("not taken four times: %v", got)
	}
	// A file made by hand, without a time in it, counts from when it was made.
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if v.high() != 0 || v.highDue() {
		t.Error("an empty file made just now does not count")
	}
	// Taken again: the file goes, and the higher rate stays.
	v.clearNoHigh(120)
	if _, err := os.Stat(file); !os.IsNotExist(err) || v.high() != 120 {
		t.Errorf("after the driver took the higher rate again: %v, high %d", err, v.high())
	}
	// Without a file to note it in, the higher rate is off for good.
	v2 := &VirtualDisplay{High: 120, Logf: t.Logf}
	v2.noteNoHigh(120)
	if v2.high() != 0 || v2.highDue() {
		t.Error("no file: the higher rate is still on")
	}
}

// How a reload with the higher rate is settled: only a driver that got it
// and did not come back with its modes, but then did at 60 Hz alone, is
// noted against it. Whatever went wrong, it stays off (no reload for it at
// every change of display) until a phone that asks for it connects, and
// for an hour at least where the driver could not be asked. The reload at
// 60 Hz alone asks the driver through its pipe again only where the settings
// with the higher rate did not get to it: where they did, it may still be on
// that reload, and its device is restarted.
func TestAfterHigh(t *testing.T) {
	file := filepath.Join(t.TempDir(), "no-high-rate")
	v := &VirtualDisplay{High: 120, NoHighFile: file, Logf: t.Logf}
	var restarts []bool // the reloads at 60 Hz alone: whether each restarted the device
	ok := func(restart bool) error { restarts = append(restarts, restart); return nil }
	failed := errors.New("no modes at 60 Hz either")
	fail := func(restart bool) error { restarts = append(restarts, restart); return failed }
	noted := func() bool { _, err := os.Stat(file); return err == nil }
	// alone checks the reloads at 60 Hz alone since it last did.
	alone := func(what string, want ...bool) {
		t.Helper()
		if fmt.Sprint(restarts) != fmt.Sprint(want) {
			t.Errorf("%s: reloads at 60 Hz alone restarting the device %v, want %v", what, restarts, want)
		}
		restarts = nil
	}

	// The pipe did not take the request: asked through it again.
	if err := v.afterHigh(120, errors.New("driver pipe: busy"), ok); err != nil {
		t.Fatal(err)
	}
	alone("the driver could not be asked", false)
	if noted() || v.high() != 0 || v.highDue() {
		t.Errorf("the driver could not be asked: noted %v, high %d, due %v", noted(), v.high(), v.highDue())
	}
	v.offUntil = time.Now().Add(-time.Second)
	if v.high() != 0 || !v.highDue() {
		t.Errorf("an hour later: high %d, due %v", v.high(), v.highDue())
	}
	// Taken: on again.
	if err := v.afterHigh(120, nil, fail); err != nil || v.high() != 120 || v.highDue() {
		t.Errorf("taken: %v, high %d, due %v", err, v.high(), v.highDue())
	}
	alone("taken")
	// Not taken, and 60 Hz alone did not work either.
	if err := v.afterHigh(120, noModesError("no modes after 3 reload request(s)"), fail); err != failed {
		t.Errorf("60 Hz alone failed too, and the reload says %v", err)
	}
	alone("not taken", true)
	// The pipe took the first request, and not the next one at once: the
	// driver may still be on the first.
	if err := v.afterHigh(120, noModesError("no modes after 1 reload request(s), the next one not taken: driver pipe: busy"), fail); err != failed {
		t.Errorf("60 Hz alone failed too, and the reload says %v", err)
	}
	alone("the driver still on the request", true)
	if noted() || v.high() != 0 || !v.highDue() {
		t.Errorf("not taken at either rate: noted %v, high %d, due %v", noted(), v.high(), v.highDue())
	}
	// Not taken, but at 60 Hz alone: noted, a day before the next try.
	if err := v.afterHigh(120, fmt.Errorf("reload: %w", noModesError("virtual display did not come back with the new modes")), ok); err != nil {
		t.Fatal(err)
	}
	alone("not taken, then at 60 Hz alone", true)
	if got := v.noHigh(); len(got) != 1 || v.high() != 0 || v.highDue() {
		t.Errorf("not taken: noted %v, high %d, due %v", got, v.high(), v.highDue())
	}
	// The file deleted: tried again by the next phone that connects, not
	// on the next change of display.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if v.high() != 0 || !v.highDue() {
		t.Errorf("file deleted: high %d, due %v", v.high(), v.highDue())
	}
}

// Of the sizes a reload adds, only those not offered already can show that
// the driver took the new settings.
func TestUnoffered(t *testing.T) {
	offered := func(w, h int) bool { return w == 1080 && h == 2400 }
	got := unoffered([][2]int{{1080, 2400}, {2400, 1080}, {1080, 2340}}, offered)
	if len(got) != 2 || got[0] != [2]int{2400, 1080} || got[1] != [2]int{1080, 2340} {
		t.Errorf("not offered: %v", got)
	}
	if unoffered(nil, offered) != nil {
		t.Error("something out of nothing")
	}
}

// When a reload shows: by the modes needed where they were not offered
// before; else by a mode it adds, or, for the last request only, by the modes
// needed alone once it has had signWait.
func TestReloadShows(t *testing.T) {
	s := time.Second
	for _, c := range []struct {
		name                      string
		need, signs, signed, last bool
		waited                    time.Duration
		want                      bool
	}{
		{"nothing offered", false, true, true, true, 10 * s, false},
		{"the modes needed, new", true, false, false, false, 0, true},
		{"a sign", true, true, true, false, 0, true},
		{"no sign yet", true, true, false, false, 0, false},
		// Not the last request (the pipe did not take the next one at once:
		// the driver may still be on it), however long ago.
		{"no sign, not the last", true, true, false, false, 10 * s, false},
		{"no sign, the last, early", true, true, false, true, signWait - time.Millisecond, false},
		{"no sign, the last, after signWait", true, true, false, true, signWait, true},
		{"a sign without the modes needed", false, true, true, false, 0, false},
	} {
		if got := reloadShows(c.need, c.signs, c.signed, c.last, c.waited); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A reload asks the running driver through its pipe, but for one at 60 Hz
// alone after the driver got the higher rate and did not come back with its
// modes (it may still be on that reload: the monitor it brings would be taken
// for the new one), and where its monitor is not there: its device is
// restarted then. A device that is off is enabled.
func TestReloadVia(t *testing.T) {
	for _, c := range []struct {
		on, monitor, restart bool
		pipe                 bool
		why                  string // in the reason the device is restarted ("": not restarted)
	}{
		{true, true, false, true, ""},
		{true, true, true, false, "at the higher rate"},
		{true, false, false, false, "monitor is not there"},
		{true, false, true, false, "at the higher rate"},
		{false, false, false, false, ""},
		{false, false, true, false, ""},
	} {
		pipe, why := reloadVia(c.on, c.monitor, c.restart)
		if pipe != c.pipe || (why == "") != (c.why == "") || !strings.Contains(why, c.why) {
			t.Errorf("on %v, monitor %v, after the higher rate %v: pipe %v, restarted for %q; want pipe %v, restarted for %q",
				c.on, c.monitor, c.restart, pipe, why, c.pipe, c.why)
		}
	}
}

// The driver is asked through its pipe up to three times, 3 s each. Where
// the size needed is offered already, only a size the reload adds shows that
// it is done, or the size needed alone 3 s after the third request. Only the
// first request waits for the pipe. One made again while the driver is still
// on the one before, or has not made its pipe again since (see pipeWait), is
// not sent: the one before has 5 s more, 8 s in all, to show by a size the
// reload adds (the size needed alone says nothing, however long it is waited
// for), else the device is restarted (see reloadWith, and afterHigh for a
// reload at the higher rate), even where one made again might have done (the
// price askPipe names). And when the reload is taken for done, no request
// the driver took may still be on its way (but for the limit askPipe names):
// the monitor it brings would replace the one the phone's mode is set on.
func TestAskPipe(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	busy := errors.New("driver pipe: busy")
	gone := errors.New("driver pipe: not found")
	s, ms := time.Second, time.Millisecond
	const never = time.Hour
	// req is a request as the driver handles it: the driver is on it for
	// took from when it takes it (its pipe busy all along), and the monitor
	// it brings, with the new settings, comes lag after that (see askPipe);
	// unless it is dropped, and brings nothing (a request that went
	// unanswered, as on 2026-12-05). Requests beyond those a driver is given
	// take 0.5 s and bring the monitor.
	type req struct {
		took, lag time.Duration
		dropped   bool
	}
	drop := req{took: 100 * ms, dropped: true}
	// driver is the driver as askPipe sees it. before: it is on a request
	// from before the reload until then; gap: its pipe is gone that long
	// after each request (till it makes the next: between two, or while it
	// is started again, see pipeWait); noPipe: it serves none. needNew: the
	// sizes needed were not offered before (they show the reload; where they
	// were, only the sizes it adds do, see reloadWith); noSign: its monitor
	// leaves out the sizes the reload adds.
	type driver struct {
		reqs            []req
		before, gap     time.Duration
		noPipe          bool
		needNew, noSign bool
	}
	type result struct {
		tries    int
		reloaded bool
		err      error
		took     time.Duration // when askPipe is done
		onWay    []int         // the requests taken that the driver is still on then, or whose monitor is still to come
	}
	run := func(d driver) result {
		now := t0
		since := func() time.Duration { return now.Sub(t0) }
		type taken struct {
			end, shows time.Duration // the driver done with it; its monitor there
			brings     bool
		}
		var got []taken
		// pipe says when the pipe takes a request made at a time, and what
		// it does with it till then: busy until the driver is done with the
		// last request, gone for gap after that.
		pipe := func(at time.Duration) (free time.Duration, err error) {
			if d.noPipe {
				return never, gone
			}
			end, on := d.before, d.before > 0
			if n := len(got); n > 0 {
				end, on = got[n-1].end, true
			}
			switch {
			case on && at < end:
				return end + d.gap, busy
			case on && at < end+d.gap:
				return end + d.gap, gone
			}
			return at, nil
		}
		ask := func(wait time.Duration) error { // as ReloadVDD
			if free, err := pipe(since()); err != nil {
				if free > since()+wait {
					now = now.Add(wait) // waited for the pipe in vain
					_, err = pipe(since())
					return err
				}
				now = t0.Add(free)
			}
			r := req{took: 500 * ms}
			if n := len(got); n < len(d.reqs) {
				r = d.reqs[n]
			}
			end := since() + r.took
			got = append(got, taken{end, end + r.lag, !r.dropped})
			return nil
		}
		arrived := func() bool { // the monitor with the new settings is there
			for _, r := range got {
				if r.brings && r.shows <= since() {
					return true
				}
			}
			return false
		}
		shown := func(asked time.Time, last bool) bool {
			signs := !d.needNew
			return reloadShows(signs || arrived(), signs, signs && !d.noSign && arrived(), last, now.Sub(asked))
		}
		wait := func(cond func() bool, limit time.Duration) bool { // as pollFor
			deadline := now.Add(limit)
			for now.Before(deadline) {
				if cond() {
					return true
				}
				now = now.Add(150 * time.Millisecond)
			}
			return cond()
		}
		tries, reloaded, err := askPipe(ask, shown, wait, func() time.Time { return now })
		res := result{tries: tries, reloaded: reloaded, err: err, took: since()}
		for i, r := range got {
			if r.end > since() || r.brings && r.shows > since() {
				res.onWay = append(res.onWay, i+1)
			}
		}
		return res
	}
	for _, c := range []struct {
		name     string
		d        driver
		tries    int
		reloaded bool
		err      error
		from, to time.Duration // when askPipe is done
		early    bool          // done while a request taken is on its way (a limit, see askPipe)
	}{
		{name: "answered", d: driver{reqs: []req{{took: s / 2}}}, tries: 1, reloaded: true, from: s / 2, to: s},
		{name: "answered with a new size", d: driver{reqs: []req{{took: 700 * ms}}, needNew: true}, tries: 1, reloaded: true, from: 700 * ms, to: s},
		{name: "answered to the second request", d: driver{reqs: []req{drop, {took: s}}}, tries: 2, reloaded: true, from: 4 * s, to: 5 * s},
		// The sizes added never come (the driver may leave a size out): the
		// sizes needed do after the third request's signWait.
		{name: "never a sign", d: driver{noSign: true}, tries: 3, reloaded: true, from: 9 * s, to: 9 * s},
		{name: "nothing at all", d: driver{reqs: []req{drop, drop, drop}, needNew: true}, tries: 3, from: 9 * s, to: 9 * s},
		// The first request waits up to pipeWait for a pipe that is busy (a
		// request from before the reload) or not there.
		{name: "pipe busy from before", d: driver{before: 10 * s}, err: busy, from: 2 * s, to: 2 * s},
		{name: "pipe free in time", d: driver{before: s}, tries: 1, reloaded: true, from: 1500 * ms, to: 2 * s},
		{name: "no pipe", d: driver{noPipe: true}, err: gone, from: 2 * s, to: 2 * s},
		// The driver still on the first request when it would be made again
		// (at 3 s): that one is not sent, and the first has 5 s more to show,
		// by a size it adds (where the size needed was there before).
		{name: "driver still on it", d: driver{reqs: []req{{took: 6500 * ms}}}, tries: 1, reloaded: true, err: busy, from: 6500 * ms, to: 7 * s},
		{name: "driver still on it, the new size comes", d: driver{reqs: []req{{took: 6500 * ms}}, needNew: true}, tries: 1, reloaded: true, err: busy, from: 6500 * ms, to: 7 * s},
		// Stuck on the first request for 10 s, with the size needed offered
		// all along (by the monitor it is about to replace): not done at 8 s,
		// and the device is restarted.
		{name: "driver stuck for 10 s", d: driver{reqs: []req{{took: 10 * s}}}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		{name: "driver still on it, never a sign", d: driver{reqs: []req{{took: 6500 * ms}}, noSign: true}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		{name: "driver still on it, nothing at all", d: driver{reqs: []req{{took: never}}, needNew: true}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		{name: "driver stuck on the second", d: driver{reqs: []req{drop, {took: never}}}, tries: 2, err: busy, from: 11 * s, to: 11200 * ms},
		{name: "driver still on the second, then a sign", d: driver{reqs: []req{drop, {took: 7 * s}}}, tries: 2, reloaded: true, err: busy, from: 10 * s, to: 10500 * ms},
		// The first request takes that long, the driver's pipe busy all
		// along; those made after it take 0.5 s.
		{name: "first takes 0.5 s", d: driver{reqs: []req{{took: 500 * ms}}}, tries: 1, reloaded: true, from: 500 * ms, to: 650 * ms},
		{name: "first takes 2.5 s", d: driver{reqs: []req{{took: 2500 * ms}}}, tries: 1, reloaded: true, from: 2500 * ms, to: 2650 * ms},
		{name: "first takes 3.5 s", d: driver{reqs: []req{{took: 3500 * ms}}}, tries: 1, reloaded: true, err: busy, from: 3500 * ms, to: 3650 * ms},
		{name: "first takes 4.5 s", d: driver{reqs: []req{{took: 4500 * ms}}}, tries: 1, reloaded: true, err: busy, from: 4500 * ms, to: 4650 * ms},
		{name: "first takes 5 s", d: driver{reqs: []req{{took: 5 * s}}}, tries: 1, reloaded: true, err: busy, from: 5 * s, to: 5150 * ms},
		{name: "first takes 6 s", d: driver{reqs: []req{{took: 6 * s}}}, tries: 1, reloaded: true, err: busy, from: 6 * s, to: 6150 * ms},
		{name: "first takes 7.5 s", d: driver{reqs: []req{{took: 7500 * ms}}}, tries: 1, reloaded: true, err: busy, from: 7500 * ms, to: 7650 * ms},
		{name: "first takes 8.5 s", d: driver{reqs: []req{{took: 8500 * ms}}}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		{name: "dropped, then 2 s", d: driver{reqs: []req{drop, {took: 2 * s}}}, tries: 2, reloaded: true, from: 5 * s, to: 5150 * ms},
		{name: "dropped, then 3.5 s", d: driver{reqs: []req{drop, {took: 3500 * ms}}}, tries: 2, reloaded: true, err: busy, from: 6500 * ms, to: 6650 * ms},
		{name: "dropped, then 4.5 s", d: driver{reqs: []req{drop, {took: 4500 * ms}}}, tries: 2, reloaded: true, err: busy, from: 7500 * ms, to: 7650 * ms},
		{name: "dropped twice", d: driver{reqs: []req{drop, drop}}, tries: 3, reloaded: true, from: 6500 * ms, to: 6650 * ms},
		// The price (see askPipe): the driver still on the first request when
		// one would be made again (at 3 s), and the first then brings no sign:
		// the device is restarted at 8 s, where one made again once the pipe
		// took it might have done.
		{name: "first takes 4 s, dropped", d: driver{reqs: []req{{took: 4 * s, dropped: true}}}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		{name: "first takes 4 s, never a sign", d: driver{reqs: []req{{took: 4 * s}}, noSign: true}, tries: 1, err: busy, from: 8 * s, to: 8200 * ms},
		// Made again (at 3 s) just as the driver has closed its pipe after the
		// first request (gone until 3.05 s), whose monitor comes at 3.2 s: not
		// sent, so that monitor is the last. Where the first brought nothing,
		// it cannot be told from that, and the device is restarted at 8 s.
		{name: "between two pipes", d: driver{reqs: []req{{took: 2950 * ms, lag: 250 * ms}}, gap: 100 * ms}, tries: 1, reloaded: true, err: gone, from: 3200 * ms, to: 3350 * ms},
		{name: "between two pipes, the first dropped", d: driver{reqs: []req{{took: 2950 * ms, dropped: true}}, gap: 100 * ms}, tries: 1, err: gone, from: 8 * s, to: 8200 * ms},
		// The driver started again for the first request: its pipe gone till
		// it is back at 4.1 s, its monitor at 4.4 s. The one made again at
		// 3 s is not sent.
		{name: "started again", d: driver{reqs: []req{{took: 100 * ms, lag: 4300 * ms}}, gap: 4 * s}, tries: 1, reloaded: true, err: gone, from: 4400 * ms, to: 4550 * ms},
		// The limit: the first request's monitor comes at 3.5 s, after the
		// driver took the one made again at 3 s, whose monitor comes at 4.1 s.
		// Or, started again, the driver is back at 2.9 s, before the one made
		// again, and its monitor comes at 3.4 s, while it is on that one.
		{name: "the first's monitor late", d: driver{reqs: []req{{took: 100 * ms, lag: 3400 * ms}, {took: 100 * ms, lag: s}}}, tries: 2, reloaded: true, from: 3500 * ms, to: 3650 * ms, early: true},
		{name: "started again, back before the one made again", d: driver{reqs: []req{{took: 100 * ms, lag: 3300 * ms}}, gap: 2800 * ms}, tries: 2, reloaded: true, from: 3400 * ms, to: 3550 * ms, early: true},
	} {
		got := run(c.d)
		if got.tries != c.tries || got.reloaded != c.reloaded || got.err != c.err || got.took < c.from || got.took > c.to {
			t.Errorf("%s: %d request(s), reloaded %v, error %v, done after %v; want %d, %v, %v, after %v to %v",
				c.name, got.tries, got.reloaded, got.err, got.took, c.tries, c.reloaded, c.err, c.from, c.to)
		}
		if early := got.reloaded && len(got.onWay) > 0; early != c.early {
			t.Errorf("%s: taken for done after %v with the request(s) taken %v still on their way; want early %v",
				c.name, got.took, got.onWay, c.early)
		}
	}
}

func TestPollFor(t *testing.T) {
	n := 0
	if !pollFor(func() bool { n++; return n == 3 }, time.Second, time.Millisecond) || n != 3 {
		t.Errorf("true on the third look: looked %d times", n)
	}
	start := time.Now()
	if pollFor(func() bool { return false }, 30*time.Millisecond, 5*time.Millisecond) {
		t.Error("never true, and it said true")
	}
	if d := time.Since(start); d < 30*time.Millisecond {
		t.Errorf("gave up after %v of 30ms", d)
	}
}
