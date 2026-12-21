// Package appconfig owns the source configuration, script cache and
// subscription state files.
package appconfig

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"yingshi/internal/apppaths"
	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/tvbox"
)

// ConfigLock serializes configuration reads and writes. It is never held
// recursively.
var ConfigLock sync.RWMutex

// SubscriptionLock serializes subscription downloads and writes.
var SubscriptionLock sync.Mutex

// Replacer lets the source manager drop live plugin instances when the
// configuration changes.
type Replacer interface {
	// Clear drops loaded sources and returns the old instances.
	Clear() []any
	// Close shuts the removed sources down.
	Close(removed []any)
}

func text(value any) string {
	if value == nil {
		return ""
	}
	return jsonutil.Text(value)
}

// Load reads web_sources.json, creating an empty configuration on first run.
func Load() (map[string]any, error) {
	ConfigLock.RLock()
	defer ConfigLock.RUnlock()
	return loadUnlocked()
}

// LoadLocked reads the configuration while the caller already holds
// ConfigLock. Go's RWMutex is not reentrant, so nested locks must be avoided.
func LoadLocked() (map[string]any, error) { return loadUnlocked() }

func loadUnlocked() (map[string]any, error) {
	if err := os.MkdirAll(apppaths.SourceDir(), 0o755); err != nil {
		return nil, err
	}
	path := apppaths.ConfigPath()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		initial := map[string]any{"sources": []any{}, "parsers": []any{}, "default_parser": ""}
		encoded, encodeErr := jsonutil.MarshalIndent(initial)
		if encodeErr != nil {
			return nil, encodeErr
		}
		if writeErr := os.WriteFile(path, encoded, 0o644); writeErr != nil && !errors.Is(writeErr, fs.ErrExist) {
			return nil, writeErr
		}
		return initial, nil
	}
	if err != nil {
		return nil, err
	}
	return jsonutil.DecodeObject(raw)
}

// LocalPath resolves a configured local source script path.
func LocalPath(value string) (string, error) {
	expanded := expandHome(value)
	if filepath.IsAbs(expanded) {
		resolved, err := resolvePath(expanded)
		if err != nil || !isFile(resolved) {
			return "", errors.New("本地站源文件不存在，请填写具体文件的完整路径")
		}
		return resolved, nil
	}
	candidates := []string{
		filepath.Join(apppaths.DataRoot, value),
		filepath.Join(apppaths.ResourceRoot, value),
	}
	for _, candidate := range candidates {
		if resolved, err := resolvePath(candidate); err == nil && isFile(resolved) {
			return resolved, nil
		}
	}
	if filepath.Dir(value) == "." {
		for _, candidate := range []string{
			filepath.Join(apppaths.DataRoot, "source_py", value),
			filepath.Join(apppaths.ResourceRoot, "source_py", value),
		} {
			if resolved, err := resolvePath(candidate); err == nil && isFile(resolved) {
				return resolved, nil
			}
		}
	}
	return "", errors.New("本地站源文件不存在；其他目录请填写完整文件路径，也可使用 source_py/文件名.py")
}

func expandHome(value string) string {
	if strings.HasPrefix(value, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, value[2:])
		}
	}
	return value
}

func resolvePath(value string) (string, error) {
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved, nil
	}
	return absolute, nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func within(child, root string) bool {
	resolvedRoot, err := resolvePath(root)
	if err != nil {
		return false
	}
	relative, err := filepath.Rel(resolvedRoot, child)
	if err != nil {
		return false
	}
	return relative == "." || (relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)))
}

// ReadRemote fetches a remote document with the standard size limit.
func ReadRemote(address string, limit int64, headers map[string]string) ([]byte, string, error) {
	return httpx.ReadRemote(address, limit, headers)
}

// WriteScriptCache atomically stores a downloaded script.
func WriteScriptCache(path string, raw []byte) error {
	suffix, err := randomHex(6)
	if err != nil {
		return err
	}
	temporary := path + "." + suffix + ".tmp"
	if err := os.WriteFile(temporary, raw, 0o644); err != nil {
		return err
	}
	defer os.Remove(temporary)
	return os.Rename(temporary, path)
}

func randomHex(size int) (string, error) {
	buffer := make([]byte, size)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return hex.EncodeToString(buffer), nil
}

var moduleImport = regexp.MustCompile(`(\bfrom\s*['"])(\.[^'"]+)(['"])`)

// RemoteModule downloads an ESM script and its relative static imports.
func RemoteModule(address string, cache string, seen map[string]bool) (string, error) {
	return remoteModule(context.Background(), address, cache, seen)
}

func remoteModule(ctx context.Context, address string, cache string, seen map[string]bool) (string, error) {
	if seen == nil {
		seen = map[string]bool{}
	}
	if seen[address] {
		return "", errors.New("远程 JS 依赖循环；请改用本地项目")
	}
	if len(seen) >= 12 {
		return "", errors.New("远程 JS 依赖超过 12 个文件")
	}
	seen[address] = true
	raw, final, err := httpx.ReadRemoteContext(ctx, address, 2*1024*1024, nil)
	if err != nil {
		return "", err
	}
	content := strings.TrimPrefix(string(raw), "\uFEFF")
	lower := strings.ToLower(strings.TrimLeft(content, " \t\r\n"))
	if strings.HasPrefix(lower, "<html") || strings.HasPrefix(lower, "<!doctype") {
		return "", errors.New("远程 JS 地址返回了网页")
	}
	sum := sha256.Sum256([]byte(address))
	path := filepath.Join(cache, hex.EncodeToString(sum[:])+".mjs")
	var replaceErr error
	content = moduleImport.ReplaceAllStringFunc(content, func(match string) string {
		if replaceErr != nil {
			return match
		}
		groups := moduleImport.FindStringSubmatch(match)
		dependencyURL := tvbox.JoinURL(final, groups[2])
		dependency, err := remoteModule(ctx, dependencyURL, cache, seen)
		if err != nil {
			replaceErr = err
			return match
		}
		return groups[1] + "./" + filepath.Base(dependency) + groups[3]
	})
	if replaceErr != nil {
		return "", replaceErr
	}
	if err := WriteScriptCache(path, []byte(content)); err != nil {
		return "", err
	}
	return path, nil
}

// ScriptPath returns a local executable path for a configured source,
// downloading and caching remote scripts when needed.
func ScriptPath(source map[string]any) (string, error) {
	return ScriptPathContext(context.Background(), source)
}

// ScriptPathContext resolves a script and cancels pending downloads with ctx.
func ScriptPathContext(ctx context.Context, source map[string]any) (string, error) {
	location := text(source["path"])
	if location == "" {
		location = text(source["url"])
	}
	if !strings.HasPrefix(location, "http://") && !strings.HasPrefix(location, "https://") {
		return LocalPath(location)
	}
	valid, err := httpx.ValidURL(location)
	if err != nil {
		return "", err
	}
	cache := filepath.Join(apppaths.WorkDir(), "sources")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		return "", err
	}
	if text(source["type"]) == "js" {
		return remoteModule(ctx, valid, cache, nil)
	}
	sum := sha256.Sum256([]byte(location))
	path := filepath.Join(cache, hex.EncodeToString(sum[:])+".py")
	raw, _, err := httpx.ReadRemoteContext(ctx, valid, 2*1024*1024, nil)
	if err != nil {
		return "", err
	}
	trimmed := strings.TrimSpace(string(raw))
	lower := strings.ToLower(strings.TrimLeft(trimmed, " \t\r\n"))
	if trimmed == "" || strings.HasPrefix(lower, "<!doctype") || strings.HasPrefix(lower, "<html") {
		return "", errors.New("远程站源地址返回了空文件或网页，请填写脚本直链")
	}
	if err := WriteScriptCache(path, raw); err != nil {
		return "", err
	}
	return path, nil
}

func list(value any) []any {
	items, _ := value.([]any)
	return items
}

func object(value any) map[string]any {
	item, _ := value.(map[string]any)
	return item
}

// Validate checks a normalized configuration.
func Validate(cfg map[string]any) error {
	if _, ok := cfg["sources"].([]any); !ok {
		return errors.New("配置需要 sources 数组")
	}
	parsers, present := cfg["parsers"]
	parserList := []any{}
	if present && parsers != nil {
		var ok bool
		parserList, ok = parsers.([]any)
		if !ok {
			return errors.New("parsers 需要是数组")
		}
	}
	parserIDs := map[string]bool{}
	for _, item := range parserList {
		parser, ok := item.(map[string]any)
		key, keyOK := parser["key"].(string)
		if !ok || !keyOK || key == "" || parserIDs[key] {
			return errors.New("解析接口标识必须唯一且非空")
		}
		parserIDs[key] = true
		if text(parser["type"]) != "unsupported" {
			if _, err := httpx.ValidURL(strings.ReplaceAll(text(parser["url"]), "{url}", "test")); err != nil {
				return err
			}
		}
		kind := text(parser["type"])
		if kind == "" {
			kind = "json"
		}
		if kind != "json" && kind != "web" && kind != "unsupported" {
			return errors.New("解析接口类型应为 json 或 web")
		}
		if _, err := httpx.CleanHeaders(parser["headers"]); err != nil {
			return err
		}
	}
	if text(cfg["default_parser"]) != "" && !parserIDs[text(cfg["default_parser"])] {
		return errors.New("默认解析接口不存在")
	}
	seen := map[string]bool{}
	for _, item := range cfg["sources"].([]any) {
		source, ok := item.(map[string]any)
		key, keyOK := source["key"].(string)
		if !ok || !keyOK || key == "" || seen[key] {
			return errors.New("站源 key 必须唯一且非空")
		}
		seen[key] = true
		switch text(source["type"]) {
		case "python", "js":
			location := text(source["path"])
			if location == "" {
				location = text(source["url"])
			}
			if strings.HasPrefix(location, "http://") || strings.HasPrefix(location, "https://") {
				if _, err := httpx.ValidURL(location); err != nil {
					return err
				}
			} else if _, err := LocalPath(location); err != nil {
				return err
			}
		case "api":
			if _, err := httpx.ValidURL(text(source["api"])); err != nil {
				return err
			}
			if _, err := httpx.CleanHeaders(source["header"]); err != nil {
				return err
			}
			format := text(source["api_format"])
			if format == "" {
				format = "json"
			}
			if format != "json" && format != "xml" {
				return errors.New("API 格式应为 json 或 xml")
			}
			mode := text(source["api_mode"])
			if mode == "" {
				mode = "cms"
			}
			if mode != "cms" && mode != "tvbox4" {
				return errors.New("API 模式应为 cms 或 tvbox4")
			}
		case "jar", "unsupported":
			if source["api"] != nil {
				if _, ok := source["api"].(string); !ok {
					return errors.New("JAR 站源配置无效")
				}
			}
			if source["jar"] != nil {
				if _, ok := source["jar"].(string); !ok {
					return errors.New("JAR 站源配置无效")
				}
			}
		default:
			return errors.New("站源类型应为 python/js/api/jar")
		}
		if parser := text(source["parser"]); parser != "" && parser != "none" && !parserIDs[parser] {
			return errors.New("站源选用的解析接口不存在")
		}
		runtime := text(source["runtime"])
		if runtime == "" {
			runtime = "esm"
		}
		if runtime != "esm" && runtime != "drpy" {
			return errors.New("JS 运行方式应为 esm 或 drpy")
		}
		if mode := text(source["parse_mode"]); mode != "" && mode != "auto" && mode != "always" {
			return errors.New("解析方式应为 auto 或 always")
		}
	}
	return nil
}

// WriteAtomic writes JSON through a temporary file and rename.
func WriteAtomic(path string, value any) error {
	raw, err := jsonutil.MarshalIndent(value)
	if err != nil {
		return err
	}
	suffix, err := randomHex(6)
	if err != nil {
		return err
	}
	temporary := path + "." + suffix + ".tmp"
	if err := os.WriteFile(temporary, raw, 0o644); err != nil {
		return err
	}
	defer os.Remove(temporary)
	return os.Rename(temporary, path)
}

// ReplaceSourceConfig writes cfg and drops live source instances.
func ReplaceSourceConfig(cfg map[string]any, replacer Replacer) ([]any, error) {
	ConfigLock.Lock()
	err := WriteAtomic(apppaths.ConfigPath(), cfg)
	ConfigLock.Unlock()
	if err != nil {
		return nil, err
	}
	if replacer == nil {
		return nil, nil
	}
	return replacer.Clear(), nil
}

// SaveSourceConfig persists cfg and closes replaced plugin processes.
func SaveSourceConfig(cfg map[string]any, replacer Replacer) error {
	removed, err := ReplaceSourceConfig(cfg, replacer)
	if err != nil {
		return err
	}
	if replacer != nil {
		replacer.Close(removed)
	}
	return nil
}

// ReadConfigURL loads a subscription document, following url lists (up to
// five levels).
func ReadConfigURL(address, line string, catalog map[string]any) (map[string]any, error) {
	seen := map[string]bool{}
	for depth := 0; depth < 5; depth++ {
		if seen[address] {
			return nil, errors.New("多线路订阅存在循环引用")
		}
		seen[address] = true
		raw, final, err := ReadRemote(address, 8*1024*1024, map[string]string{"Cache-Control": "no-cache", "Pragma": "no-cache"})
		if err != nil {
			return nil, err
		}
		if final != address && seen[final] {
			return nil, errors.New("多线路订阅存在循环重定向")
		}
		seen[final] = true
		imported, err := tvbox.LoadDocument(raw)
		if err != nil {
			return nil, err
		}
		if _, ok := imported["sources"]; ok {
			normalized, err := tvbox.Normalize(imported, final)
			if err != nil {
				return nil, err
			}
			if err := Validate(normalized); err != nil {
				return nil, err
			}
			return normalized, nil
		}
		if _, ok := imported["sites"]; ok {
			normalized, err := tvbox.Normalize(imported, final)
			if err != nil {
				return nil, err
			}
			if err := Validate(normalized); err != nil {
				return nil, err
			}
			return normalized, nil
		}
		choices, ok := imported["urls"].([]any)
		if !ok || len(choices) == 0 {
			return nil, errors.New("配置应含 sources、TVBox sites 或多线路 urls 数组")
		}
		lines := []map[string]any{}
		for index, item := range choices {
			choice, ok := item.(map[string]any)
			rawAddress, addressOK := choice["url"].(string)
			if !ok || !addressOK {
				return nil, errors.New("订阅线路需要 name / url 对象")
			}
			absolute, err := httpx.ValidURL(tvbox.JoinURL(final, rawAddress))
			if err != nil {
				return nil, err
			}
			duplicate := false
			for _, existing := range lines {
				if existing["url"] == absolute {
					duplicate = true
					break
				}
			}
			if duplicate {
				continue
			}
			name := text(choice["name"])
			if name == "" {
				name = "线路 " + itoa(index+1)
			}
			lines = append(lines, map[string]any{"name": name, "url": absolute})
		}
		selected := map[string]any(nil)
		if depth == 0 && line != "" {
			for _, item := range lines {
				if item["url"] == line {
					selected = item
					break
				}
			}
		} else if len(lines) > 0 {
			selected = lines[0]
		}
		if selected == nil {
			return nil, errors.New("已选订阅线路不在最新列表中，请重新选择线路并保存")
		}
		if catalog != nil && depth == 0 {
			items := make([]any, len(lines))
			for index, item := range lines {
				items[index] = item
			}
			catalog["lines"] = items
			catalog["line"] = selected["url"]
		}
		address = selected["url"].(string)
	}
	return nil, errors.New("多线路订阅嵌套超过 5 层")
}

func itoa(value int) string { return strconv.Itoa(value) }

// SourceEnabled reports whether a source participates in browsing/search.
func SourceEnabled(source map[string]any) bool {
	if tvbox.SourceUnavailable(source) != "" {
		return false
	}
	enabled := "true"
	if value, ok := source["enabled"]; ok {
		enabled = strings.ToLower(text(value))
	}
	return enabled != "0" && enabled != "false"
}

// PreserveAvailability keeps the local enabled flags across a config reload.
func PreserveAvailability(incoming, local map[string]any) map[string]any {
	availability := map[string]any{}
	for _, item := range list(local["sources"]) {
		source := object(item)
		if value, ok := source["enabled"]; ok {
			availability[text(source["key"])] = value
		}
	}
	for _, item := range list(incoming["sources"]) {
		source := object(item)
		if value, ok := availability[text(source["key"])]; ok {
			source["enabled"] = value
		}
	}
	return incoming
}

// ReadSubscriptionState loads source_subscription.json, migrating the old
// single-subscription format.
func ReadSubscriptionState() (map[string]any, error) {
	path := apppaths.SubscriptionPath()
	ConfigLock.RLock()
	defer ConfigLock.RUnlock()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{"active": "", "profiles": map[string]any{}}, nil
	}
	if err != nil {
		return nil, err
	}
	stored, err := jsonutil.DecodeObject(raw)
	if err != nil {
		return nil, err
	}
	if _, ok := stored["profiles"]; ok {
		return stored, nil
	}
	address := text(stored["url"])
	delete(stored, "url")
	profiles := map[string]any{}
	if address != "" {
		profiles[address] = stored
	}
	return map[string]any{"active": address, "profiles": profiles}, nil
}

// SubscriptionSettings summarizes the active subscription for the UI.
func SubscriptionSettings(state map[string]any) map[string]any {
	if state == nil {
		var err error
		state, err = ReadSubscriptionState()
		if err != nil {
			state = map[string]any{"active": "", "profiles": map[string]any{}}
		}
	}
	address := text(state["active"])
	profiles := object(state["profiles"])
	current := object(profiles[address])
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	enabled := false
	if value, ok := current["enabled"].(bool); ok {
		enabled = value
	}
	lastSuccess := 0
	if value, ok := current["last_success"]; ok {
		lastSuccess = jsonutil.Int(value, 0)
	}
	lines := []any{}
	if value, ok := current["lines"].([]any); ok {
		lines = value
	}
	return map[string]any{
		"url": address, "enabled": enabled,
		"line": text(current["line"]), "lines": lines,
		"last_success": lastSuccess, "error": text(current["error"]),
		"subscriptions": names,
	}
}

// UpdateSubscription performs add/switch/save/refresh/legacy actions.
func UpdateSubscription(value map[string]any, startup bool, replacer Replacer) (map[string]any, error) {
	SubscriptionLock.Lock()
	defer SubscriptionLock.Unlock()
	state, err := ReadSubscriptionState()
	if err != nil {
		return nil, err
	}
	current := text(state["active"])
	profiles := object(state["profiles"])
	if profiles == nil {
		profiles = map[string]any{}
		state["profiles"] = profiles
	}
	address := current
	action := "legacy"
	if value == nil {
		action = "refresh"
	} else if given, ok := value["action"].(string); ok && given != "" {
		action = given
	}
	if action != "add" && action != "switch" && action != "save" && action != "refresh" && action != "legacy" {
		return nil, errors.New("未知订阅操作")
	}
	if action != "refresh" {
		requested := any(current)
		if value != nil {
			if given, ok := value["url"]; ok {
				requested = given
			}
		}
		textAddress, ok := requested.(string)
		if !ok {
			return nil, errors.New("订阅地址必须为字符串")
		}
		address = strings.TrimSpace(textAddress)
		if address != "" {
			if _, err := httpx.ValidURL(address); err != nil {
				return nil, err
			}
		}
		if action != "legacy" && address == "" {
			return nil, errors.New("请填写订阅地址")
		}
	}
	if action == "add" {
		if _, ok := profiles[address]; ok {
			return nil, errors.New("此订阅地址已添加")
		}
	}
	if action == "switch" {
		if _, ok := profiles[address]; !ok {
			return nil, errors.New("未找到该订阅")
		}
	}
	if action == "save" && address != current {
		return nil, errors.New("当前订阅已变化，请重新打开源管理")
	}
	profile := map[string]any{}
	if existing, ok := profiles[address].(map[string]any); ok {
		for key, item := range existing {
			profile[key] = item
		}
	}
	enabled := true
	if given, ok := profile["enabled"].(bool); ok {
		enabled = given
	}
	line := text(profile["line"])
	requestedLine := line
	if action == "save" || action == "legacy" {
		enabledValue, ok := value["enabled"].(bool)
		if !ok {
			return nil, errors.New("请选择是否开启启动更新")
		}
		enabled = enabledValue
		if enabled && address == "" {
			return nil, errors.New("请填写订阅地址")
		}
		if given, ok := value["line"]; ok {
			requested, ok := given.(string)
			if !ok {
				return nil, errors.New("订阅线路地址必须为字符串")
			}
			requestedLine = requested
		}
		if requestedLine != "" {
			if _, err := httpx.ValidURL(requestedLine); err != nil {
				return nil, err
			}
		}
	}
	if startup {
		activeEnabled := false
		if entry, ok := profiles[current].(map[string]any); ok {
			activeEnabled, _ = entry["enabled"].(bool)
		}
		if current == "" || !activeEnabled {
			return nil, nil
		}
	}
	if action == "refresh" && address == "" {
		return nil, errors.New("请先添加订阅")
	}
	activate := action != "add" || current == ""
	download := action == "switch" || action == "refresh" || (action == "add" && activate) ||
		(action == "legacy" && enabled) || (action == "save" && requestedLine != line)
	path := apppaths.SubscriptionPath()
	var latest map[string]any
	if download {
		catalog := map[string]any{"lines": []any{}, "line": ""}
		latest, err = ReadConfigURL(address, requestedLine, catalog)
		if err != nil {
			if action == "refresh" {
				if entry, ok := profiles[address].(map[string]any); ok {
					entry["error"] = "更新失败，继续使用上次配置。" + err.Error()
				}
				ConfigLock.Lock()
				writeErr := WriteAtomic(path, state)
				ConfigLock.Unlock()
				if writeErr != nil {
					return nil, writeErr
				}
			}
			return nil, err
		}
		for key, item := range catalog {
			profile[key] = item
		}
		profile["last_success"] = time.Now().Unix()
		profile["error"] = ""
	} else if action == "legacy" {
		profile["line"] = requestedLine
		profile["error"] = ""
	}
	profile["enabled"] = enabled

	var removed []any
	ConfigLock.Lock()
	cfg, err := loadUnlocked()
	if err != nil {
		ConfigLock.Unlock()
		return nil, err
	}
	switching := activate && address != current
	if switching && current != "" {
		availability := map[string]any{}
		for _, item := range list(cfg["sources"]) {
			source := object(item)
			if value, ok := source["enabled"]; ok {
				availability[text(source["key"])] = value
			}
		}
		if entry, ok := profiles[current].(map[string]any); ok {
			entry["availability"] = availability
		}
	}
	if latest != nil {
		if !switching || current == "" {
			latest = PreserveAvailability(latest, cfg)
		} else {
			availability := object(profile["availability"])
			for _, item := range list(latest["sources"]) {
				source := object(item)
				if value, ok := availability[text(source["key"])]; ok {
					source["enabled"] = value
				}
			}
		}
	}
	if address != "" {
		profiles[address] = profile
	}
	if activate {
		state["active"] = address
	}
	var previous []byte
	if latest != nil {
		if raw, err := os.ReadFile(path); err == nil {
			previous = raw
		}
	}
	if err := WriteAtomic(path, state); err != nil {
		ConfigLock.Unlock()
		return nil, err
	}
	if latest != nil {
		if err := WriteAtomic(apppaths.ConfigPath(), latest); err != nil {
			if previous == nil {
				os.Remove(path)
			} else {
				_ = WriteScriptCache(path, previous)
			}
			ConfigLock.Unlock()
			return nil, err
		}
		if replacer != nil {
			removed = replacer.Clear()
		}
		cfg = latest
	}
	ConfigLock.Unlock()
	if replacer != nil {
		replacer.Close(removed)
	}
	return map[string]any{
		"subscription": SubscriptionSettings(state),
		"config":       cfg,
		"warnings":     tvbox.CompatibilityWarnings(cfg),
	}, nil
}

// StartRefresh performs the startup subscription refresh in the background.
// The returned wait group is done once the refresh finished (or was skipped).
func StartRefresh(replacer Replacer, logf func(string)) *sync.WaitGroup {
	group := &sync.WaitGroup{}
	group.Add(1)
	go func() {
		defer group.Done()
		if _, err := UpdateSubscription(nil, true, replacer); err != nil {
			if logf != nil {
				logf("总 JSON 订阅未更新，保留本地配置：" + err.Error())
			}
		}
	}()
	return group
}

// ParserURL injects a media address into a configured parser endpoint.
func ParserURL(parser map[string]any, value string) string {
	encoded := strings.ReplaceAll(url.QueryEscape(value), "+", "%20")
	address := text(parser["url"])
	if strings.Contains(address, "{url}") {
		return strings.ReplaceAll(address, "{url}", encoded)
	}
	if strings.HasSuffix(address, "=") {
		return address + encoded
	}
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	return address + separator + "url=" + encoded
}
