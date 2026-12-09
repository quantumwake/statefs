// index_resume.go — a background index build survives a restart.
//
// A build lives inside a namespace's open Maintainer (pkg/index build.go),
// and the engine opens a namespace's indexes only on its first touch. So
// a member that restarts in the middle of a build keeps the build's mark
// on disk but runs nothing until someone appends to or reads that
// namespace, which for a quiet namespace may be never: the index would
// report nothing, and stay unusable.
//
// The engine therefore keeps a short list of the namespaces with a build
// in progress, in a file beside the manifest (<ManifestPath>.index-builds).
// A namespace goes on the list when an open leaves an index building, and
// comes off when the janitor (or the resume pass) finds the build done or
// the declaration gone. At start, the engine opens every namespace on the
// list in the background, which starts their builds again from their
// marks. An open that finds every opener slot taken is tried again later,
// never queued behind the others.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sort"
	"sync"
	"time"
)

// pendingBuildsSuffix names the list's file beside the manifest.
const pendingBuildsSuffix = ".index-builds"

// resumeRetryDelay is how long the resume pass waits before it tries a
// busy namespace again; resumeAttempts bounds how often.
const (
	resumeRetryDelay = 2 * time.Second
	resumeAttempts   = 30
)

// pendingBuilds is the list itself, guarded by mu. path is empty when the
// engine has no manifest file: the list then lives in memory only.
type pendingBuilds struct {
	mu    sync.Mutex
	path  string
	names map[string]struct{}
}

// loadPendingBuilds reads the list for an engine whose manifest is at
// manifestPath. A missing or unreadable file is an empty list: the cost
// of losing it is a build that waits for a touch, as before this file.
func loadPendingBuilds(manifestPath string) *pendingBuilds {
	pending := &pendingBuilds{names: map[string]struct{}{}}
	if manifestPath == "" {
		return pending
	}

	pending.path = manifestPath + pendingBuildsSuffix
	encoded, err := os.ReadFile(pending.path)
	if err != nil {
		return pending
	}

	var names []string
	if json.Unmarshal(encoded, &names) != nil {
		return pending
	}

	for _, name := range names {
		pending.names[name] = struct{}{}
	}

	return pending
}

// list answers the namespaces on the list, sorted.
func (pending *pendingBuilds) list() []string {
	pending.mu.Lock()
	defer pending.mu.Unlock()

	names := make([]string, 0, len(pending.names))
	for name := range pending.names {
		names = append(names, name)
	}

	sort.Strings(names)
	return names
}

// set puts namespace on the list or takes it off, and writes the file when
// that changed it. The caller holds nothing.
func (pending *pendingBuilds) set(namespace string, building bool) error {
	pending.mu.Lock()
	defer pending.mu.Unlock()

	_, listed := pending.names[namespace]
	if listed == building {
		return nil
	}

	if building {
		pending.names[namespace] = struct{}{}
	} else {
		delete(pending.names, namespace)
	}

	return pending.writeLocked()
}

// removeUnless takes namespace off the list unless pending answers true.
// pending runs under mu, the lock set takes too, so an open that starts a
// new build and lists the namespace cannot be undone by a check that read
// the old state: it either runs before the check (which then sees the new
// build) or after the removal (and lists the namespace again).
func (pending *pendingBuilds) removeUnless(namespace string, stillPending func() bool) error {
	pending.mu.Lock()
	defer pending.mu.Unlock()

	if _, listed := pending.names[namespace]; !listed || stillPending() {
		return nil
	}

	delete(pending.names, namespace)
	return pending.writeLocked()
}

// writeLocked replaces the file with the list (write, then rename). The
// caller holds mu.
func (pending *pendingBuilds) writeLocked() error {
	if pending.path == "" {
		return nil
	}

	names := make([]string, 0, len(pending.names))
	for name := range pending.names {
		names = append(names, name)
	}

	sort.Strings(names)
	encoded, err := json.Marshal(names)
	if err != nil {
		return err
	}

	if err := os.WriteFile(pending.path+".tmp", encoded, 0o644); err != nil {
		return err
	}

	return os.Rename(pending.path+".tmp", pending.path)
}

// noteIndexBuilds records whether namespace has a build in progress after
// an open. A failure to write the list is logged, never returned: the
// build itself runs either way.
func (e *Engine) noteIndexBuilds(namespace string, building bool) {
	if err := e.indexes.pendingBuilds.set(namespace, building); err != nil {
		e.logger.Warn("index build list not written; a restart waits for a touch to resume", "namespace", namespace, "error", err)
	}
}

// sweepFinishedBuilds takes off the list every namespace whose open
// Maintainer has no build left, or that declares no index any more. A
// namespace that is not open is left alone: its build is waiting for the
// resume pass or a touch. Called from the janitor's tick.
func (e *Engine) sweepFinishedBuilds() {
	for _, namespace := range e.indexes.pendingBuilds.list() {
		e.forgetFinishedBuild(namespace)
	}
}

// forgetFinishedBuild takes namespace off the list when its build is over
// (see buildStillPending). A failure to write the list is logged.
func (e *Engine) forgetFinishedBuild(namespace string) {
	err := e.indexes.pendingBuilds.removeUnless(namespace, func() bool { return e.buildStillPending(namespace) })
	if err != nil {
		e.logger.Warn("index build list not written", "namespace", namespace, "error", err)
	}
}

// buildStillPending answers whether namespace must stay on the list: it
// declares indexes, and either is not open (the build waits for the resume
// pass or a touch) or is open with a build still running.
func (e *Engine) buildStillPending(namespace string) bool {
	definitions, err := e.IndexDefinitions(namespace)
	if err == nil && len(definitions) == 0 {
		return false
	}

	entry, found := e.holdOpenEntry(namespace)
	if !found {
		return true
	}

	defer entry.useLock.RUnlock()
	return entry.maintainer.Building()
}

// resumeIndexBuilds opens, in the background, every namespace the list
// names, so their builds go on after a restart. It stops when the engine
// closes; enter() holds Close off while one open is in progress.
func (e *Engine) resumeIndexBuilds() {
	names := e.indexes.pendingBuilds.list()
	if len(names) == 0 {
		return
	}

	go func() {
		for _, namespace := range names {
			if !e.resumeIndexBuild(namespace) {
				return
			}
		}
	}()
}

// resumeIndexBuild opens one namespace's indexes, trying again while every
// opener slot is taken. It answers false once the engine has closed.
func (e *Engine) resumeIndexBuild(namespace string) bool {
	for attempt := 0; attempt < resumeAttempts; attempt++ {
		done, err := e.enter()
		if err != nil {
			return false
		}

		maintainer, release, err := e.acquireOpenIndex(context.Background(), namespace)
		building := err == nil && maintainer != nil && maintainer.Building()
		release()
		done()

		if errors.Is(err, ErrIndexOpenBusy) {
			time.Sleep(resumeRetryDelay)
			continue
		}

		if err != nil {
			e.logger.Warn("index build not resumed", "namespace", namespace, "error", err)
			return true
		}

		if !building {
			e.forgetFinishedBuild(namespace)
		}

		e.logger.Info("index build resumed", "namespace", namespace, "building", building)
		return true
	}

	return true
}
