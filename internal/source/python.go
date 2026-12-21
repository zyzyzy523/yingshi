package source

import (
	"context"
	_ "embed"
	"errors"
	"os"
	"os/exec"
	"path/filepath"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/jsonutil"
)

//go:embed py_host.py
var pyHostScript []byte

func newPythonSource(ctx context.Context, source map[string]any, script string) (Plugin, error) {
	executable := pythonExecutable()
	if executable == "" {
		return nil, errors.New("运行 Python 源需要 Python 3.11+")
	}
	if script == "" {
		var err error
		script, err = appconfig.ScriptPathContext(ctx, source)
		if err != nil {
			return nil, err
		}
	}
	host, err := HostScript("py_host.py", pyHostScript)
	if err != nil {
		return nil, err
	}
	ext := "{}"
	if value, ok := source["ext"]; ok && value != nil {
		if encoded, err := jsonutil.Marshal(value); err == nil {
			ext = string(encoded)
		}
	}
	// Share compiled dependencies, never interpreter state. Keep bytecode
	// outside the signed app bundle and user source directories.
	cache := filepath.Join(apppaths.WorkDir(), "pycache")
	command := exec.Command(executable, "-X", "pycache_prefix="+cache, host, script, ext)
	command.Env = os.Environ()
	return startScript(ctx, command, "Python", script)
}
