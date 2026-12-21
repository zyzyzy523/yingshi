// Package tvbox reads TVBox subscription documents without executing them.
package tvbox

import (
	"errors"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"

	"yingshi/internal/jsonutil"
)

// LoadDocument accepts UTF-8 JSON with BOM, // and /* */ comments and
// trailing commas.
func LoadDocument(raw []byte) (map[string]any, error) {
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	stripped, err := stripComments(text)
	if err != nil {
		return nil, err
	}
	stripped = stripTrailingCommas(stripped)
	value, err := jsonutil.DecodeAny([]byte(stripped))
	if err != nil {
		return nil, errors.New("配置不是有效的 UTF-8 JSON；支持注释和末尾逗号，不支持加密配置或脚本表达式")
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("配置需要是 JSON 对象")
	}
	return object, nil
}

func stripComments(text string) (string, error) {
	var builder strings.Builder
	for index := 0; index < len(text); {
		if text[index] == '"' {
			end := stringEnd(text, index)
			builder.WriteString(text[index:end])
			index = end
			continue
		}
		if strings.HasPrefix(text[index:], "//") {
			end := strings.IndexByte(text[index+2:], '\n')
			if end < 0 {
				index = len(text)
			} else {
				index += 2 + end
			}
			builder.WriteByte(' ')
			continue
		}
		if strings.HasPrefix(text[index:], "/*") {
			end := strings.Index(text[index+2:], "*/")
			if end < 0 {
				return "", errors.New("未闭合的配置注释")
			}
			builder.WriteByte(' ')
			index += 2 + end + 2
			continue
		}
		builder.WriteByte(text[index])
		index++
	}
	return builder.String(), nil
}

func stripTrailingCommas(text string) string {
	var builder strings.Builder
	for index := 0; index < len(text); {
		if text[index] == '"' {
			end := stringEnd(text, index)
			builder.WriteString(text[index:end])
			index = end
			continue
		}
		if text[index] == ',' {
			next := index + 1
			for next < len(text) && (text[next] == ' ' || text[next] == '\t' || text[next] == '\r' || text[next] == '\n') {
				next++
			}
			if next < len(text) && (text[next] == '}' || text[next] == ']') {
				index++
				continue
			}
		}
		builder.WriteByte(text[index])
		index++
	}
	return builder.String()
}

func stringEnd(text string, start int) int {
	index := start + 1
	for index < len(text) {
		if text[index] == '\\' {
			index += 2
			continue
		}
		if text[index] == '"' {
			return index + 1
		}
		index++
	}
	return len(text)
}

// ResourceAddress resolves a relative resource against the subscription base.
func ResourceAddress(value any, base string, local bool) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", errors.New("站源和资源地址必须为字符串")
	}
	if text == "" || base == "" {
		return text, nil
	}
	if local {
		expanded := expandHome(text)
		if filepath.IsAbs(expanded) && isFile(expanded) {
			return text, nil
		}
	}
	return JoinURL(base, text), nil
}

// JarAddress keeps the TVBox ;md5; digest suffix while resolving the path.
func JarAddress(value any, base string) (string, error) {
	text, ok := value.(string)
	if !ok {
		return "", errors.New("spider / jar 地址必须为字符串")
	}
	address, digest, found := strings.Cut(text, ";")
	resolved, err := ResourceAddress(address, base, true)
	if err != nil {
		return "", err
	}
	if found {
		return resolved + ";" + digest, nil
	}
	return resolved, nil
}

// JoinURL mirrors urllib.parse.urljoin for the values seen in subscriptions.
func JoinURL(base, reference string) string {
	baseURL, err := url.Parse(base)
	if err != nil {
		return reference
	}
	refURL, err := url.Parse(reference)
	if err != nil {
		return reference
	}
	return baseURL.ResolveReference(refURL).String()
}

func expandHome(path string) string {
	if strings.HasPrefix(path, "~/") {
		if home, err := userHome(); err == nil {
			return filepath.Join(home, path[2:])
		}
	}
	return path
}

// SourceUnavailable explains why a source cannot run in this build.
func SourceUnavailable(source map[string]any) string {
	switch text(source["type"]) {
	case "jar":
		return "此源需要 JVM／Android 桥接，当前版本仅保留配置"
	case "unsupported":
		return "此 TVBox 站源类型暂不支持运行，已保留原始配置"
	}
	return ""
}

var extensionPattern = regexp.MustCompile(`^[^\s{}\[\]]+\.(?:js|mjs|py|json|txt)(?:[?#].*)?$`)

// Normalize converts a native or TVBox document into the application format.
func Normalize(value map[string]any, base string) (map[string]any, error) {
	result := cloneMap(value)
	_, hasSources := result["sources"]
	tvboxFormat := !hasSources
	if spider, ok := result["spider"]; ok {
		address, err := JarAddress(spider, base)
		if err != nil {
			return nil, err
		}
		result["spider"] = address
	}
	if !hasSources {
		sites, ok := value["sites"].([]any)
		if !ok {
			return nil, errors.New("配置应含 sources 或 TVBox sites 数组")
		}
		entries := make([]any, 0, len(sites))
		for _, item := range sites {
			site, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("sites 中的站源需要是对象")
			}
			address, ok := site["api"].(string)
			if !ok && site["api"] != nil {
				return nil, errors.New("站源地址必须为字符串")
			}
			suffix := strings.ToLower(urlPath(strings.SplitN(address, ";", 2)[0]))
			declared := text(site["type"])
			kind := ""
			switch {
			case strings.HasSuffix(suffix, ".py"):
				kind = "python"
			case strings.HasSuffix(suffix, ".js") || strings.HasSuffix(suffix, ".mjs"):
				kind = "js"
			case strings.HasPrefix(address, "csp_") || strings.HasSuffix(suffix, ".jar") || declared == "3":
				kind = "jar"
			case declared == "" || declared == "0" || declared == "1" || declared == "4":
				kind = "api"
			default:
				kind = "unsupported"
			}
			entry := cloneMap(site)
			entry["type"] = kind
			if _, ok := entry["ext"]; !ok {
				entry["ext"] = map[string]any{}
			}
			if _, ok := entry["searchable"]; !ok {
				entry["searchable"] = true
			}
			entry["tvbox"] = cloneMap(site)
			switch kind {
			case "python", "js":
				delete(entry, "api")
				path, err := ResourceAddress(address, base, true)
				if err != nil {
					return nil, err
				}
				entry["path"] = path
				if kind == "js" {
					if strings.Contains(suffix, "drpy") {
						entry["runtime"] = "drpy"
					} else {
						entry["runtime"] = "esm"
					}
				}
			case "api":
				resolved, err := ResourceAddress(address, base, false)
				if err != nil {
					return nil, err
				}
				entry["api"] = resolved
				if declared == "0" {
					entry["api_format"] = "xml"
				}
				if declared == "4" {
					entry["api_mode"] = "tvbox4"
				}
			case "jar":
				jar := site["jar"]
				if jar == nil {
					if strings.HasSuffix(suffix, ".jar") {
						jar = address
					} else {
						jar = value["spider"]
					}
				}
				resolved, err := JarAddress(jar, base)
				if err != nil {
					return nil, err
				}
				entry["jar"] = resolved
			}
			entries = append(entries, entry)
		}
		delete(result, "sites")
		result["sources"] = entries
	} else {
		sources, ok := result["sources"].([]any)
		if !ok {
			return nil, errors.New("sources 需要是站源对象数组")
		}
		entries := make([]any, 0, len(sources))
		for _, item := range sources {
			source, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("sources 需要是站源对象数组")
			}
			source = cloneMap(source)
			location := source["path"]
			if location == nil {
				location = source["url"]
			}
			// Some native subscriptions use the TVBox type for Python scripts.
			if text(source["type"]) == "3" {
				if path, ok := location.(string); ok && strings.HasSuffix(strings.ToLower(urlPath(path)), ".py") {
					source["type"] = "python"
				}
			}
			kind := text(source["type"])
			if (kind == "python" || kind == "js" || kind == "api") && base != "" {
				field := "path"
				if kind == "api" {
					field = "api"
				}
				value := source[field]
				if value == nil {
					value = source["url"]
				}
				if value == nil {
					value = ""
				}
				resolved, err := ResourceAddress(value, base, field == "path")
				if err != nil {
					return nil, err
				}
				source[field] = resolved
			}
			if jar, ok := source["jar"]; ok {
				resolved, err := JarAddress(jar, base)
				if err != nil {
					return nil, err
				}
				source["jar"] = resolved
			}
			entries = append(entries, source)
		}
		result["sources"] = entries
	}
	if _, ok := result["parsers"]; !ok {
		parses, _ := value["parses"].([]any)
		if value["parses"] != nil && parses == nil {
			return nil, errors.New("parses 需要是数组")
		}
		parsers := make([]any, 0, len(parses))
		for index, item := range parses {
			parser, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("parses 中的解析需要是对象")
			}
			headers := map[string]any{}
			if ext, ok := parser["ext"].(map[string]any); ok {
				if header, ok := ext["header"]; ok {
					headers, _ = header.(map[string]any)
					if headers == nil {
						headers = map[string]any{}
					}
				}
			}
			kind := "unsupported"
			switch text(parser["type"]) {
			case "0", "":
				kind = "web"
			case "1":
				kind = "json"
			}
			entry := cloneMap(parser)
			if key, ok := entry["key"].(string); !ok || key == "" {
				entry["key"] = "parser_" + intText(index+1)
			}
			if name, ok := entry["name"].(string); !ok || name == "" {
				entry["name"] = "解析 " + intText(index+1)
			}
			address, err := ResourceAddress(entry["url"], base, false)
			if err != nil {
				return nil, err
			}
			entry["url"] = address
			entry["type"] = kind
			if _, ok := entry["headers"]; !ok {
				entry["headers"] = headers
			}
			entry["tvbox"] = cloneMap(parser)
			parsers = append(parsers, entry)
		}
		delete(result, "parses")
		result["parsers"] = parsers
	} else {
		parsers, ok := result["parsers"].([]any)
		if !ok {
			return nil, errors.New("parsers 需要是解析对象数组")
		}
		copied := make([]any, 0, len(parsers))
		for _, item := range parsers {
			parser, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("parsers 需要是解析对象数组")
			}
			parser = cloneMap(parser)
			if base != "" {
				address, err := ResourceAddress(parser["url"], base, false)
				if err != nil {
					return nil, err
				}
				parser["url"] = address
			}
			copied = append(copied, parser)
		}
		result["parsers"] = copied
	}
	if sources, ok := result["sources"].([]any); ok {
		for _, item := range sources {
			source := item.(map[string]any)
			ext, ok := source["ext"].(string)
			if base == "" || !ok {
				continue
			}
			if strings.HasPrefix(ext, "./") || strings.HasPrefix(ext, "../") || strings.HasPrefix(ext, "/") || extensionPattern.MatchString(ext) {
				source["ext"] = JoinURL(base, ext)
			}
		}
	}
	// Drop identical repeats, leaving conflicting keys for validation.
	entries := make([]any, 0)
	byKey := map[string]map[string]any{}
	for _, item := range result["sources"].([]any) {
		source := item.(map[string]any)
		key, _ := source["key"].(string)
		if key != "" {
			if existing, ok := byKey[key]; ok && mapsEqual(existing, source) {
				continue
			}
			if _, ok := byKey[key]; !ok {
				byKey[key] = source
			}
		}
		entries = append(entries, source)
	}
	result["sources"] = entries
	if tvboxFormat {
		if _, ok := result["default_parser"]; !ok {
			chosen := ""
			if parsers, ok := result["parsers"].([]any); ok {
				for _, item := range parsers {
					parser := item.(map[string]any)
					if text(parser["type"]) != "unsupported" {
						chosen, _ = parser["key"].(string)
						break
					}
				}
			}
			result["default_parser"] = chosen
		}
	}
	return result, nil
}

// CompatibilityWarnings summarizes sources and parsers that are kept but
// cannot run.
func CompatibilityWarnings(config map[string]any) []string {
	warnings := []string{}
	unavailable := 0
	if sources, ok := config["sources"].([]any); ok {
		for _, item := range sources {
			if source, ok := item.(map[string]any); ok && SourceUnavailable(source) != "" {
				unavailable++
			}
		}
	}
	if unavailable > 0 {
		warnings = append(warnings, intText(unavailable)+" 个 JAR 或暂不支持的源已保留，仅在源管理显示，不参与首页和搜索。")
	}
	unsupported := 0
	if parsers, ok := config["parsers"].([]any); ok {
		for _, item := range parsers {
			if parser, ok := item.(map[string]any); ok && text(parser["type"]) == "unsupported" {
				unsupported++
			}
		}
	}
	if unsupported > 0 {
		warnings = append(warnings, intText(unsupported)+" 个 TVBox 聚合／扩展解析已保留，暂不能执行，请选择网页或 JSON 解析。")
	}
	return warnings
}

func urlPath(raw string) string {
	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return parsed.Path
}

func isFile(path string) bool {
	info, err := fileInfo(path)
	return err == nil && info
}
