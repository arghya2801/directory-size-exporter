package targets

import (
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
)

// hang makes lookups of one path or pattern block until released, like calls on a dead mount.
type hang struct {
	on      atomic.Bool
	release chan struct{}
	calls   atomic.Int64
}

func hangingResolver(patterns []string, stuck string, opts Options) (*Resolver, *hang) {
	opts.Timeout = 50 * time.Millisecond
	resolver := New(patterns, opts)
	h := &hang{release: make(chan struct{})}
	block := func(key string) {
		if key == stuck && h.on.Load() {
			h.calls.Add(1)
			<-h.release
		}
	}
	expand, resolve := resolver.expand, resolver.resolve
	resolver.expand = func(pattern string) expansion {
		if hasMeta(pattern) {
			block(pattern)
		}
		return expand(pattern)
	}
	resolver.resolve = func(path, pattern string) resolved {
		block(path)
		return resolve(path, pattern)
	}
	return resolver, h
}

func resolvePaths(t *testing.T, resolver *Resolver, want ...string) Resolution {
	t.Helper()
	type outcome struct {
		resolution Resolution
		err        error
	}
	done := make(chan outcome, 1)
	go func() {
		resolution, err := resolver.Resolve()
		done <- outcome{resolution, err}
	}()
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		slices.Sort(want)
		if !slices.Equal(got.resolution.Paths(), want) {
			t.Fatalf("targets = %q, want %q", got.resolution.Paths(), want)
		}
		return got.resolution
	case <-time.After(5 * time.Second):
		t.Fatal("Resolve never returned; one hung path blocked it")
		return Resolution{}
	}
}

func TestResolver_HungPathAtStartupIsKeptAndRetried(t *testing.T) {
	base := t.TempDir()
	paths := mkdirs(t, base, "dead", "ok")
	resolver, h := hangingResolver(paths, paths[0], Options{Now: newClock().Now})
	h.on.Store(true)

	first := resolvePaths(t, resolver, paths...)
	if !first.TimedOut || !first.Targets[0].Unresolved {
		t.Errorf("resolution = %+v, want the hung target marked unresolved", first)
	}
	resolvePaths(t, resolver, paths...)
	if got := h.calls.Load(); got != 1 {
		t.Errorf("lookups started = %d, want 1; each extra one leaks a thread", got)
	}

	close(h.release)
	<-resolver.resolving[paths[0]].done
	if got := resolvePaths(t, resolver, paths...); got.TimedOut || got.Targets[0].Unresolved {
		t.Errorf("resolution after recovery = %+v, want every target resolved", got)
	}
}

// TestResolver_HungSymlinkIsReplacedOnceResolved guards against reporting one directory twice, under
// its configured path and its real one, for the length of the grace period.
func TestResolver_HungSymlinkIsReplacedOnceResolved(t *testing.T) {
	base := t.TempDir()
	paths := mkdirs(t, base, "real", "ok")
	link := filepath.Join(filepath.Dir(paths[0]), "link")
	if err := os.Symlink(paths[0], link); err != nil {
		t.Skipf("cannot create symlinks on this host: %v", err)
	}
	resolver, h := hangingResolver([]string{link, paths[1]}, link,
		Options{Now: newClock().Now, RetainVanished: time.Hour})
	h.on.Store(true)

	resolvePaths(t, resolver, link, paths[1])
	close(h.release)
	<-resolver.resolving[link].done
	resolvePaths(t, resolver, paths...)
}

func TestResolver_HungTargetSurvivesRefreshes(t *testing.T) {
	base := t.TempDir()
	paths := mkdirs(t, base, "dead", "ok")
	clock := newClock()
	resolver, h := hangingResolver(paths, paths[0], Options{Now: clock.Now, RetainVanished: time.Minute})
	defer close(h.release)

	resolvePaths(t, resolver, paths...)
	h.on.Store(true)
	for pass := 0; pass < 3; pass++ {
		clock.advance(time.Hour) // far past the grace period
		if got := resolvePaths(t, resolver, paths...); len(got.Removed) != 0 {
			t.Errorf("removed = %q, want nothing", got.Removed)
		}
	}
}

func TestResolver_HungPatternDoesNotBlockOthers(t *testing.T) {
	base := t.TempDir()
	paths := mkdirs(t, base, "dead-1", "venue-1")
	dead, venue := filepath.Join(base, "dead-*"), filepath.Join(base, "venue-*")
	clock := newClock()
	resolver, h := hangingResolver([]string{dead, venue}, dead, Options{Now: clock.Now})
	defer close(h.release)

	resolvePaths(t, resolver, paths...)
	h.on.Store(true)
	paths = append(paths, mkdirs(t, base, "venue-2")...)
	clock.advance(time.Hour)
	if got := resolvePaths(t, resolver, paths...); !got.TimedOut {
		t.Error("TimedOut = false, want true")
	}
}
