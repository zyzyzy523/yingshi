package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
)

func newJavaScriptSource(ctx context.Context, source map[string]any) (Plugin, error) {
	executable := nodeExecutable()
	if executable == "" {
		return nil, errors.New("运行 JS 源需要 Node.js 18+")
	}
	script, err := appconfig.ScriptPathContext(ctx, source)
	if err != nil {
		return nil, err
	}
	host := filepath.Join(apppaths.ResourceRoot, "js_host.mjs")
	if _, err := os.Stat(host); err != nil {
		return nil, errors.New("缺少 js_host.mjs，请检查安装文件")
	}
	runtime := text(source["runtime"])
	if runtime == "" {
		if strings.Contains(strings.ToLower(text(source["path"])), "drpy") {
			runtime = "drpy"
		} else {
			runtime = "esm"
		}
	}
	executablePath, _ := os.Executable()
	command := exec.Command(executable, host, script, marshalExt(source), runtime, executablePath, "drpy-http")
	environment := []string{}
	for _, item := range os.Environ() {
		if !strings.HasPrefix(item, "ELECTRON_RUN_AS_NODE=") {
			environment = append(environment, item)
		}
	}
	command.Env = append(environment, "YINGSHI_JS_CACHE="+apppaths.WorkDir())
	return startScript(ctx, command, "JS", script)
}
