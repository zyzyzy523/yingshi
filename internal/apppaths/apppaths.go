// Package apppaths separates shipped application resources from writable
// per-user data, mirroring the original app_paths.py contract.
package apppaths

import (
	"os"
	"path/filepath"
	"strings"
)

// ResourceRoot is the directory that contains the shipped web/ assets.
// It can be overridden with YINGSHI_RESOURCE_ROOT; otherwise it is detected
// from the working directory (source checkout) or the executable location
// (installed bundle).
var ResourceRoot = detectResourceRoot()

// DataRoot is the writable root for configuration, SQLite data and caches.
var DataRoot = detectDataRoot()

func detectResourceRoot() string {
	if value := os.Getenv("YINGSHI_RESOURCE_ROOT"); value != "" {
		absolute, err := filepath.Abs(value)
		if err == nil {
			return absolute
		}
	}
	candidates := []string{}
	executable, executableErr := os.Executable()
	if executableErr == nil {
		dir := filepath.Dir(executable)
		// Inside a .app bundle the shipped resources always win over the
		// working directory, which may be an unrelated source checkout.
		if strings.Contains(executable, ".app/Contents/MacOS/") {
			candidates = append(candidates, filepath.Join(filepath.Dir(dir), "Resources"))
		}
		candidates = append(candidates, dir, filepath.Dir(dir))
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd, filepath.Dir(cwd))
	}
	for _, candidate := range candidates {
		if isFile(filepath.Join(candidate, "web", "index.html")) {
			absolute, err := filepath.Abs(candidate)
			if err == nil {
				return absolute
			}
		}
	}
	cwd, _ := os.Getwd()
	return cwd
}

func detectDataRoot() string {
	value := os.Getenv("TVBOX_DATA_DIR")
	if value == "" {
		if bundled() {
			if home, err := os.UserHomeDir(); err == nil {
				value = filepath.Join(home, "Library", "Application Support", "YingShi")
			}
		}
		if value == "" {
			return ResourceRoot
		}
	}
	if expanded, err := expandHome(value); err == nil {
		value = expanded
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		absolute = value
	}
	_ = os.MkdirAll(absolute, 0o755)
	return absolute
}

// bundled reports whether the process runs from a macOS .app bundle, where
// the resource directory is not a suitable place for user data.
func bundled() bool {
	executable, err := os.Executable()
	if err != nil {
		return false
	}
	return strings.Contains(executable, ".app/Contents/MacOS/")
}

func expandHome(path string) (string, error) {
	if path == "~" || len(path) > 1 && path[0] == '~' && (path[1] == '/' || path[1] == '\\') {
		home, err := os.UserHomeDir()
		if err != nil {
			return path, err
		}
		return filepath.Join(home, path[1:]), nil
	}
	return path, nil
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

// SetDataRoot overrides the writable data directory after startup detection.
func SetDataRoot(path string) {
	if absolute, err := filepath.Abs(path); err == nil {
		path = absolute
	}
	_ = os.MkdirAll(path, 0o755)
	DataRoot = path
}

// ConfigPath is the main source configuration file.
func ConfigPath() string { return filepath.Join(DataRoot, "web_sources.json") }

// SubscriptionPath is the subscription state file next to the config.
func SubscriptionPath() string { return filepath.Join(DataRoot, "source_subscription.json") }

// NetworkPath is the LAN viewer settings file.
func NetworkPath() string { return filepath.Join(DataRoot, "network_settings.json") }

// BufferSettingsPath is independent of imported source configurations.
func BufferSettingsPath() string { return filepath.Join(DataRoot, "buffer_settings.json") }

// DownloadSettingsPath is the desktop download settings file.
func DownloadSettingsPath() string { return filepath.Join(DataRoot, "download_settings.json") }

// WorkDir is the runtime cache directory.
func WorkDir() string { return filepath.Join(DataRoot, ".runtime") }

// SourceDir is the optional user source directory.
func SourceDir() string { return filepath.Join(DataRoot, "source_py") }

// StaticDir is the shipped web frontend.
func StaticDir() string { return filepath.Join(ResourceRoot, "web") }
