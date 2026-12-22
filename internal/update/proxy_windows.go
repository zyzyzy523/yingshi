package update

import (
	"net/http"
	"sync"

	"github.com/mattn/go-ieproxy"
)

// The proxy library snapshots process-wide settings. Refresh before each
// install so switching the Windows proxy does not require restarting the app.
var proxyMu sync.Mutex

func configureInstallerProxy(transport *http.Transport) {
	proxyMu.Lock()
	defer proxyMu.Unlock()
	ieproxy.ReloadConf()
	transport.Proxy = ieproxy.GetProxyFunc()
}
