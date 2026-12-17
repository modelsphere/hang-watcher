package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The invariant this file exists for: the watcher must never reach a state
// where it answers 503 forever without the engine ever getting a chance to
// prove otherwise.
//
// /healthz backs the engine container's livenessProbe, and the only exit from
// the hang state is one successful /metrics scrape. An engine that needs an
// hour to load cannot produce one before liveness reads the latched 503 and
// kills it, so every restart repeats -- once per model load, indefinitely.

const (
	goneStall = 60 * time.Second
	gone      = 30 * time.Minute
	engLoad   = 59 * time.Minute // how long the replacement takes to serve /metrics
)

var unreachable = errors.New("connection refused")

// serving is a scrape that succeeded.
var serving = metricsSnap{tp: 100, haveTP: true}

// outage drives polls across an engine that is not answering, from `from` to
// `to` inclusive of the start, and returns the watcher.
func outage(w *watcher, t0 time.Time, from, to, every time.Duration, goneAfter time.Duration) {
	for d := from; d <= to; d += every {
		w.step(t0.Add(d), metricsSnap{}, unreachable, goneStall, 0, goneAfter, nil)
	}
}

func TestGoneBreaksTheLivenessDeadlock(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	// The engine has been serving, then wedges and its container is killed.
	w.step(t0, serving, nil, goneStall, 0, gone, nil)
	outage(w, t0, 10*time.Second, 2*time.Minute, 30*time.Second, gone)
	if hung, _, _ := w.Hung(); !hung {
		t.Fatal("an unreachable engine past stall_sec must still be declared hung")
	}

	// The replacement loads for the better part of an hour, serving nothing.
	outage(w, t0, 3*time.Minute, engLoad, 5*time.Minute, gone)

	// Its HTTP port finally opens, startupProbe passes, and liveness reads
	// /healthz for the first time in an hour. It must not find a 503.
	if hung, state, reason := w.Hung(); hung {
		t.Fatalf("a latched 503 kills the replacement on sight (state=%s): %s", state, reason)
	}
}

// The control. Without the reset the deadlock is real, so the test above is
// actually exercising the fix rather than passing for some unrelated reason.
func TestWithoutGoneTheDeadlockIsReal(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, 0, nil)
	outage(w, t0, 10*time.Second, engLoad, 5*time.Minute, 0) // gone disabled

	if hung, _, _ := w.Hung(); !hung {
		t.Fatal("with gone_sec disabled the watcher is expected to stay latched; " +
			"if this stopped being true, TestGoneBreaksTheLivenessDeadlock no longer proves anything")
	}
}

// Detection must not be weakened: between stall_sec and gone_sec an
// unreachable engine is still a hang, which is the window a liveness kill
// actually lands in.
func TestGoneDoesNotShortCircuitTheHangVerdict(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, gone, nil)

	// The outage clock starts at the first failing poll, not at t0.
	const begin = time.Second
	w.step(t0.Add(begin), metricsSnap{}, unreachable, goneStall, 0, gone, nil)
	for _, since := range []time.Duration{
		goneStall + time.Second,
		5 * time.Minute,
		gone - time.Minute,
	} {
		w.step(t0.Add(begin+since), metricsSnap{}, unreachable, goneStall, 0, gone, nil)
		if hung, state, reason := w.Hung(); !hung {
			t.Fatalf("%s into the outage the engine must still be hung, got state=%s: %s",
				dur(since), state, reason)
		}
	}
}

// Once reset, further unreachable polls stay healthy and keep saying why. A
// plain "startup" here would make an engine that is simply gone look like one
// that has never been up, which is the signal an operator needs.
func TestGoneStateSurvivesUntilAScrapeSucceeds(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, gone, nil)
	outage(w, t0, time.Second, gone+time.Minute, time.Minute, gone)

	for _, at := range []time.Duration{gone + 2*time.Minute, 2 * gone} {
		w.step(t0.Add(at), metricsSnap{}, unreachable, goneStall, 0, gone, nil)
		hung, state, reason := w.Hung()
		if hung {
			t.Fatalf("after the reset the watcher must stay healthy, got 503 at %s: %s", dur(at), reason)
		}
		if state != "gone" {
			t.Fatalf("at %s want state gone (so the outage is still visible), got %s: %s", dur(at), state, reason)
		}
	}
}

// A successful scrape clears it, and the replacement earns a fresh warm-up
// grace -- it is loading a model from scratch, exactly as a first start does.
func TestGoneClearedByASuccessfulScrape(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, gone, nil)
	outage(w, t0, time.Second, gone+time.Minute, time.Minute, gone)

	back := t0.Add(engLoad)
	w.step(back, serving, nil, goneStall, warmup, gone, nil)
	if _, state, reason := w.Hung(); state == "gone" {
		t.Fatalf("a successful scrape must clear the gone state, got %s: %s", state, reason)
	}

	// Stalled right after coming back: held by the grace period, not acted on.
	w.step(back.Add(goneStall+time.Second), metricsSnap{tp: 100, haveTP: true, running: 1},
		nil, goneStall, warmup, gone, func() bool { return false })
	if hung, state, reason := w.Hung(); hung {
		t.Fatalf("the replacement must get its own warm-up grace (state=%s): %s", state, reason)
	}
}

func TestGoneSecConfig(t *testing.T) {
	clearHotEnv(t)
	base := defaultHot()
	if base.GoneSec != 1800 {
		t.Errorf("默认 GoneSec = %d, 想要 1800(改默认值请同步 deploy/configmap.yaml 与 sglang chart)", base.GoneSec)
	}
	if base.GoneSec <= base.StallSec {
		t.Errorf("gone_sec(%ds)必须大于 stall_sec(%ds),否则判死和复位会撞在同一轮", base.GoneSec, base.StallSec)
	}

	dir := t.TempDir()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	// An absent key keeps the default twice over: loadHot unmarshals onto a copy
	// of base, and the <=0 guard below would restore it anyway. Asserting it here
	// passes with either one deleted, so the outcome is pinned in
	// TestLoadHotKeepsDefaultsForAbsentKeys and this case is not repeated.
	//
	// What the guard owns is an explicit zero or negative, which is what an
	// older chart renders for "leave it alone" and what someone reaching for an
	// off switch writes. It has to resolve to the default, not to the clamp's
	// 2*stall_sec: with stall_sec at 300 that would be 600, and with the
	// defaults 60 -- the most aggressive setting there is, handed to someone
	// trying to disable the thing.
	for _, body := range []string{`{"stall_sec": 300, "gone_sec": 0}`, `{"stall_sec": 300, "gone_sec": -1}`} {
		if got := loadHot(write("zero"+body, body), base); got.GoneSec != base.GoneSec {
			t.Errorf("%s 应回落默认值 %ds,得 %ds(2*stall=%ds 说明走的是夹逼)",
				body, base.GoneSec, got.GoneSec, 2*got.StallSec)
		}
	}

	// A stall_sec above the default gone_sec must still leave room between them,
	// or no hang verdict could ever reach /healthz.
	got := loadHot(write("bigstall.json", `{"stall_sec": 3600, "gone_sec": 1800}`), base)
	if got.GoneSec <= got.StallSec {
		t.Errorf("stall_sec=%ds 时 gone_sec 应被抬到它之上,得 %ds", got.StallSec, got.GoneSec)
	}
}

// An engine that answers but cannot be scraped is wedged, not gone. Resetting
// there would be worse than the deadlock this file fixes: re-arming needs a
// successful scrape, and the startupProbe that would otherwise take over is
// disabled by Kubernetes once the container has started, so /healthz would
// answer 200 for the life of the pod with nobody watching.
func TestGoneIgnoresAnEngineThatStillAnswers(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"non-200", &httpErr{404}},            // an upgrade moved /metrics
		{"timeout", context.DeadlineExceeded}, // the metrics handler is wedged
		{"wrapped timeout", fmt.Errorf("scrape: %w", context.DeadlineExceeded)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t0 := time.Now()
			w := newWatcher()
			w.step(t0, serving, nil, goneStall, 0, gone, nil)
			for d := time.Second; d <= 2*gone; d += 5 * time.Minute {
				w.step(t0.Add(d), metricsSnap{}, tc.err, goneStall, 0, gone, nil)
			}
			hung, state, reason := w.Hung()
			if state == "gone" {
				t.Fatalf("an engine answering %v is not gone: %s", tc.err, reason)
			}
			if !hung {
				t.Fatalf("it is wedged and must stay a hang (state=%s): %s", state, reason)
			}
		})
	}
}

// loadHot clamps gone_sec above stall_sec, but it returns the defaults
// untouched when the ConfigMap is missing or unparseable, and running on env
// vars alone is a supported mode. step must enforce the same invariant, or the
// reset would fire before any verdict could reach /healthz.
func TestGoneClampedAgainstStallInStep(t *testing.T) {
	const tooSmall = 20 * time.Second // below goneStall (60s), as GONE_SEC=20 would be
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, tooSmall, nil)
	w.step(t0.Add(time.Second), metricsSnap{}, unreachable, goneStall, 0, tooSmall, nil)
	w.step(t0.Add(goneStall+2*time.Second), metricsSnap{}, unreachable, goneStall, 0, tooSmall, nil)

	if hung, state, reason := w.Hung(); !hung {
		t.Fatalf("an unreachable engine past stall_sec must still be declared hung "+
			"even when gone_sec was configured below it (state=%s): %s", state, reason)
	}
}

// The reset clears firstFail, so the outage duration has to be kept separately
// or /healthz reports the same fixed string however long the engine is missing.
func TestGoneReportsHowLongItHasBeenMissing(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()

	w.step(t0, serving, nil, goneStall, 0, gone, nil)
	outage(w, t0, time.Second, gone+time.Minute, time.Minute, gone)

	seen := map[string]bool{}
	for _, at := range []time.Duration{gone + 10*time.Minute, gone + 10*time.Hour} {
		w.step(t0.Add(at), metricsSnap{}, unreachable, goneStall, 0, gone, nil)
		_, state, reason := w.Hung()
		if state != "gone" {
			t.Fatalf("at %s want state gone, got %s: %s", dur(at), state, reason)
		}
		if seen[reason] {
			t.Fatalf("the reported reason must grow with the outage, got %q twice", reason)
		}
		seen[reason] = true
	}
}

// The env-var path must honour the same invariant, or the startup log prints a
// gone_sec that step does not use. loadHot cannot cover it: with no ConfigMap
// it returns defaultHot()'s struct untouched.
func TestGoneSecClampedOnTheEnvPath(t *testing.T) {
	t.Setenv("GONE_SEC", "20")
	t.Setenv("STALL_SEC", "30")
	d := defaultHot()
	if d.GoneSec != 60 {
		t.Errorf("GONE_SEC=20 against STALL_SEC=30 should be raised to 2*stall=60, got %d", d.GoneSec)
	}
	if d.GoneSec <= d.StallSec {
		t.Errorf("gone_sec(%ds) must stay above stall_sec(%ds)", d.GoneSec, d.StallSec)
	}
}

// Zero has to mean the same thing whichever way it arrives. The ConfigMap path
// reads it as "use the default"; the env path used to fall through to the clamp
// and answer 2*stall_sec, so GONE_SEC=0 -- an off switch that does not exist --
// produced 60s, the most aggressive setting reachable and 30x from what the
// same 0 means in a ConfigMap.
func TestNonPositiveGoneSecMeansTheDefaultOnBothPaths(t *testing.T) {
	for _, v := range []string{"0", "-1"} {
		func() {
			t.Setenv("GONE_SEC", v)
			t.Setenv("STALL_SEC", "30")
			if d := defaultHot(); d.GoneSec != defaultGoneSec {
				t.Errorf("GONE_SEC=%s 应回落默认值 %ds,得 %ds(2*stall=60 说明走的是夹逼)",
					v, defaultGoneSec, d.GoneSec)
			}
		}()
	}
}

// An absent gone_sec must leave the default standing -- the path every
// deployment is on until the chart renders the key. Two things deliver that
// (loadHot starts at `cur := base`, and the <=0 guard would restore it), so
// this pins the outcome and cannot say which line produced it; removing either
// alone leaves it green. Using a base value no default or clamp can produce at
// least keeps it from passing on a coincidence.
func TestLoadHotKeepsDefaultsForAbsentKeys(t *testing.T) {
	clearHotEnv(t)
	base := defaultHot()
	base.GoneSec = 4242 // a value no default or clamp could produce
	p := filepath.Join(t.TempDir(), "absent.json")
	if err := os.WriteFile(p, []byte(`{"stall_sec": 300}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := loadHot(p, base); got.GoneSec != 4242 {
		t.Errorf("缺 gone_sec 时应原样保留 base 的 %ds,得 %ds", base.GoneSec, got.GoneSec)
	}
}

// The synthetic errors above pin the classification; this pins it against what
// fetchMetrics actually returns, which is the part that can break silently. If
// a Go release or a change in here stops a client timeout from satisfying
// os.IsTimeout, a wedged engine starts being reset to 200 for the life of the
// pod -- the regression the gone/hang split exists to prevent, with nothing to
// say so.
func TestEngineAnsweredAgainstRealClientErrors(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		_, _ = w.Write([]byte("sglang:token_progress 1\n"))
	}))
	defer slow.Close()
	notFound := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer notFound.Close()
	// A server that is closed before use: nothing is listening on its address,
	// so a dial there is refused -- the one case that means the engine is gone.
	closed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	refusedURL := closed.URL
	closed.Close()

	client := &http.Client{}
	for _, tc := range []struct {
		name     string
		url      string
		timeout  time.Duration
		answered bool
	}{
		{"scrape timeout: the handler is wedged, the engine is up", slow.URL, 50 * time.Millisecond, true},
		{"non-200: /metrics moved or needs auth, the engine is up", notFound.URL, 2 * time.Second, true},
		{"connection refused: no listener, the engine is gone", refusedURL, 2 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := fetchMetrics(client, tc.url, tc.timeout)
			if err == nil {
				t.Fatal("want a failed scrape, got none")
			}
			if got := engineAnswered(err); got != tc.answered {
				t.Errorf("engineAnswered(%T %v) = %v, want %v", err, err, got, tc.answered)
			}
		})
	}
}

// A real outage rarely keeps one shape. An engine whose handler wedges first
// and whose process dies later produces timeouts and then refusals, and `out`
// runs from the first failing poll regardless of which. The reset therefore
// lands at gone_sec counted from the wedge, not from the death -- by then the
// listener is provably gone, which is all the reset claims. Pinning it keeps a
// later "only count refusals toward out" refactor from silently postponing the
// reset by the length of the wedge.
func TestGoneCountsAMixedOutageAsOne(t *testing.T) {
	t0 := time.Now()
	w := newWatcher()
	w.step(t0, serving, nil, goneStall, 0, gone, nil)

	const begin = time.Second
	// Phase one: the handler is wedged. Answers, so never a reset, and the
	// verdict is a hang once stall_sec is past.
	for _, since := range []time.Duration{0, goneStall + time.Second, gone - time.Minute} {
		w.step(t0.Add(begin+since), metricsSnap{}, context.DeadlineExceeded, goneStall, 0, gone, nil)
	}
	if hung, _, _ := w.Hung(); !hung {
		t.Fatal("a wedged handler must still be a hang just before gone_sec")
	}

	// Phase two: the process dies. The first refusal past gone_sec -- measured
	// from the wedge, one minute ago in outage terms -- resets.
	w.step(t0.Add(begin+gone), metricsSnap{}, unreachable, goneStall, 0, gone, nil)
	hung, state, reason := w.Hung()
	if hung || state != "gone" {
		t.Fatalf("the mixed outage must reset at gone_sec, got hung=%v state=%s: %s", hung, state, reason)
	}
}
