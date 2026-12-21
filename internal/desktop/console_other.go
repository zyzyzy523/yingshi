//go:build !windows

package desktop

// DetachConsole is a no-op outside Windows.
func DetachConsole() {}

// RedirectLogs is a no-op outside Windows.
func RedirectLogs(directory string) {}
