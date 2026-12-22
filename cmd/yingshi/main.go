// Command yingshi is the Go host for the local cinema app. It serves the
// browser interface, the phone viewer and the TVBox compatible sources.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"yingshi/internal/appconfig"
	"yingshi/internal/apppaths"
	"yingshi/internal/desktop"
	"yingshi/internal/drpy"
	"yingshi/internal/lan"
	"yingshi/internal/native"
	"yingshi/internal/playback"
	"yingshi/internal/player"
	"yingshi/internal/server"
	"yingshi/internal/source"
	"yingshi/internal/transcode"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "drpy-http" {
		os.Exit(drpy.Run(os.Stdin, os.Stdout))
	}
	for _, argument := range os.Args[1:] {
		if argument == "--software-render" {
			os.Setenv("YINGSHI_RENDER", "software")
		}
	}
	desktopMode := len(os.Args) > 1 && os.Args[1] == "desktop"
	if !desktopMode && inAppBundle() && os.Getenv("TVBOX_DESKTOP_MANAGED") != "1" {
		desktopMode = true
	}
	// On Windows the GUI is the default entry point, like double-clicking an
	// installed shortcut; the console server stays available via TVBOX_DESKTOP_MANAGED.
	if !desktopMode && runtime.GOOS == "windows" && os.Getenv("TVBOX_DESKTOP_MANAGED") != "1" {
		desktopMode = true
	}
	if desktopMode && runtime.GOOS == "windows" && os.Getenv("TVBOX_DATA_DIR") == "" {
		if local := os.Getenv("LOCALAPPDATA"); local != "" {
			apppaths.SetDataRoot(filepath.Join(local, "YingShi"))
		}
	}
	if desktopMode && runtime.GOOS == "windows" {
		desktop.DetachConsole()
		desktop.RedirectLogs(apppaths.WorkDir())
	}
	if err := run(desktopMode); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func inAppBundle() bool {
	executable, err := os.Executable()
	return err == nil && strings.Contains(executable, ".app/Contents/MacOS/")
}

func run(desktopMode bool) error {
	if desktopMode {
		os.Setenv("TVBOX_DESKTOP", "1")
	}
	port := 8765
	if value := os.Getenv("TVBOX_PORT"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err == nil {
			port = parsed
		}
	}
	if err := os.MkdirAll(apppaths.WorkDir(), 0o755); err != nil {
		return err
	}
	registry := playback.NewRegistry(port)
	sources := source.NewManager()
	transcoder := transcode.NewManager(apppaths.WorkDir(), port)
	app := server.New(registry, sources, transcoder)
	if nativePlayer := desktop.NativePlayer(); nativePlayer != nil {
		app.Native = native.NewController(nativePlayer, native.NewHub())
	}
	if native := player.New(); native != nil {
		app.VLC = native
	}

	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil && os.Getenv("TVBOX_PORT") == "" {
		// The preferred port may still be held by an older instance; a
		// random free port keeps the app usable instead of exiting silently.
		listener, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return fmt.Errorf("本机端口无法监听：%w", err)
	}
	actualPort := listener.Addr().(*net.TCPAddr).Port
	registry.SetPort(actualPort)
	transcoder.SetPort(actualPort)
	app.LAN = lan.New(apppaths.NetworkPath(), app.ViewerHandler(), actualPort)
	managed := os.Getenv("TVBOX_DESKTOP_MANAGED") == "1"
	if managed {
		os.Setenv("TVBOX_PORT", strconv.Itoa(actualPort))
	}

	app.Ready = appconfig.StartRefresh(app, func(message string) {
		fmt.Fprintln(os.Stderr, message)
	})
	app.LAN.StartSaved()

	requests, cancelRequests := context.WithCancel(context.Background())
	defer cancelRequests()
	httpServer := &http.Server{
		Handler:     app.MainHandler(),
		BaseContext: func(net.Listener) context.Context { return requests },
	}
	if err := app.RestoreDownloads(filepath.Join(apppaths.WorkDir(), "download-jobs")); err != nil {
		fmt.Fprintln(os.Stderr, "恢复下载记录：", err)
	}
	shutdown := func() {
		grace := 5 * time.Second
		if desktopMode {
			// Media streams and native player events can outlive the window.
			// Cancel them before draining the remaining local API requests.
			cancelRequests()
			grace = 250 * time.Millisecond
		}
		app.CloseDownloads()
		ctx, cancel := context.WithTimeout(context.Background(), grace)
		defer cancel()
		if err := httpServer.Shutdown(ctx); err != nil {
			_ = httpServer.Close()
		}
	}
	app.Shutdown = shutdown
	if desktopMode && (runtime.GOOS == "darwin" || runtime.GOOS == "windows") {
		// The native application owns server shutdown, even with its window hidden.
		app.Shutdown = desktop.Quit
	}
	serveErrors := make(chan error, 1)
	go func() {
		err := httpServer.Serve(listener)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErrors <- err
		}
		close(serveErrors)
	}()

	cleanup := func() {
		app.CloseDownloads()
		app.LAN.Close()
		transcoder.Cleanup()
		sources.Close(sources.Clear())
	}
	defer cleanup()

	if desktopMode {
		desktop.Run(fmt.Sprintf("http://127.0.0.1:%d/?shell=desktop", actualPort))
		// The macOS and Windows shells own the process until the application
		// quits. Other platforms open an external browser and keep serving
		// until "退出" or a signal.
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			shutdown()
		}
		<-serveErrors
		return nil
	}
	if managed {
		fmt.Println(actualPort)
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			shutdown()
		}()
	} else {
		fmt.Printf("TVBox 本地影院 http://127.0.0.1:%d\n", actualPort)
	}
	stopReap := make(chan struct{})
	go transcoder.Reap(stopReap)
	defer close(stopReap)

	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(signals)
	select {
	case <-signals:
		shutdown()
	case err := <-serveErrors:
		if err != nil {
			return err
		}
	}
	return nil
}
