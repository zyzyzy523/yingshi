// Package lan serves the optional password-protected phone viewer.
package lan

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	qrcode "github.com/skip2/go-qrcode"
)

type session struct {
	until    time.Time
	csrf     string
	identity string
}

type pairing struct {
	ticket string
	until  time.Time
}

// Access owns the LAN listener, its settings file, sessions and pairing.
type Access struct {
	path      string
	handler   http.Handler
	localPort int

	mu       sync.RWMutex
	settings map[string]any
	server   *http.Server
	listener net.Listener
	sessions map[string]*session
	failures map[string][]time.Time
	pairing  *pairing
	errText  string
}

// New loads saved settings. The listener is only started by StartSaved.
func New(path string, handler http.Handler, localPort int) *Access {
	access := &Access{
		path: path, handler: handler, localPort: localPort,
		settings: map[string]any{"enabled": false, "port": 8766},
		sessions: map[string]*session{}, failures: map[string][]time.Time{},
	}
	raw, err := os.ReadFile(path)
	if err == nil {
		decoded := map[string]any{}
		if json.Unmarshal(raw, &decoded) == nil {
			for key, value := range decoded {
				access.settings[key] = value
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		access.errText = "网络设置读取失败，请重新保存。"
	}
	return access
}

// StartSaved opens the listener when the saved settings enable it.
func (access *Access) StartSaved() {
	access.mu.Lock()
	defer access.mu.Unlock()
	enabled, _ := access.settings["enabled"].(bool)
	if !enabled {
		return
	}
	if err := access.validate(access.settings); err != nil {
		access.errText = "手机访问未启动：端口不可用或设置无效，请在高级设置中重新保存。"
		return
	}
	port := intValue(access.settings["port"])
	listener, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
	if err != nil {
		access.errText = "手机访问未启动：端口不可用或设置无效，请在高级设置中重新保存。"
		return
	}
	access.listener = listener
	access.server = &http.Server{Handler: access.handler}
	go func(server *http.Server, listener net.Listener) {
		_ = server.Serve(listener)
	}(access.server, listener)
}

func (access *Access) validate(settings map[string]any) error {
	if _, ok := settings["enabled"].(bool); !ok {
		return errors.New("手机访问开关无效")
	}
	port, ok := settings["port"].(int)
	if !ok {
		if number, ok := settings["port"].(float64); ok {
			port = int(number)
		} else if number, ok := settings["port"].(json.Number); ok {
			parsed, err := number.Int64()
			if err != nil {
				return errors.New("端口需为 1024–65535 的整数")
			}
			port = int(parsed)
		} else {
			return errors.New("端口需为 1024–65535 的整数")
		}
	}
	if port < 1024 || port > 65535 {
		return errors.New("端口需为 1024–65535 的整数")
	}
	if port == access.localPort {
		return errors.New("手机端口不能与电脑本机服务端口相同")
	}
	return nil
}

// Configure validates and applies new network settings.
func (access *Access) Configure(value map[string]any) (map[string]any, error) {
	enabled, ok := value["enabled"].(bool)
	if !ok {
		return nil, errors.New("手机访问开关无效")
	}
	password := ""
	if given, ok := value["password"].(string); ok {
		password = given
	} else if value["password"] != nil {
		return nil, errors.New("访问密码过长")
	}
	if len(password) > 256 {
		return nil, errors.New("访问密码过长")
	}
	if password != "" && len(password) < 8 {
		return nil, errors.New("访问密码至少 8 位")
	}
	access.mu.Lock()
	updated := map[string]any{}
	for key, item := range access.settings {
		updated[key] = item
	}
	updated["enabled"] = enabled
	updated["port"] = intValue(value["port"])
	if password != "" {
		salt, err := randomHex(16)
		if err != nil {
			access.mu.Unlock()
			return nil, err
		}
		updated["password_salt"] = salt
		updated["password_hash"] = hex.EncodeToString(pbkdf2SHA256([]byte(password), mustHex(salt), 210000, 32))
	}
	if err := access.validate(updated); err != nil {
		access.mu.Unlock()
		return nil, err
	}
	old := access.server
	replacement := old
	var replacementListener net.Listener
	if enabled && (old == nil || listenerPort(access.listener) != intValue(updated["port"])) {
		port := intValue(updated["port"])
		listener, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", port))
		if err != nil {
			access.mu.Unlock()
			return nil, errors.New("端口已被占用或无法监听，请换一个端口")
		}
		replacementListener = listener
		replacement = &http.Server{Handler: access.handler}
	} else if !enabled {
		replacement = nil
	}
	encoded, err := json.Marshal(updated)
	if err != nil {
		access.mu.Unlock()
		return nil, err
	}
	temporary := access.path + ".tmp"
	if err := os.WriteFile(temporary, encoded, 0o600); err != nil {
		if replacementListener != nil {
			replacementListener.Close()
		}
		access.mu.Unlock()
		return nil, err
	}
	if err := os.Rename(temporary, access.path); err != nil {
		os.Remove(temporary)
		if replacementListener != nil {
			replacementListener.Close()
		}
		access.mu.Unlock()
		return nil, err
	}
	access.settings = updated
	access.server = replacement
	access.listener = replacementListener
	if replacementListener == nil && replacement != nil {
		// Keep the existing listener when only other settings changed.
	} else if replacement != nil && replacementListener != nil {
		go func(server *http.Server, listener net.Listener) { _ = server.Serve(listener) }(replacement, replacementListener)
	}
	access.errText = ""
	access.sessions = map[string]*session{}
	access.failures = map[string][]time.Time{}
	access.pairing = nil
	access.mu.Unlock()
	if old != nil && old != replacement {
		shutdownServer(old)
	}
	return access.Status(), nil
}

func shutdownServer(server *http.Server) {
	_ = server.Close()
}

func listenerPort(listener net.Listener) int {
	if listener == nil {
		return 0
	}
	if address, ok := listener.Addr().(*net.TCPAddr); ok {
		return address.Port
	}
	return 0
}

func intValue(value any) int {
	switch typed := value.(type) {
	case int:
		return typed
	case float64:
		return int(typed)
	case json.Number:
		parsed, _ := typed.Int64()
		return int(parsed)
	}
	return 0
}

func mustHex(value string) []byte {
	decoded, _ := hex.DecodeString(value)
	return decoded
}

func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

func randomToken(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buffer), nil
}

// Status describes the viewer listener for the settings UI.
func (access *Access) Status() map[string]any {
	access.mu.RLock()
	defer access.mu.RUnlock()
	addresses := []string{}
	if access.listener != nil {
		port := listenerPort(access.listener)
		preferred := ""
		candidates := map[string]bool{}
		if connection, err := net.Dial("udp", "8.8.8.8:80"); err == nil {
			if local, ok := connection.LocalAddr().(*net.UDPAddr); ok {
				preferred = local.IP.String()
				candidates[preferred] = true
			}
			connection.Close()
		}
		if interfaces, err := net.Interfaces(); err == nil {
			for _, iface := range interfaces {
				addrs, err := iface.Addrs()
				if err != nil {
					continue
				}
				for _, addr := range addrs {
					if network, ok := addr.(*net.IPNet); ok && network.IP.To4() != nil {
						candidates[network.IP.String()] = true
					}
				}
			}
		}
		names := make([]string, 0, len(candidates))
		for address := range candidates {
			names = append(names, address)
		}
		sort.Slice(names, func(left, right int) bool {
			if (names[left] == preferred) != (names[right] == preferred) {
				return names[left] == preferred
			}
			return names[left] < names[right]
		})
		for _, address := range names {
			ip := net.ParseIP(address)
			if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
				continue
			}
			addresses = append(addresses, fmt.Sprintf("http://%s:%d", address, port))
		}
	}
	port := 8766
	if value, ok := access.settings["port"]; ok {
		port = intValue(value)
	}
	_, passwordSet := access.settings["password_hash"]
	return map[string]any{
		"enabled": access.server != nil, "port": port, "password_set": passwordSet,
		"addresses": addresses, "error": access.errText,
		"transport": "http", "scope": "same-network-viewer",
	}
}

// Login checks a password and returns a new session identity.
func (access *Access) Login(peer string, password any) (string, error) {
	now := time.Now()
	access.mu.Lock()
	for key, attempts := range access.failures {
		if len(attempts) == 0 || now.Sub(attempts[len(attempts)-1]) > time.Minute {
			delete(access.failures, key)
		}
	}
	if len(access.failures) >= 256 {
		if _, known := access.failures[peer]; !known {
			access.mu.Unlock()
			return "", errors.New("登录请求过多，请稍后重试")
		}
	}
	attempts := access.failures[peer]
	filtered := attempts[:0]
	for _, at := range attempts {
		if now.Sub(at) <= time.Minute {
			filtered = append(filtered, at)
		}
	}
	attempts = filtered
	if len(attempts) >= 8 {
		access.failures[peer] = attempts
		access.mu.Unlock()
		return "", errors.New("尝试次数过多，请一分钟后重试")
	}
	access.failures[peer] = append(attempts, now)
	settings := map[string]any{}
	for key, value := range access.settings {
		settings[key] = value
	}
	access.mu.Unlock()
	text, ok := password.(string)
	if !ok || len(text) < 8 || len(text) > 256 {
		return "", nil
	}
	salt, okSalt := settings["password_salt"].(string)
	expected, okHash := settings["password_hash"].(string)
	if !okSalt || !okHash {
		return "", nil
	}
	actual := hex.EncodeToString(pbkdf2SHA256([]byte(text), mustHex(salt), 210000, 32))
	if subtle.ConstantTimeCompare([]byte(actual), []byte(expected)) != 1 {
		return "", nil
	}
	access.mu.Lock()
	defer access.mu.Unlock()
	if !sameSettings(settings, access.settings) || access.server == nil {
		return "", nil
	}
	delete(access.failures, peer)
	return access.newSessionLocked(now)
}

func sameSettings(left, right map[string]any) bool {
	if len(left) != len(right) {
		return false
	}
	for key, value := range left {
		other, ok := right[key]
		if !ok || fmt.Sprint(other) != fmt.Sprint(value) {
			return false
		}
	}
	return true
}

func (access *Access) newSessionLocked(now time.Time) (string, error) {
	access.expireLocked(now)
	for len(access.sessions) >= 64 {
		for key := range access.sessions {
			delete(access.sessions, key)
			break
		}
	}
	identity, err := randomToken(32)
	if err != nil {
		return "", err
	}
	csrf, err := randomToken(32)
	if err != nil {
		return "", err
	}
	access.sessions[identity] = &session{until: now.Add(24 * time.Hour), csrf: csrf, identity: identity}
	return identity, nil
}

// CreatePairing issues a one-time QR ticket for the phone viewer.
func (access *Access) CreatePairing() (map[string]any, error) {
	access.mu.Lock()
	defer access.mu.Unlock()
	if access.server == nil {
		return nil, errors.New("请先开启手机访问并保存设置")
	}
	ticket, err := randomToken(32)
	if err != nil {
		return nil, err
	}
	access.pairing = &pairing{ticket: ticket, until: time.Now().Add(5 * time.Minute)}
	status := access.statusLocked()
	addresses, _ := status["addresses"].([]string)
	links := []map[string]any{}
	for _, address := range addresses {
		link := address + "/join#" + ticket
		png, err := qrcode.Encode(link, qrcode.Medium, 360)
		if err != nil {
			continue
		}
		links = append(links, map[string]any{
			"address": address, "url": link,
			"image": "data:image/png;base64," + base64.StdEncoding.EncodeToString(png),
		})
	}
	return map[string]any{"links": links, "expires_in": 300}, nil
}

func (access *Access) statusLocked() map[string]any {
	// Status takes the read lock; this helper is for callers already holding
	// the write lock, where only the listener address is needed.
	addresses := []string{}
	if access.listener != nil {
		port := listenerPort(access.listener)
		if interfaces, err := net.Interfaces(); err == nil {
			for _, iface := range interfaces {
				addrs, err := iface.Addrs()
				if err != nil {
					continue
				}
				for _, addr := range addrs {
					if network, ok := addr.(*net.IPNet); ok && network.IP.To4() != nil {
						ip := network.IP
						if ip.IsLoopback() || ip.IsLinkLocalUnicast() {
							continue
						}
						addresses = append(addresses, fmt.Sprintf("http://%s:%d", ip.String(), port))
					}
				}
			}
		}
	}
	return map[string]any{"addresses": addresses}
}

// RedeemPairing exchanges a QR ticket for a session.
func (access *Access) RedeemPairing(ticket any) (string, error) {
	access.mu.Lock()
	defer access.mu.Unlock()
	value := access.pairing
	if access.server == nil || value == nil || !value.until.After(time.Now()) {
		return "", nil
	}
	text, ok := ticket.(string)
	if !ok || subtle.ConstantTimeCompare([]byte(text), []byte(value.ticket)) != 1 {
		return "", nil
	}
	access.pairing = nil
	return access.newSessionLocked(time.Now())
}

func (access *Access) expireLocked(now time.Time) {
	for key, value := range access.sessions {
		if value.until.Before(now) {
			delete(access.sessions, key)
		}
	}
}

// Session resolves a viewer cookie.
func (access *Access) Session(cookie string) map[string]any {
	if cookie == "" {
		return nil
	}
	access.mu.Lock()
	defer access.mu.Unlock()
	access.expireLocked(time.Now())
	value, ok := access.sessions[cookie]
	if !ok {
		return nil
	}
	return map[string]any{"until": value.until, "csrf": value.csrf, "identity": value.identity}
}

// Logout invalidates one viewer session.
func (access *Access) Logout(identity string) {
	access.mu.Lock()
	defer access.mu.Unlock()
	delete(access.sessions, identity)
}

// Close stops the listener.
func (access *Access) Close() {
	access.mu.Lock()
	server := access.server
	access.server = nil
	access.listener = nil
	access.sessions = map[string]*session{}
	access.pairing = nil
	access.mu.Unlock()
	if server != nil {
		shutdownServer(server)
	}
}

// pbkdf2SHA256 implements PBKDF2-HMAC-SHA256 (RFC 8018).
func pbkdf2SHA256(password, salt []byte, iterations, keyLength int) []byte {
	hashLength := sha256.Size
	blocks := (keyLength + hashLength - 1) / hashLength
	output := make([]byte, 0, blocks*hashLength)
	for block := 1; block <= blocks; block++ {
		mac := hmac.New(sha256.New, password)
		mac.Write(salt)
		mac.Write([]byte{byte(block >> 24), byte(block >> 16), byte(block >> 8), byte(block)})
		current := mac.Sum(nil)
		result := append([]byte(nil), current...)
		for index := 1; index < iterations; index++ {
			mac = hmac.New(sha256.New, password)
			mac.Write(current)
			current = mac.Sum(nil)
			for offset := range result {
				result[offset] ^= current[offset]
			}
		}
		output = append(output, result...)
	}
	return output[:keyLength]
}

// CookieName is the viewer session cookie.
const CookieName = "yingshi_session"

// LoginHTML is the password entry page.
const LoginHTML = `<!doctype html><html lang="zh-CN"><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>好看视频 · 手机访问</title>
<style>body{background:#111216;color:#f4f5f7;font:16px system-ui;margin:0;padding:12vh 24px}
main{max-width:340px;margin:auto}input,button{box-sizing:border-box;width:100%;padding:14px;
margin:12px 0;border-radius:10px;border:1px solid #3c424e;background:#222630;color:inherit}
button{background:#2ce5ac;color:#10241d;font-weight:700}p{color:#a5adba;line-height:1.8}</style>
<main><h1>好看视频</h1><p>在电脑端「高级设置」扫码免密进入，也可输入已设置的访问密码。</p>
<form method="post" action="/api/login"><input name="password" type="password" required
autocomplete="current-password" minlength="8" maxlength="256" placeholder="访问密码">
<button>进入观看</button></form><p>请保持电脑上的好看视频运行。</p></main></html>`

// JoinHTML is the one-time QR landing page.
const JoinHTML = `<!doctype html><html lang="zh-CN"><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1"><title>好看视频 · 扫码进入</title>
<style>body{background:#111216;color:#f4f5f7;font:16px system-ui;margin:0;padding:15vh 24px}
main{max-width:360px;margin:auto}p{color:#a5adba;line-height:1.8}a{color:#2ce5ac}</style>
<main><h1>好看视频</h1><p id="joinStatus" role="status">正在连接电脑，准备进入观看…</p>
<a href="/login" id="joinLogin" hidden>使用密码登录</a></main><script src="/join.js"></script></html>`
