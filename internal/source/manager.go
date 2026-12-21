// Package source runs Python, JavaScript and JSON API content sources.
package source

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/tvbox"
)

// Plugin is a live source instance.
type Plugin interface {
	Call(action string, params map[string]any) (any, error)
	Close()
}

// Cancelable is implemented by runtimes that can stop a call when the caller
// goes away (for example when the page aborts a request).
type Cancelable interface {
	CallContext(ctx context.Context, action string, params map[string]any) (any, error)
}

// Liver reports whether a runtime process is still running.
type Liver interface {
	Alive() bool
}

// RuntimeDeadError marks a source runtime that exited during a call. The
// manager recreates the runtime and retries once.
type RuntimeDeadError struct{ Err error }

func (e *RuntimeDeadError) Error() string { return e.Err.Error() }
func (e *RuntimeDeadError) Unwrap() error { return e.Err }

type loadState struct {
	done chan struct{}
	err  error
}

func (state *loadState) finish(err error) {
	state.err = err
	close(state.done)
}

// instance is one live source runtime plus its lifecycle bookkeeping.
type instance struct {
	plugin     Plugin
	busy       int
	searchOnly bool
	lastUsed   time.Time
}

func (inst *instance) promote() {
	inst.searchOnly = false
	if plugin, ok := inst.plugin.(*scriptProcess); ok {
		plugin.foreground.Store(true)
	}
}

type cachedScript struct {
	path  string
	until time.Time
}

const (
	// When another source becomes active, idle runtimes older than this are
	// closed so only the source in use stays resident.
	switchCloseIdle = 15 * time.Second
	// The reaper closes anything unused for a while.
	reapCloseIdle = 3 * time.Minute
	reapInterval  = 5 * time.Second
	// Across all desktop and LAN requests, including single-source searches.
	SearchWorkers       = 8
	SearchSpareWorkers  = 2
	warmSearchInstances = 2
	searchIdle          = 10 * time.Second
)

// Manager caches live source instances keyed by their configuration. Only
// recently used ones stay alive; idle runtimes are closed to keep memory flat.
type Manager struct {
	mu          sync.Mutex
	instances   map[string]*instance
	loading     map[string]*loadState
	searchSlots chan struct{}
	scripts     map[string]cachedScript
}

// NewManager creates an empty source cache.
func NewManager() *Manager {
	manager := newManager()
	go manager.reap()
	return manager
}

func newManager() *Manager {
	return &Manager{
		instances: map[string]*instance{}, loading: map[string]*loadState{},
		searchSlots: make(chan struct{}, SearchWorkers+SearchSpareWorkers),
		scripts:     map[string]cachedScript{},
	}
}

func (manager *Manager) reap() {
	for {
		time.Sleep(reapInterval)
		manager.closeIdle("", reapCloseIdle)
	}
}

// closeIdle shuts down instances that are not in use and have been idle for
// at least the given duration, except the one named by keep.
func (manager *Manager) closeIdle(keep string, idle time.Duration) {
	now := time.Now()
	var closing []Plugin
	manager.mu.Lock()
	for location, script := range manager.scripts {
		if now.After(script.until) {
			delete(manager.scripts, location)
		}
	}
	for key, inst := range manager.instances {
		limit := idle
		if inst.searchOnly {
			limit = min(limit, searchIdle)
		}
		if key == keep || inst.busy != 0 || now.Sub(inst.lastUsed) < limit {
			continue
		}
		closing = append(closing, inst.plugin)
		delete(manager.instances, key)
	}
	manager.mu.Unlock()
	for _, plugin := range closing {
		func() {
			defer func() { _ = recover() }()
			plugin.Close()
		}()
	}
}

// Clear drops every loaded source after a configuration change.
func (manager *Manager) Clear() []any {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	removed := make([]any, 0, len(manager.instances))
	for _, inst := range manager.instances {
		removed = append(removed, inst.plugin)
	}
	manager.instances = map[string]*instance{}
	clear(manager.scripts)
	manager.loading = map[string]*loadState{}
	return removed
}

// Close shuts down removed plugins concurrently so one slow runtime cannot
// delay application exit.
func (manager *Manager) Close(removed []any) {
	var group sync.WaitGroup
	for _, item := range removed {
		plugin, ok := item.(Plugin)
		if !ok {
			continue
		}
		group.Add(1)
		go func(plugin Plugin) {
			defer group.Done()
			defer func() { _ = recover() }()
			plugin.Close()
		}(plugin)
	}
	group.Wait()
}

func canonical(source map[string]any) string {
	raw, err := json.Marshal(source)
	if err != nil {
		return ""
	}
	return string(raw)
}

// Key is the stable identity of a source configuration.
func Key(source map[string]any) string { return canonical(source) }

// Warm reports a reusable runtime without promoting it or extending its lifetime.
func (manager *Manager) Warm(source map[string]any) bool {
	key := canonical(source)
	manager.mu.Lock()
	defer manager.mu.Unlock()
	inst := manager.instances[key]
	return inst != nil && inst.busy == 0
}

// PluginByKey returns a loaded plugin by its configuration key.
func (manager *Manager) PluginByKey(key string) Plugin {
	manager.mu.Lock()
	defer manager.mu.Unlock()
	if inst, ok := manager.instances[key]; ok {
		inst.lastUsed = time.Now()
		inst.promote()
		return inst.plugin
	}
	return nil
}

// CheckoutKey returns a loaded plugin marked as in use; release must be
// called when the caller is done with it.
func (manager *Manager) CheckoutKey(key string) (Plugin, func(), bool) {
	manager.mu.Lock()
	inst, ok := manager.instances[key]
	if !ok {
		manager.mu.Unlock()
		return nil, nil, false
	}
	inst.busy++
	inst.promote()
	inst.lastUsed = time.Now()
	manager.mu.Unlock()
	return inst.plugin, func() { manager.release(key, inst) }, true
}

// Checkout reserves the instance before dropping the lock. A concurrent
// search eviction must never close a runtime between lookup and first use.
func (manager *Manager) Checkout(source map[string]any) (Plugin, func(), error) {
	return manager.checkout(context.Background(), source, false)
}

func (manager *Manager) checkout(ctx context.Context, source map[string]any, search bool) (Plugin, func(), error) {
	key := canonical(source)
	location := text(source["path"])
	if location == "" {
		location = text(source["url"])
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		manager.mu.Lock()
		if inst := manager.instances[key]; inst != nil {
			if liver, ok := inst.plugin.(Liver); ok && !liver.Alive() {
				delete(manager.instances, key)
				manager.mu.Unlock()
				inst.plugin.Close()
				continue
			}
			inst.busy++
			inst.lastUsed = time.Now()
			if !search {
				inst.promote()
			}
			manager.mu.Unlock()
			if !search {
				manager.closeIdle(key, switchCloseIdle)
			}
			return inst.plugin, func() { manager.release(key, inst) }, nil
		}
		if pending := manager.loading[key]; pending != nil {
			manager.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, nil, ctx.Err()
			case <-pending.done:
				// If the original request left during startup, a still-live waiter
				// gets its own chance to start the source.
				if pending.err != nil && !errors.Is(pending.err, context.Canceled) && !errors.Is(pending.err, context.DeadlineExceeded) {
					return nil, nil, pending.err
				}
				continue
			}
		}
		pending := &loadState{done: make(chan struct{})}
		manager.loading[key] = pending
		cached := manager.scripts[location]
		manager.mu.Unlock()

		// Evicting an interpreter shouldn't download the same source on
		// every keystroke. Reuse only files fetched in this configuration.
		path := ""
		if time.Now().Before(cached.until) {
			if info, err := os.Stat(cached.path); err == nil && info.Mode().IsRegular() {
				path = cached.path
			}
		}
		plugin, err := create(ctx, source, path)
		manager.mu.Lock()
		if manager.loading[key] != pending {
			manager.mu.Unlock()
			err = errors.New("站源配置已更新，请重新查询")
			pending.finish(err)
			if plugin != nil {
				plugin.Close()
			}
			return nil, nil, err
		}
		delete(manager.loading, key)
		if err != nil {
			manager.mu.Unlock()
			pending.finish(err)
			return nil, nil, err
		}
		inst := &instance{plugin: plugin, busy: 1, lastUsed: time.Now(), searchOnly: search}
		if !search {
			inst.promote()
		}
		if py, ok := plugin.(*scriptProcess); ok && py.name == "Python" && path == "" && (strings.HasPrefix(location, "https://") || strings.HasPrefix(location, "http://")) {
			manager.scripts[location] = cachedScript{path: py.script, until: time.Now().Add(reapCloseIdle)}
		}
		manager.instances[key] = inst
		manager.mu.Unlock()
		pending.finish(nil)
		if !search {
			manager.closeIdle(key, switchCloseIdle)
		}
		return plugin, func() { manager.release(key, inst) }, nil
	}
}

// Only search-only instances compete for the small warm cache. A detail,
// playback or local proxy checkout promotes its runtime to the normal cache.
func (manager *Manager) release(key string, inst *instance) {
	manager.mu.Lock()
	if manager.instances[key] != inst {
		manager.mu.Unlock()
		return
	}
	inst.busy--
	inst.lastUsed = time.Now()
	var victim *instance
	if inst.busy == 0 && inst.searchOnly {
		oldest := ""
		count := 0
		for k, candidate := range manager.instances {
			if !candidate.searchOnly || candidate.busy != 0 {
				continue
			}
			count++
			if victim == nil || candidate.lastUsed.Before(victim.lastUsed) {
				oldest, victim = k, candidate
			}
		}
		if count > warmSearchInstances {
			delete(manager.instances, oldest)
		} else {
			victim = nil
		}
	}
	manager.mu.Unlock()
	if victim != nil {
		victim.plugin.Close()
	}
}

// Instance returns a live plugin without reserving it.
func (manager *Manager) Instance(source map[string]any) (Plugin, error) {
	plugin, release, err := manager.Checkout(source)
	if err == nil {
		release()
	}
	return plugin, err
}

func create(ctx context.Context, source map[string]any, path string) (Plugin, error) {
	switch text(source["type"]) {
	case "python":
		return newPythonSource(ctx, source, path)
	case "js":
		return newJavaScriptSource(ctx, source)
	}
	return nil, errors.New("类型应为 python / js / api")
}

func text(value any) string {
	if value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return text
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return ""
	}
	return string(raw)
}

// Query runs one source action.
func Query(manager *Manager, source map[string]any, action string, params map[string]any) (any, error) {
	return QueryContext(context.Background(), manager, source, action, params)
}

// QueryContext runs one source action and stops the runtime call when ctx is
// canceled, so an aborted page request does not keep the source busy.
func QueryContext(ctx context.Context, manager *Manager, source map[string]any, action string, params map[string]any) (any, error) {
	if unavailable := tvbox.SourceUnavailable(source); unavailable != "" {
		return nil, errors.New(unavailable)
	}
	switch text(source["type"]) {
	case "python", "js":
		return manager.query(ctx, source, action, params)
	case "api":
		return queryAPI(ctx, source, action, params)
	}
	return nil, errors.New("类型应为 python / js / api")
}

// query runs one action on a live plugin, recreating the runtime once if it
// exited during the call.
func (manager *Manager) query(ctx context.Context, source map[string]any, action string, params map[string]any) (any, error) {
	search := action == "search"
	if search {
		select {
		case manager.searchSlots <- struct{}{}:
			defer func() { <-manager.searchSlots }()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	for attempt := 0; ; attempt++ {
		plugin, release, err := manager.checkout(ctx, source, search)
		if err != nil {
			return nil, err
		}
		var result any
		if cancelable, ok := plugin.(Cancelable); ok {
			result, err = cancelable.CallContext(ctx, action, params)
		} else {
			result, err = plugin.Call(action, params)
		}
		var dead *RuntimeDeadError
		failed := errors.As(err, &dead)
		if failed {
			manager.invalidate(canonical(source), plugin)
		}
		release()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil {
			return result, nil
		}
		if attempt == 0 && failed {
			continue
		}
		return nil, err
	}
}

// Invalidate drops one cached runtime, for example after it exited.
func (manager *Manager) Invalidate(key string) { manager.invalidate(key, nil) }

func (manager *Manager) invalidate(key string, plugin Plugin) {
	manager.mu.Lock()
	inst, ok := manager.instances[key]
	if ok && plugin != nil && inst.plugin != plugin {
		ok = false
	}
	if ok {
		delete(manager.instances, key)
	}
	manager.mu.Unlock()
	if ok {
		func() {
			defer func() { _ = recover() }()
			inst.plugin.Close()
		}()
	}
}

func nodeExecutable() string {
	if configured := os.Getenv("TVBOX_NODE_EXECUTABLE"); configured != "" {
		if info, err := os.Stat(configured); err == nil && info.Mode().IsRegular() {
			return configured
		}
	}
	if runtime.GOOS == "windows" {
		if bundled := bundledRuntime("node", "node.exe"); bundled != "" {
			return bundled
		}
	} else if bundled := bundledRuntime("node", "bin", "node"); bundled != "" {
		return bundled
	}
	found, err := exec.LookPath("node")
	if err != nil {
		return ""
	}
	return found
}

func pythonExecutable() string {
	if configured := os.Getenv("YINGSHI_PYTHON"); configured != "" {
		if info, err := os.Stat(configured); err == nil && info.Mode().IsRegular() {
			return configured
		}
	}
	if runtime.GOOS == "windows" {
		if bundled := bundledRuntime("python", "python.exe"); bundled != "" {
			return bundled
		}
	} else if bundled := bundledRuntime("python", "bin", "python3"); bundled != "" {
		return bundled
	}
	for _, name := range []string{"python3", "python"} {
		if found, err := exec.LookPath(name); err == nil {
			return found
		}
	}
	return ""
}

// bundledRuntime locates a runtime shipped inside the application resources.
func bundledRuntime(parts ...string) string {
	path := filepath.Join(append([]string{apppaths.ResourceRoot, "runtime"}, parts...)...)
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
		return path
	}
	return ""
}

// Capabilities reports which external runtimes are available.
func Capabilities() map[string]bool {
	return map[string]bool{"node": nodeExecutable() != "", "python": pythonExecutable() != ""}
}

// NodeAvailable reports whether a Node.js runtime can be found.
func NodeAvailable() bool { return nodeExecutable() != "" }

var hostScriptMu sync.Mutex

// HostScript writes an embedded helper script into the runtime directory.
// Concurrent source startups share this file, so the read/write is serialized.
func HostScript(name string, content []byte) (string, error) {
	hostScriptMu.Lock()
	defer hostScriptMu.Unlock()
	directory := filepath.Join(apppaths.WorkDir(), "host")
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(directory, name)
	existing, err := os.ReadFile(path)
	if err == nil && string(existing) == string(content) {
		return path, nil
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// SavedConfig returns a copy of the current configuration.
func SavedConfig() (map[string]any, error) { return appconfig.Load() }
