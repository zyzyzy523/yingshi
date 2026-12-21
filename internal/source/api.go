package source

import (
	"context"
	"net/url"
	"strings"

	"yingshi/internal/httpx"
	"yingshi/internal/jsonutil"
	"yingshi/internal/tvbox"
)

func queryAPI(ctx context.Context, source map[string]any, action string, params map[string]any) (any, error) {
	args := tvbox.APIParameters(source, action, params)
	if args == nil {
		return map[string]any{"url": text(params["id"]), "parse": 0}, nil
	}
	address, err := httpx.ValidURL(text(source["api"]))
	if err != nil {
		return nil, err
	}
	headers, err := httpx.CleanHeaders(source["header"])
	if err != nil {
		return nil, err
	}
	values := url.Values{}
	for key, value := range args {
		values.Set(key, value)
	}
	separator := "?"
	if strings.Contains(address, "?") {
		separator = "&"
	}
	raw, _, err := httpx.ReadRemoteContext(ctx, address+separator+values.Encode(), 8*1024*1024, headers)
	if err != nil {
		return nil, err
	}
	if text(source["api_format"]) == "xml" {
		return tvbox.XMLResponse(raw)
	}
	return jsonutil.DecodeAny(raw)
}
