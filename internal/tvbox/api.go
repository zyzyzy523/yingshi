package tvbox

import (
	"encoding/base64"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"

	"yingshi/internal/jsonutil"
)

// APIParameters builds the query parameters for a TVBox CMS or type-4 source.
// A nil result means the request is a direct playback address.
func APIParameters(source map[string]any, action string, params map[string]any) map[string]string {
	t4 := text(source["api_mode"]) == "tvbox4"
	if action == "play" {
		if !t4 {
			return nil
		}
		return map[string]string{"play": text(params["id"]), "flag": textOrEmpty(params["flag"])}
	}
	args := map[string]string{"ac": "detail"}
	if text(source["api_format"]) == "xml" {
		args["ac"] = "videolist"
	}
	if t4 && action == "home" {
		return map[string]string{"filter": "true"}
	}
	switch action {
	case "category":
		args["t"] = text(params["tid"])
		args["pg"] = textOr(params["pg"], "1")
		if t4 {
			args["filter"] = "true"
			if extend, ok := params["extend"]; ok && !isEmptyExtend(extend) {
				encoded, err := jsonutil.Marshal(extend)
				if err == nil {
					args["ext"] = base64.StdEncoding.EncodeToString(encoded)
				}
			}
		} else if extend, ok := params["extend"].(map[string]any); ok {
			for key, value := range extend {
				args[key] = text(value)
			}
		}
	case "search":
		args["wd"] = text(params["keyword"])
		args["pg"] = textOr(params["pg"], "1")
	case "detail":
		args["ids"] = text(params["id"])
	}
	return args
}

func isEmptyExtend(value any) bool {
	if value == nil {
		return true
	}
	if object, ok := value.(map[string]any); ok {
		return len(object) == 0
	}
	return false
}

func textOr(value any, fallback string) string {
	if value == nil {
		return fallback
	}
	return text(value)
}

func textOrEmpty(value any) string {
	if value == nil {
		return ""
	}
	return text(value)
}

type xmlNode struct {
	Name     xml.Name
	Attrs    []xml.Attr
	Children []*xmlNode
	Text     string
}

func (node *xmlNode) child(name string) *xmlNode {
	for _, child := range node.Children {
		if child.Name.Local == name {
			return child
		}
	}
	return nil
}

func (node *xmlNode) findText(name string) string {
	if child := node.child(name); child != nil {
		return child.Text
	}
	return ""
}

func parseXMLTree(raw []byte) (*xmlNode, error) {
	decoder := xml.NewDecoder(strings.NewReader(string(raw)))
	root := &xmlNode{Name: xml.Name{Local: "#document"}}
	stack := []*xmlNode{root}
	for {
		token, err := decoder.Token()
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, err
		}
		switch typed := token.(type) {
		case xml.StartElement:
			node := &xmlNode{Name: typed.Name, Attrs: typed.Attr}
			parent := stack[len(stack)-1]
			parent.Children = append(parent.Children, node)
			stack = append(stack, node)
		case xml.EndElement:
			stack = stack[:len(stack)-1]
		case xml.CharData:
			stack[len(stack)-1].Text += string(typed)
		}
	}
	if len(root.Children) == 0 {
		return nil, errors.New("站源未返回有效 XML")
	}
	return root.Children[0], nil
}

// XMLResponse converts a TVBox type-0 XML feed into the JSON shape used by
// the frontend.
func XMLResponse(raw []byte) (map[string]any, error) {
	upper := strings.ToUpper(string(raw))
	if strings.Contains(upper, "<!DOCTYPE") || strings.Contains(upper, "<!ENTITY") {
		return nil, errors.New("XML 站源不支持文档类型和自定义实体")
	}
	root, err := parseXMLTree(raw)
	if err != nil {
		if strings.Contains(string(raw), "<") {
			return nil, errors.New("站源未返回有效 XML")
		}
		return nil, errors.New("站源未返回有效 XML")
	}
	result := map[string]any{"list": []any{}}
	if classes := root.child("class"); classes != nil {
		items := []any{}
		for _, node := range classes.Children {
			if node.Name.Local != "ty" {
				continue
			}
			items = append(items, map[string]any{"type_id": attr(node, "id"), "type_name": node.Text})
		}
		result["class"] = items
	}
	listing := root.child("list")
	if listing == nil {
		return result, nil
	}
	for field, target := range map[string]string{"page": "page", "pagecount": "pagecount", "pagesize": "limit", "recordcount": "total"} {
		if value := attr(listing, field); isDigits(value) {
			number, _ := strconv.Atoi(value)
			result[target] = number
		}
	}
	fields := [][2]string{
		{"id", "vod_id"}, {"name", "vod_name"}, {"pic", "vod_pic"}, {"note", "vod_remarks"},
		{"year", "vod_year"}, {"area", "vod_area"}, {"lang", "vod_lang"}, {"actor", "vod_actor"},
		{"director", "vod_director"}, {"des", "vod_content"}, {"type", "type_name"},
		{"tid", "type_id"}, {"last", "vod_time"},
	}
	list := []any{}
	for _, node := range listing.Children {
		if node.Name.Local != "video" {
			continue
		}
		video := map[string]any{}
		for _, pair := range fields {
			video[pair[1]] = node.findText(pair[0])
		}
		tracks := []*xmlNode{}
		if dl := node.child("dl"); dl != nil {
			for _, dd := range dl.Children {
				if dd.Name.Local == "dd" {
					tracks = append(tracks, dd)
				}
			}
		}
		if len(tracks) > 0 {
			from := make([]string, len(tracks))
			urls := make([]string, len(tracks))
			for index, track := range tracks {
				from[index] = attr(track, "flag")
				urls[index] = track.Text
			}
			video["vod_play_from"] = strings.Join(from, "$$$")
			video["vod_play_url"] = strings.Join(urls, "$$$")
		}
		list = append(list, video)
	}
	result["list"] = list
	return result, nil
}

func attr(node *xmlNode, name string) string {
	for _, item := range node.Attrs {
		if item.Name.Local == name {
			return item.Value
		}
	}
	return ""
}

func isDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
