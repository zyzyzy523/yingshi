package update

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, handler http.HandlerFunc) *Manager {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	m := New("1.0.9")
	m.platform, m.state.Configured = "macos-arm64", true
	m.address = server.URL + "/version.json"
	m.client.Transport = server.Client().Transport
	return m
}

func waitState(t *testing.T, m *Manager, phase string) State {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		state, err := m.Run("status", nil)
		if err != nil || time.Now().After(deadline) {
			t.Fatalf("want %s, got %+v, %v", phase, state, err)
		}
		if state.Phase == phase {
			return state
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestCheckRetryAndSelectPlatform(t *testing.T) {
	var requests int
	m := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.URL.Query().Get("_") == "" || r.Header.Get("Cache-Control") != "no-cache" {
			t.Error("cached request")
		}
		if requests == 1 {
			http.Error(w, "try again", 503)
			return
		}
		fmt.Fprintf(w, `{"platforms":{"macos-arm64":{"version":"v1.0.13","url":"https://example.org/a.dmg","sha256":"sha256:%064x"},"windows-x64":{"version":"9.0.0"}},"notes":"新版"}`, 1)
	})
	if _, err := m.Run("install", nil); err == nil {
		t.Fatal("install before check")
	}
	m.Run("check", nil)
	if !strings.Contains(waitState(t, m, "error").Message, "503") {
		t.Error("missing HTTP status")
	}
	m.Run("check", nil)
	state := waitState(t, m, "available")
	if state.Latest != "1.0.13" || state.Notes != "新版" {
		t.Fatal(state)
	}
	for _, current := range []string{"1.0.13", "1.0.20", "1.1.0", "2.0.0"} {
		if item, _, err := m.check(current); err != nil || item.Version != "" {
			t.Fatal(current, item, err)
		}
	}
}

func TestVerifiedInstall(t *testing.T) {
	const data = "test installer"
	for _, test := range []struct {
		name     string
		size     int64
		digest   string
		wantOpen bool
	}{
		{"optional size", 0, fmt.Sprintf("%x", sha256.Sum256([]byte(data))), true},
		{"wrong size", 100, fmt.Sprintf("%x", sha256.Sum256([]byte(data))), false},
		{"wrong hash", int64(len(data)), strings.Repeat("a", 64), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			m := fixture(t, func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/release.dmg" {
					fmt.Fprint(w, data)
					return
				}
				item := installer{Version: "1.0.13", URL: "https://" + r.Host + "/release.dmg", SHA256: test.digest, Size: test.size}
				json.NewEncoder(w).Encode(map[string]any{"platforms": map[string]installer{"macos-arm64": item}})
			})
			opened := make(chan string, 1)
			m.open = func(path string) error { opened <- path; return nil }
			stopped := make(chan struct{})
			m.Run("check", nil)
			waitState(t, m, "available")
			state, err := m.Run("install", func() { close(stopped) })
			if err != nil || state.Phase != "downloading" {
				t.Fatal(state, err)
			}
			if !test.wantOpen {
				state := waitState(t, m, "available")
				if state.Message == "" || len(opened) > 0 {
					t.Fatal(state)
				}
				return
			}
			select {
			case <-stopped:
			case <-time.After(3 * time.Second):
				t.Fatal("did not shut down")
			}
			state = waitState(t, m, "opened")
			if state.Progress == nil || *state.Progress != 100 {
				t.Fatal(state)
			}
			path := <-opened
			defer os.RemoveAll(filepath.Dir(path))
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != data || filepath.Ext(path) != ".dmg" {
				t.Fatal(path, err)
			}
		})
	}
}

func TestInvalidManifest(t *testing.T) {
	for _, body := range []string{
		`{"platforms":{"macos-arm64":{"version":"1.0.13","url":"https://example.org/好看视频-1.0.4-macos-arm64.dmg","sha256":"` + strings.Repeat("a", 64) + `"}}}`,
		`{"platforms":{"macos-arm64":{"version":"1.0.13","url":"https://example.org/YingShi-1.0.13-macos-x64.dmg","sha256":"` + strings.Repeat("a", 64) + `"}}}`,
		"<html>", `{"platforms":{}}`,
		`{"platforms":{"macos-arm64":{"version":"1.0.invalid"}}}`,
		`{"platforms":{"macos-arm64":{"version":"2.0.0","url":"http://example.org/a","sha256":"` + strings.Repeat("0", 64) + `"}}}`,
		`{"platforms":{"macos-arm64":{"version":"2.0.0","url":"https://example.org/a","sha256":""}}}`,
	} {
		m := fixture(t, func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) })
		if _, _, err := m.check("1.0.9"); err == nil {
			t.Fatal(body)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return fn(r) }

func TestWindowsInstallerRedirectAndRetry(t *testing.T) {
	const original = "https://github.com/owner/repo/releases/download/v1.0.17/YingShi-1.0.17-Windows-x64-Setup.exe"
	const data = "windows fixture"
	for _, shouldRecover := range []bool{false, true} {
		t.Run(fmt.Sprintf("recover=%v", shouldRecover), func(t *testing.T) {
			m := New("1.0.16")
			m.platform, m.state.Configured, m.state.Phase = "windows-x64", true, "available"
			m.pending = installer{URL: original, Size: int64(len(data)), SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(data)))}
			var starts, assets int
			m.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() == original {
					starts++
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {fmt.Sprintf("https://release-assets.githubusercontent.com/file?signature=private%d", starts)}}, Body: http.NoBody, Request: r}, nil
				}
				assets++
				if r.URL.Query().Get("signature") != fmt.Sprintf("private%d", assets) {
					t.Error("reused a signed redirect instead of the release URL")
				}
				if !shouldRecover || assets == 1 {
					return nil, &net.DNSError{Name: r.URL.Hostname(), Err: "no such host"}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(data)), ContentLength: int64(len(data)), Request: r}, nil
			})
			var opened string
			m.open = func(path string) error { opened = path; return nil }
			if _, err := m.Run("install", nil); err != nil {
				t.Fatal(err)
			}
			if shouldRecover {
				state := waitState(t, m, "opened")
				if filepath.Base(opened) != "YingShi-Setup.exe" || state.ManualURL != "" {
					t.Fatal(state, opened)
				}
				defer os.RemoveAll(filepath.Dir(opened))
			} else {
				state := waitState(t, m, "available")
				if opened != "" || state.ManualURL != original || !strings.Contains(state.Message, "release-assets.githubusercontent.com") ||
					!strings.Contains(state.Message, "域名解析失败") || strings.Contains(state.Message, "private") {
					t.Fatal(state)
				}
			}
			if starts != 2 || assets != 2 {
				t.Fatalf("starts=%d assets=%d", starts, assets)
			}
		})
	}
}

func TestInstallerRejectsDowngradeAndCertificateErrors(t *testing.T) {
	for _, redirect := range []bool{false, true} {
		m := New("1.0.16")
		m.state.Configured, m.state.Phase = true, "available"
		m.pending = installer{URL: "https://example.org/installer.exe"}
		calls := 0
		m.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			if redirect {
				return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"http://example.org/installer.exe"}}, Body: http.NoBody, Request: r}, nil
			}
			return nil, &tls.CertificateVerificationError{Err: errors.New("untrusted")}
		})
		m.Run("install", nil)
		state := waitState(t, m, "available")
		if calls != 1 || state.ManualURL != "" || state.Message == "" {
			t.Fatal(calls, state)
		}
	}
}
