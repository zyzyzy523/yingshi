package server

import (
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"yingshi/internal/desktop"
)

// Local files are opened in-process by VLC. They never get a proxy URL.
const videoExtensions = "mp4 m4v mov mkv webm ts m2ts mts avi flv mpg mpeg wmv vob ogv 3gp rmvb"

func localVideo(input string) (*url.URL, string, error) {
	path := input
	if strings.HasPrefix(strings.ToLower(input), "file:") {
		u, err := url.Parse(input)
		if err != nil || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return nil, "", errors.New("请输入本机文件地址")
		}
		path = u.Path
		if runtime.GOOS == "windows" {
			path = strings.TrimPrefix(path, "/")
		}
	} else if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, "", err
		}
		path = filepath.Join(home, path[2:])
	}
	path = filepath.Clean(path)
	if !filepath.IsAbs(path) || strings.HasPrefix(filepath.ToSlash(path), "//") {
		return nil, "", errors.New("请选择本机视频，或输入文件的完整路径")
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	if !slices.Contains(strings.Fields(videoExtensions), ext) {
		return nil, "", errors.New("请选择 TS、MP4、MKV 等视频文件")
	}
	stat, err := os.Stat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() == 0 {
		return nil, "", errors.New("视频不存在、内容为空或无法读取，请重新选择文件")
	}
	filename := filepath.Base(path)
	path = filepath.ToSlash(path)
	if runtime.GOOS == "windows" {
		path = "/" + path
	}
	return &url.URL{Scheme: "file", Path: path}, filename, nil
}

func (app *App) openLocalVideo(body map[string]any) (any, error) {
	if !app.desktopMode() || app.Native == nil || !app.Native.Available() {
		return nil, errNativeUnavailable
	}
	path := text(body["path"])
	if pick, _ := body["pick"].(bool); pick {
		var err error
		path, err = desktop.PickVideo(videoExtensions)
		if err != nil {
			return nil, err
		}
		if path == "" {
			return map[string]any{"canceled": true}, nil
		}
	}
	u, title, err := localVideo(path)
	if err != nil {
		return nil, err
	}
	return map[string]any{"url": u.String(), "title": title}, nil
}
