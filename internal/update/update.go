// Package update checks the publisher's manifest and opens verified installers.
package update

import (
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const manifestURL = "https://boxtest.s3.bitiful.net/dist/version.json"
const maxInstaller = 1 << 30

// Both the original mirror and GitHub use versioned installer names.
var packageName = regexp.MustCompile(`^(?:好看视频|YingShi)-([0-9]+\.[0-9]+\.[0-9]+)-(macos-arm64\.dmg|macos-x64\.dmg|Windows-x64-Setup\.exe)$`)

var errRedirect = errors.New("更新地址重定向无效")

type State struct {
	Current    string `json:"current"`
	Latest     string `json:"latest"`
	Configured bool   `json:"configured"`
	Phase      string `json:"phase"`
	Message    string `json:"message"`
	Notes      string `json:"notes"`
	Progress   *int   `json:"progress"`
	ManualURL  string `json:"manual_url,omitempty"`
}

type installer struct {
	Version string `json:"version"`
	URL     string `json:"url"`
	Size    int64  `json:"size"`
	SHA256  string `json:"sha256"`
}

type Manager struct {
	mu                sync.Mutex
	state             State
	pending           installer
	platform, address string
	client            http.Client
	open              func(string) error
}

func New(current string) *Manager {
	platform := map[string]string{
		"darwin/arm64": "macos-arm64", "darwin/amd64": "macos-x64", "windows/amd64": "windows-x64",
	}[runtime.GOOS+"/"+runtime.GOARCH]
	return &Manager{
		state:    State{Current: current, Phase: "idle", Configured: platform != ""},
		platform: platform, address: manifestURL, open: openInstaller,
		client: http.Client{CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 || !validURL(req.URL) {
				return errRedirect
			}
			return nil
		}},
	}
}

func validURL(u *url.URL) bool {
	return u != nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil
}

// Never display signed redirect URLs or proxy credentials in the UI.
type connectionError struct{ message string }

func (e *connectionError) Error() string { return e.message }

func requestError(label, host string, err error) error {
	if errors.Is(err, errRedirect) {
		return errRedirect
	}
	var target *url.Error
	if errors.As(err, &target) {
		if u, parseErr := url.Parse(target.URL); parseErr == nil && validURL(u) {
			host = u.Hostname()
		}
	}
	var cert *tls.CertificateVerificationError
	var dns *net.DNSError
	var network net.Error
	reason := "连接失败，请检查网络或代理设置"
	switch {
	case errors.As(err, &cert):
		return fmt.Errorf("%s（%s）证书验证失败，已停止更新", label, host)
	case errors.As(err, &dns):
		reason = "域名解析失败，请检查 DNS 或代理设置"
	case errors.As(err, &network) && network.Timeout():
		reason = "连接超时，请检查网络或代理设置"
	}
	return &connectionError{fmt.Sprintf("%s（%s）%s", label, host, reason)}
}

func (m *Manager) get(address string, download bool) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodGet, address, nil)
	if err != nil || !validURL(req.URL) {
		return nil, errors.New("更新地址必须使用 HTTPS")
	}
	req.Header.Set("Cache-Control", "no-cache")
	client := m.client
	client.Timeout = 15 * time.Second
	label := "版本服务器"
	if download {
		label = "安装包下载服务器"
		client.Timeout = 30 * time.Minute
		if client.Transport == nil {
			transport := http.DefaultTransport.(*http.Transport).Clone()
			transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext
			transport.ResponseHeaderTimeout = 20 * time.Second
			transport.DisableKeepAlives = true
			configureInstallerProxy(transport)
			client.Transport = transport
		}
	}
	// Retry only before receiving the installer body. Restart from the
	// manifest URL so GitHub can issue a fresh signed asset redirect.
	for attempt := 0; ; attempt++ {
		resp, err := client.Do(req)
		if err != nil {
			failure := requestError(label, req.URL.Hostname(), err)
			var connection *connectionError
			if !download || attempt > 0 || !errors.As(failure, &connection) {
				return nil, failure
			}
		} else if resp.StatusCode == http.StatusOK {
			return resp, nil
		} else {
			resp.Body.Close()
			code := resp.StatusCode
			if !download || attempt > 0 || (code != 408 && code != 502 && code != 503 && code != 504) {
				return nil, fmt.Errorf("%s（%s）返回 HTTP %d，请稍后重试", label, resp.Request.URL.Hostname(), code)
			}
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func versionParts(version string) ([]int, error) {
	fields := strings.Split(strings.TrimPrefix(strings.TrimSpace(version), "v"), ".")
	parts := make([]int, 3)
	if len(fields) != 3 {
		return nil, errors.New("版本号应为三段数字")
	}
	for i, field := range fields {
		n, err := strconv.ParseUint(field, 10, 16)
		if err != nil {
			return nil, errors.New("版本号无效")
		}
		parts[i] = int(n)
	}
	return parts, nil
}

func (m *Manager) check(current string) (installer, string, error) {
	resp, err := m.get(m.address+"?_="+strconv.FormatInt(time.Now().UnixNano(), 10), false)
	if err != nil {
		return installer{}, "", err
	}
	defer resp.Body.Close()
	const limit = 1 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var manifest struct {
		Platforms map[string]installer `json:"platforms"`
		Notes     string               `json:"notes"`
	}
	if err != nil || len(raw) > limit || json.Unmarshal(raw, &manifest) != nil {
		return installer{}, "", errors.New("无法读取 version.json，请检查版本文件格式")
	}
	item, ok := manifest.Platforms[m.platform]
	if !ok {
		return installer{}, "", fmt.Errorf("版本文件缺少 %s 安装包", m.platform)
	}
	remote, err := versionParts(item.Version)
	item.Version = strings.TrimPrefix(strings.TrimSpace(item.Version), "v")
	if err != nil {
		return installer{}, "", err
	}
	local, err := versionParts(current)
	if err != nil {
		return installer{}, "", err
	}
	if slices.Compare(remote, local) <= 0 {
		return installer{}, "", nil
	}
	u, err := url.Parse(item.URL)
	if err != nil || !validURL(u) {
		return installer{}, "", errors.New("安装包地址必须使用 HTTPS")
	}
	if match := packageName.FindStringSubmatch(filepath.Base(u.Path)); match != nil {
		expected := m.platform + ".dmg"
		if m.platform == "windows-x64" {
			expected = "Windows-x64-Setup.exe"
		}
		if match[1] != item.Version || match[2] != expected {
			return installer{}, "", errors.New("安装包文件名与目标版本或平台不符，请检查版本文件")
		}
	}
	item.SHA256 = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item.SHA256)), "sha256:")
	hash, err := hex.DecodeString(item.SHA256)
	if err != nil || len(hash) != sha256.Size || item.Size < 0 || item.Size > maxInstaller {
		return installer{}, "", errors.New("版本文件中的安装包大小或 SHA-256 无效")
	}
	return item, manifest.Notes, nil
}

// Run starts at most one job. Only an explicit install can use the last checked
// installer. Neither its URL nor the expected hash comes from the web view.
func (m *Manager) Run(action string, shutdown func()) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if action == "status" {
		return m.state, nil
	}
	if !m.state.Configured {
		return m.state, errors.New("当前平台不支持安装更新")
	}
	switch m.state.Phase {
	case "checking", "downloading", "opening", "opened":
		return m.state, nil
	}
	switch action {
	case "check":
		m.state = State{Current: m.state.Current, Configured: true, Phase: "checking"}
		m.pending = installer{}
		go func(current string) {
			item, notes, err := m.check(current)
			m.mu.Lock()
			defer m.mu.Unlock()
			if err != nil {
				m.state.Phase, m.state.Message = "error", err.Error()
			} else if item.Version == "" {
				m.state.Phase = "latest"
			} else {
				m.pending = item
				m.state.Phase, m.state.Latest, m.state.Notes = "available", item.Version, notes
			}
		}(m.state.Current)
	case "install":
		if m.state.Phase != "available" {
			return m.state, errors.New("请先检查新版本")
		}
		m.state.Phase, m.state.Message, m.state.Progress = "downloading", "", nil
		m.state.ManualURL = ""
		go func(item installer) {
			err := m.install(item)
			m.mu.Lock()
			if err != nil {
				m.state.Phase, m.state.Message = "available", err.Error()
				var connection *connectionError
				if errors.As(err, &connection) {
					m.state.ManualURL = item.URL
				}
			} else {
				m.state.Phase = "opened"
			}
			m.mu.Unlock()
			if err == nil && shutdown != nil {
				shutdown()
			}
		}(m.pending)
	default:
		return m.state, errors.New("未知更新操作")
	}
	return m.state, nil
}

func (m *Manager) install(item installer) error {
	resp, err := m.get(item.URL, true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	total := item.Size
	if total == 0 {
		total = resp.ContentLength
	}
	if total > maxInstaller || (resp.ContentLength >= 0 && total != resp.ContentLength) {
		return errors.New("安装包大小与版本文件不符，已停止更新")
	}
	dir, err := os.MkdirTemp("", "YingShi-update-")
	if err != nil {
		return errors.New("无法创建更新目录")
	}
	opened := false
	defer func() {
		if !opened {
			os.RemoveAll(dir)
		}
	}()
	name := "YingShi.dmg"
	if m.platform == "windows-x64" {
		name = "YingShi-Setup.exe"
	}
	path := filepath.Join(dir, name)
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return errors.New("无法保存安装包")
	}
	sum := sha256.New()
	limit := int64(maxInstaller)
	if total > 0 {
		limit = total
	}
	reader := io.LimitReader(resp.Body, limit+1)
	written, err := io.Copy(io.MultiWriter(file, sum, &progressWriter{manager: m, total: total}), reader)
	closeErr := file.Close()
	if err != nil || closeErr != nil || written == 0 || written > limit || total > 0 && written != total {
		return errors.New("安装包下载不完整，请重试")
	}
	if hex.EncodeToString(sum.Sum(nil)) != item.SHA256 {
		return errors.New("安装包 SHA-256 校验失败，已停止更新")
	}
	m.mu.Lock()
	m.state.Phase = "opening"
	m.mu.Unlock()
	if err := m.open(path); err != nil {
		return errors.New("无法打开安装包，请重试")
	}
	opened = true
	return nil
}

type progressWriter struct {
	manager        *Manager
	written, total int64
}

func (p *progressWriter) Write(data []byte) (int, error) {
	p.written += int64(len(data))
	if p.total > 0 {
		value := int(min(100, p.written*100/p.total))
		p.manager.mu.Lock()
		p.manager.state.Progress = &value
		p.manager.mu.Unlock()
	}
	return len(data), nil
}

func openInstaller(path string) error {
	if runtime.GOOS == "darwin" {
		return exec.Command("/usr/bin/open", path).Run()
	}
	cmd := exec.Command(path)
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}
