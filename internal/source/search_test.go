package source

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"yingshi/internal/apppaths"
)

type searchStub struct {
	started chan struct{}
	unblock chan struct{}
	closed  atomic.Bool
}

func (s *searchStub) Call(action string, _ map[string]any) (any, error) {
	if action == "search" && s.started != nil {
		s.started <- struct{}{}
		<-s.unblock
	}
	return action, nil
}
func (s *searchStub) Close() { s.closed.Store(true) }

func TestSearchBudgetAndCancellation(t *testing.T) {
	m := newManager()
	n := SearchWorkers + SearchSpareWorkers
	started, unblock := make(chan struct{}, n+1), make(chan struct{})
	var group sync.WaitGroup
	defer func() { close(unblock); group.Wait() }()
	config := func(i int) map[string]any { return map[string]any{"key": fmt.Sprint(i), "type": "python"} }
	for i := 0; i <= n; i++ {
		m.instances[Key(config(i))] = &instance{plugin: &searchStub{started: started, unblock: unblock}, lastUsed: time.Now()}
	}
	for i := range n {
		group.Go(func() {
			if _, err := Query(m, config(i), "search", nil); err != nil {
				t.Error(err)
			}
		})
	}
	timeout := time.After(5 * time.Second)
	for range n {
		select {
		case <-started:
		case <-timeout:
			t.Fatal("workers did not start")
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	group.Go(func() { _, err := QueryContext(ctx, m, config(n), "search", nil); done <- err })
	select {
	case <-started:
		t.Fatal("global search limit exceeded")
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	case <-timeout:
		t.Fatal("aborted request still queued")
	}
	play, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	if result, err := QueryContext(play, m, config(n), "play", nil); err != nil || result != "play" {
		t.Fatalf("play: %v %v", result, err)
	}
}

func TestSearchEvictionKeepsActiveAndPromoted(t *testing.T) {
	m := newManager()
	add := func(key string) *searchStub {
		s := &searchStub{}
		m.instances[key] = &instance{plugin: s, busy: 1, lastUsed: time.Now(), searchOnly: true}
		return s
	}
	active, foreground := add("active"), add("foreground")
	_, release, ok := m.CheckoutKey("foreground")
	if !ok {
		t.Fatal("missing foreground")
	}
	release()
	m.release("foreground", m.instances["foreground"])
	first := add("first")
	m.release("first", m.instances["first"])
	m.instances["first"].lastUsed = time.Now().Add(-time.Second)
	for i := range warmSearchInstances {
		key := fmt.Sprint(i)
		add(key)
		m.release(key, m.instances[key])
	}
	if !first.closed.Load() || len(m.instances) != warmSearchInstances+2 {
		t.Fatal("incorrect warm cache eviction")
	}
	for _, inst := range m.instances {
		inst.lastUsed = time.Now().Add(-searchIdle - time.Second)
	}
	m.closeIdle("", reapCloseIdle)
	if active.closed.Load() || foreground.closed.Load() || len(m.instances) != 2 {
		t.Fatal("incorrect idle eviction")
	}
	old := m.instances["active"]
	m.Close(m.Clear())
	replacement := add("active")
	m.release("active", old)
	m.invalidate("active", active)
	if replacement.closed.Load() || m.instances["active"].busy != 1 {
		t.Fatal("stale release affected replacement")
	}
}

func TestCanceledSearchPreservesPythonPlayback(t *testing.T) {
	if pythonExecutable() == "" {
		t.Skip("Python unavailable")
	}
	old := apppaths.DataRoot
	apppaths.DataRoot = t.TempDir()
	defer func() { apppaths.DataRoot = old }()
	path := filepath.Join(apppaths.DataRoot, "proxy.py")
	err := os.WriteFile(path, []byte(`
import os, time
class Spider:
    def init(self, ext): pass
    def homeContent(self, filter): return {'list':[str(os.getpid())]}
    def searchContent(self,key,*args):
        if key == 'cancel':
            open(__file__+'.ready','w').close()
            time.sleep(0.25)
        return {'list':[{'vod_id':'1','vod_content':'detail'}]}
    def localProxy(self, params):
        return [200,'video/mp2t',str(os.getpid()).encode()]
`), 0600)
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{"type": "python", "path": path, "key": "demo"}
	m := newManager()
	defer func() { m.Close(m.Clear()) }()
	home, err := Query(m, cfg, "home", nil)
	if err != nil {
		t.Fatal(err)
	}
	pid := home.(map[string]any)["list"].([]any)[0].(string)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := QueryContext(ctx, m, cfg, "search", map[string]any{"keyword": "cancel"})
		done <- err
	}()
	for {
		if _, err := os.Stat(path + ".ready"); err == nil {
			break
		}
		select {
		case err := <-done:
			t.Fatalf("search did not run: %v", err)
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected error: %v", err)
	}
	p, release, ok := m.CheckoutKey(Key(cfg))
	if !ok {
		t.Fatal("lost playback runtime")
	}
	defer release()
	reply, err := p.Call("proxy", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(reply.([]any)[2].([]byte)); got != pid {
		t.Fatalf("proxy changed process from %s to %s", pid, got)
	}
	for _, cards := range []bool{false, true} {
		raw, err := Query(m, cfg, "search", map[string]any{"keyword": "find", "cards": cards})
		if err != nil {
			t.Fatal(err)
		}
		item := raw.(map[string]any)["list"].([]any)[0].(map[string]any)
		_, full := item["vod_content"]
		if item["vod_id"] != "1" || full == cards {
			t.Fatalf("cards=%v, got %v", cards, item)
		}
	}
}

func TestScriptReplyBoundaries(t *testing.T) {
	lines := make(chan []byte, 2)
	long := strings.Repeat("x", 100000) + "\n"
	readLines(strings.NewReader(long+"end"), lines, nil)
	if string(<-lines) != long || string(<-lines) != "end" {
		t.Fatal("reply split or overwritten")
	}
}
