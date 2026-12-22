// Package targets turns configured path patterns into the concrete directories to scan.
//
// Trade-log hosts rarely have a fixed set of directories: paths are dated, per-venue, or created
// by a rotation job. Requiring a restart for each new directory would mean the newest and most
// interesting data is the data nobody is watching, so patterns are re-resolved periodically.
package targets

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Options configures resolution.
type Options struct {
	// Max caps how many directories may be monitored. Every target multiplies the exporter's
	// series count and its filesystem load, and a careless glob such as /data/* can expand to
	// thousands, so exceeding this is a hard error rather than a warning.
	Max int
	// RetainVanished keeps a target that has stopped matching for this long before its series are
	// dropped. A directory briefly renamed by a rotation job would otherwise churn series on every
	// refresh. Zero drops immediately.
	RetainVanished time.Duration
	// Timeout bounds how long a pass waits for paths to be expanded, and then for them to be
	// resolved. Zero uses defaultTimeout.
	Timeout time.Duration
	// Now is the clock, injectable for tests.
	Now func() time.Time
}

const defaultTimeout = 5 * time.Second

// Target is one resolved directory.
type Target struct {
	// Path is absolute, cleaned, and fully symlink-resolved unless Unresolved is set.
	Path string
	// Pattern is the configured value that produced it.
	Pattern string
	// Overlaps lists other targets that contain this one. Overlapping targets are scanned twice
	// and their bytes counted twice, so the condition is surfaced rather than silently corrected:
	// it is occasionally intentional, and guessing which target to drop would be worse.
	Overlaps []string
	// Present is false while a target is being retained through its grace period.
	Present bool
	// Unresolved is set when the path has never answered, so it is the configured one.
	Unresolved bool
}

// Resolution is the outcome of one pass.
type Resolution struct {
	Targets  []Target
	Added    []string
	Removed  []string
	Warnings []string
	// TimedOut reports whether any pattern or path did not answer in time.
	TimedOut bool
}

// Paths returns the resolved paths in order, which is what the scan engine and store consume.
func (r Resolution) Paths() []string {
	paths := make([]string, 0, len(r.Targets))
	for _, target := range r.Targets {
		paths = append(paths, target.Path)
	}
	return paths
}

// Resolver expands patterns and tracks what changed between passes.
type Resolver struct {
	mu       sync.Mutex
	patterns []string
	opts     Options
	// vanishedAt records when a previously-resolved target stopped matching.
	vanishedAt map[string]time.Time
	known      map[string]Target
	// last maps each expanded path to the target it became, so one that stops answering can be kept.
	last map[string]Target

	expanding map[string]*lookup[expansion]
	resolving map[string]*lookup[resolved]
	// expand and resolve are replaced in tests to model a mount that never answers.
	expand  func(pattern string) expansion
	resolve func(path, pattern string) resolved
}

type expansion struct {
	matches []string
	warning string
	err     error
}

type resolved struct {
	target  Target
	warning string
}

// New returns a resolver over the given patterns.
func New(patterns []string, opts Options) *Resolver {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Timeout <= 0 {
		opts.Timeout = defaultTimeout
	}
	return &Resolver{
		patterns:   append([]string(nil), patterns...),
		opts:       opts,
		vanishedAt: map[string]time.Time{},
		known:      map[string]Target{},
		last:       map[string]Target{},
		expanding:  map[string]*lookup[expansion]{},
		resolving:  map[string]*lookup[resolved]{},
		expand: func(pattern string) expansion {
			matches, warning, err := expand(pattern)
			return expansion{matches: matches, warning: warning, err: err}
		},
		resolve: func(path, pattern string) resolved {
			target, warning := resolveOne(path, pattern)
			return resolved{target: target, warning: warning}
		},
	}
}

// SetPatterns replaces the configured patterns, for configuration reload.
func (r *Resolver) SetPatterns(patterns []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.patterns = append([]string(nil), patterns...)
}

// Resolve expands every pattern and returns the current target set.
//
// A path that does not answer in time is kept rather than dropped: that says the mount is hung, not
// that the directory is gone, and the scan reports it as timed out.
func (r *Resolver) Resolve() (Resolution, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.patterns) == 0 {
		return Resolution{}, fmt.Errorf("at least one target path is required")
	}

	now := r.opts.Now()
	var result Resolution
	found := make(map[string]Target)

	add := func(target Target) {
		// First pattern to produce a path owns it, so overlapping patterns cannot create two
		// entries for the same directory and double-count it.
		if _, duplicate := found[target.Path]; !duplicate {
			found[target.Path] = target
		}
	}

	type match struct {
		path, pattern string
		lookup        *lookup[resolved]
	}
	var matches []match

	// Every lookup in a stage starts before any is waited on, so the stage takes one timeout at most
	// however many of them are stuck.
	expansions := make([]*lookup[expansion], len(r.patterns))
	for i, pattern := range r.patterns {
		expansions[i] = begin(r.expanding, pattern, func() expansion { return r.expand(pattern) })
	}
	deadline, cancel := context.WithTimeout(context.Background(), r.opts.Timeout)
	defer cancel()
	for i, pattern := range r.patterns {
		got, ok := expansions[i].wait(deadline)
		if !ok {
			result.TimedOut = true
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"target pattern %q did not respond; keeping the directories it matched before", pattern))
			for _, target := range r.known {
				if target.Pattern == pattern {
					add(target)
				}
			}
			continue
		}
		delete(r.expanding, pattern)
		if got.err != nil {
			return Resolution{}, got.err
		}
		if got.warning != "" {
			result.Warnings = append(result.Warnings, got.warning)
		}
		for _, path := range got.matches {
			matches = append(matches, match{path, pattern, begin(r.resolving, path, func() resolved {
				return r.resolve(path, pattern)
			})})
		}
	}

	deadline, cancel = context.WithTimeout(context.Background(), r.opts.Timeout)
	defer cancel()
	for _, m := range matches {
		got, ok := m.lookup.wait(deadline)
		previous, seen := r.last[m.path]
		if !ok {
			result.TimedOut = true
			if !seen {
				previous, got.warning = unresolvedTarget(m.path, m.pattern)
				if got.warning != "" {
					result.Warnings = append(result.Warnings, got.warning)
					continue
				}
				r.last[m.path] = previous
			}
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"target %q did not respond; keeping it", previous.Path))
			add(previous)
			continue
		}
		delete(r.resolving, m.path)
		if got.warning != "" {
			result.Warnings = append(result.Warnings, got.warning)
			continue
		}
		if seen && previous.Unresolved && previous.Path != got.target.Path {
			// Replaced by its real path, so it must not linger through the grace period as well.
			delete(r.known, previous.Path)
			delete(r.vanishedAt, previous.Path)
		}
		r.last[m.path] = got.target
		add(got.target)
	}

	// Carry forward targets that have stopped matching but are still inside their grace period, so
	// a directory briefly renamed by a rotation job does not churn its series away and back.
	for path, target := range r.known {
		if _, still := found[path]; still {
			delete(r.vanishedAt, path)
			continue
		}
		since, seen := r.vanishedAt[path]
		if !seen {
			since = now
			r.vanishedAt[path] = since
		}
		if r.opts.RetainVanished > 0 && now.Sub(since) < r.opts.RetainVanished {
			target.Present = false
			found[path] = target
			result.Warnings = append(result.Warnings, fmt.Sprintf(
				"target %s no longer matches its pattern; retaining for %s", path,
				r.opts.RetainVanished-now.Sub(since)))
		}
	}

	if r.opts.Max > 0 && len(found) > r.opts.Max {
		return Resolution{}, fmt.Errorf(
			"%d targets resolved, which exceeds the limit of %d; every target multiplies both series count and filesystem load, so widen the limit deliberately or narrow the patterns",
			len(found), r.opts.Max)
	}

	paths := make([]string, 0, len(found))
	for path := range found {
		paths = append(paths, path)
	}
	sort.Strings(paths)

	targets := make([]Target, 0, len(paths))
	for _, path := range paths {
		targets = append(targets, found[path])
	}
	markOverlaps(targets)
	result.Targets = targets

	for _, path := range paths {
		if _, existed := r.known[path]; !existed {
			result.Added = append(result.Added, path)
		}
	}
	for path := range r.known {
		if _, still := found[path]; !still {
			result.Removed = append(result.Removed, path)
			delete(r.vanishedAt, path)
		}
	}
	sort.Strings(result.Removed)

	for path, target := range r.last {
		if _, still := found[target.Path]; !still {
			delete(r.last, path)
		}
	}
	r.known = found
	return result, nil
}

// expand turns one pattern into matching paths. A pattern with no wildcard is used literally, so
// a path that happens to contain bracket characters still works.
func expand(pattern string) ([]string, string, error) {
	if !hasMeta(pattern) {
		return []string{pattern}, "", nil
	}
	// Brackets are common in ordinary names, so an exact match wins over reading them as a pattern.
	if !strings.ContainsAny(pattern, "*?") {
		if _, err := os.Lstat(pattern); err == nil {
			return []string{pattern}, "", nil
		}
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return nil, "", fmt.Errorf("invalid target pattern %q: %w", pattern, err)
	}
	if len(matches) == 0 {
		// A warning, not an error: a dated pattern legitimately matches nothing before the first
		// directory of the day exists, and failing startup over that would be worse than useless.
		return nil, fmt.Sprintf("target pattern %q matched no directories", pattern), nil
	}
	return matches, "", nil
}

func hasMeta(pattern string) bool {
	return strings.ContainsAny(pattern, `*?[`)
}

// resolveOne normalises a single path and rejects anything that is not a usable directory.
func resolveOne(path, pattern string) (Target, string) {
	// Only checked, not trimmed: a name can legitimately start or end with a space, and trimming it
	// would measure a different directory.
	if strings.TrimSpace(path) == "" {
		return Target{}, "ignoring an empty target path"
	}

	absolute, err := filepath.Abs(path)
	if err != nil {
		return Target{}, fmt.Sprintf("cannot resolve target %q: %v", path, err)
	}

	// Symlinks are resolved here, once, rather than during the walk. A symlinked root that reaches
	// the scanner unresolved measures zero bytes while reporting success, which is the worst kind
	// of failure: it looks healthy. Resolving here also makes two patterns that reach the same
	// directory by different routes deduplicate correctly.
	resolved, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return Target{}, fmt.Sprintf("cannot resolve target %q: %v", absolute, err)
	}
	resolved = filepath.Clean(resolved)
	// Prometheus rejects a label value that is not UTF-8, which would fail every scrape for every
	// target rather than just this one.
	if !utf8.ValidString(resolved) {
		return Target{}, fmt.Sprintf("ignoring target %q: path is not valid UTF-8", resolved)
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return Target{}, fmt.Sprintf("cannot stat target %q: %v", resolved, err)
	}
	if !info.IsDir() {
		return Target{}, fmt.Sprintf("ignoring target %q: not a directory", resolved)
	}
	return Target{Path: resolved, Pattern: pattern, Present: true}, ""
}

// unresolvedTarget describes a path that has never answered, using only what the path itself says.
func unresolvedTarget(path, pattern string) (Target, string) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return Target{}, fmt.Sprintf("cannot resolve target %q: %v", path, err)
	}
	if !utf8.ValidString(absolute) {
		return Target{}, fmt.Sprintf("ignoring target %q: path is not valid UTF-8", absolute)
	}
	return Target{Path: absolute, Pattern: pattern, Present: true, Unresolved: true}, ""
}

// markOverlaps records containment between targets. targets must be sorted by path.
func markOverlaps(targets []Target) {
	for i := range targets {
		for j := range targets {
			if i == j {
				continue
			}
			if isUnder(targets[i].Path, targets[j].Path) {
				targets[i].Overlaps = append(targets[i].Overlaps, targets[j].Path)
			}
		}
	}
}

// isUnder reports whether child sits inside parent, comparing whole path components so that
// /var/logger is not treated as living inside /var/log.
func isUnder(child, parent string) bool {
	if child == parent {
		return false
	}
	prefix := parent
	if !strings.HasSuffix(prefix, string(filepath.Separator)) {
		prefix += string(filepath.Separator)
	}
	return strings.HasPrefix(child, prefix)
}
