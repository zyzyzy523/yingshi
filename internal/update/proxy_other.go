//go:build !windows

package update

import "net/http"

// Non-Windows downloads keep the default environment proxy settings.
func configureInstallerProxy(*http.Transport) {}
