package server

import (
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"

	"yingshi/internal/jsonutil"
	"yingshi/internal/lan"
)

func (app *App) login(writer http.ResponseWriter, request *http.Request) {
	size, err := strconv.ParseInt(request.Header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 || size > 2048 {
		writeJSON(writer, map[string]any{"error": "登录请求无效或尝试过多，请稍后重试"}, http.StatusTooManyRequests)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, size))
	if err != nil {
		writeJSON(writer, map[string]any{"error": "登录请求无效或尝试过多，请稍后重试"}, http.StatusTooManyRequests)
		return
	}
	value := map[string]any{}
	if contentType(request) == "application/json" {
		decoded, err := jsonutil.DecodeObject(raw)
		if err != nil {
			writeJSON(writer, map[string]any{"error": "登录请求无效或尝试过多，请稍后重试"}, http.StatusTooManyRequests)
			return
		}
		value = decoded
	} else {
		form, err := url.ParseQuery(string(raw))
		if err != nil {
			writeJSON(writer, map[string]any{"error": "登录请求无效或尝试过多，请稍后重试"}, http.StatusTooManyRequests)
			return
		}
		for key, items := range form {
			if len(items) > 0 {
				value[key] = items[0]
			}
		}
	}
	peer, _, err := net.SplitHostPort(request.RemoteAddr)
	if err != nil {
		peer = request.RemoteAddr
	}
	identity, err := app.LAN.Login(peer, value["password"])
	if err != nil {
		writeJSON(writer, map[string]any{"error": "登录请求无效或尝试过多，请稍后重试"}, http.StatusTooManyRequests)
		return
	}
	if identity == "" {
		sendData(writer, []byte("密码不正确，请返回重试。"), "text/plain; charset=utf-8", http.StatusUnauthorized, "no-store")
		return
	}
	redirect(writer, "/", lan.CookieName+"="+identity+"; Path=/; HttpOnly; SameSite=Strict; Max-Age=86400")
}

func (app *App) pair(writer http.ResponseWriter, request *http.Request) {
	if request.Header.Get("Origin") != "http://"+request.Host || contentType(request) != "application/json" {
		writeJSON(writer, map[string]any{"error": "请重新扫码进入"}, http.StatusForbidden)
		return
	}
	size, err := strconv.ParseInt(request.Header.Get("Content-Length"), 10, 64)
	if err != nil || size <= 0 || size > 256 {
		writeJSON(writer, map[string]any{"error": "二维码链接无效，请重新扫码"}, http.StatusBadRequest)
		return
	}
	raw, err := io.ReadAll(io.LimitReader(request.Body, size))
	if err != nil {
		writeJSON(writer, map[string]any{"error": "二维码链接无效，请重新扫码"}, http.StatusBadRequest)
		return
	}
	value, err := jsonutil.DecodeObject(raw)
	if err != nil {
		writeJSON(writer, map[string]any{"error": "二维码链接无效，请重新扫码"}, http.StatusBadRequest)
		return
	}
	identity, err := app.LAN.RedeemPairing(value["ticket"])
	if err != nil {
		writeJSON(writer, map[string]any{"error": "二维码链接无效，请重新扫码"}, http.StatusBadRequest)
		return
	}
	if identity == "" {
		writeJSON(writer, map[string]any{"error": "二维码已使用或过期，请刷新后重新扫码"}, http.StatusUnauthorized)
		return
	}
	writer.Header().Set("Set-Cookie", lan.CookieName+"="+identity+"; Path=/; HttpOnly; SameSite=Strict; Max-Age=86400")
	writer.Header().Set("Content-Length", "0")
	writer.Header().Set("Cache-Control", "no-store")
	writer.WriteHeader(http.StatusOK)
}
