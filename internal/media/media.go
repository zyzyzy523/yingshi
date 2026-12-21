// Package media handles DASH manifests and TVBox poster conventions.
package media

import (
	"bytes"
	"encoding/xml"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

var dashPattern = regexp.MustCompile(`<(?:[\w.-]+:)?MPD(?:\s|>)`)

// IsDASH reports whether the prefix looks like an MPD manifest.
func IsDASH(prefix []byte) bool { return dashPattern.Match(prefix) }

type dashNode struct {
	name     xml.Name
	attrs    []xml.Attr
	children []*dashNode
	text     string
}

func (node *dashNode) local() string { return node.name.Local }

// RewriteDASH rebases every playlist, segment and initialization address in a
// DASH manifest through register.
func RewriteDASH(raw []byte, final string, register func(target string, template bool) string) ([]byte, error) {
	root, err := parseRawXML(raw)
	if err != nil {
		return nil, errors.New("解析结果不是 DASH 播放清单")
	}
	if root.local() != "MPD" {
		return nil, errors.New("解析结果不是 DASH 播放清单")
	}
	walkDASH(root, final, register)
	var buffer bytes.Buffer
	buffer.WriteString(`<?xml version="1.0" encoding="UTF-8"?>`)
	writeRawXML(&buffer, root)
	return buffer.Bytes(), nil
}

func parseRawXML(raw []byte) (*dashNode, error) {
	decoder := xml.NewDecoder(bytes.NewReader(raw))
	var root *dashNode
	stack := []*dashNode{}
	for {
		token, err := decoder.RawToken()
		if err != nil {
			break
		}
		switch typed := token.(type) {
		case xml.StartElement:
			node := &dashNode{name: typed.Name, attrs: typed.Attr}
			if len(stack) == 0 {
				root = node
			} else {
				parent := stack[len(stack)-1]
				parent.children = append(parent.children, node)
			}
			stack = append(stack, node)
		case xml.EndElement:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
		case xml.CharData:
			if len(stack) > 0 {
				stack[len(stack)-1].text += string(typed)
			}
		}
	}
	if root == nil {
		return nil, errors.New("empty document")
	}
	return root, nil
}

func (node *dashNode) isBaseURL() bool {
	return node.local() == "BaseURL" && strings.TrimSpace(node.text) != ""
}

func walkDASH(node *dashNode, inherited string, register func(string, bool) string) {
	bases := []*dashNode{}
	for _, child := range node.children {
		if child.isBaseURL() {
			bases = append(bases, child)
		}
	}
	base := inherited
	if len(bases) > 0 {
		base = resolve(inherited, strings.TrimSpace(bases[0].text))
	}
	for _, child := range bases {
		child.text = register(resolve(inherited, strings.TrimSpace(child.text)), false)
	}
	for index := range node.attrs {
		switch node.attrs[index].Name.Local {
		case "media", "initialization", "sourceURL", "index":
			node.attrs[index].Value = register(resolve(base, node.attrs[index].Value), true)
		}
	}
	for _, child := range node.children {
		if !child.isBaseURL() {
			walkDASH(child, base, register)
		}
	}
}

func resolve(base, reference string) string {
	if base == "" {
		return reference
	}
	baseURL, err := url.Parse(base)
	if err != nil {
		return reference
	}
	refURL, err := url.Parse(reference)
	if err != nil {
		return reference
	}
	return baseURL.ResolveReference(refURL).String()
}

func writeRawXML(buffer *bytes.Buffer, node *dashNode) {
	buffer.WriteByte('<')
	buffer.WriteString(fullName(node.name))
	for _, attr := range node.attrs {
		buffer.WriteByte(' ')
		buffer.WriteString(fullName(attr.Name))
		buffer.WriteString(`="`)
		escape(buffer, attr.Value, true)
		buffer.WriteByte('"')
	}
	if len(node.children) == 0 && node.text == "" {
		buffer.WriteString("/>")
		return
	}
	buffer.WriteByte('>')
	escape(buffer, node.text, false)
	for _, child := range node.children {
		writeRawXML(buffer, child)
	}
	buffer.WriteString("</")
	buffer.WriteString(fullName(node.name))
	buffer.WriteByte('>')
}

func fullName(name xml.Name) string {
	if name.Space != "" {
		return name.Space + ":" + name.Local
	}
	return name.Local
}

func escape(buffer *bytes.Buffer, text string, attribute bool) {
	for _, r := range text {
		switch r {
		case '&':
			buffer.WriteString("&amp;")
		case '<':
			buffer.WriteString("&lt;")
		case '>':
			buffer.WriteString("&gt;")
		case '"':
			if attribute {
				buffer.WriteString("&quot;")
			} else {
				buffer.WriteRune(r)
			}
		case '\'':
			if attribute {
				buffer.WriteString("&apos;")
			} else {
				buffer.WriteRune(r)
			}
		default:
			buffer.WriteRune(r)
		}
	}
}

var headerNames = []string{"User-Agent", "Referer", "Cookie", "Origin"}

// ImageAddress separates poster headers (after @) from the image path.
func ImageAddress(value, base string) (string, map[string]string) {
	value = strings.TrimSpace(value)
	chunks := splitHeaders(value)
	address := chunks[0]
	headers := map[string]string{}
	for _, chunk := range chunks[1:] {
		name, content, _ := strings.Cut(chunk, "=")
		if strings.ContainsAny(content, "\r\n") {
			continue
		}
		decoded, err := url.PathUnescape(content)
		if err != nil {
			decoded = content
		}
		headers[name] = decoded
	}
	if strings.HasPrefix(address, "//") {
		address = "https:" + address
	} else if base != "" {
		resolved := resolve(base, address)
		address = resolved
	}
	return address, headers
}

func splitHeaders(value string) []string {
	chunks := []string{}
	start := 0
	for index := 0; index < len(value); index++ {
		if value[index] != '@' {
			continue
		}
		rest := value[index+1:]
		for _, name := range headerNames {
			if len(rest) >= len(name)+1 && strings.EqualFold(rest[:len(name)+1], name+"=") {
				chunks = append(chunks, value[start:index])
				start = index + 1
				break
			}
		}
	}
	chunks = append(chunks, value[start:])
	return chunks
}

// ImageMIME detects supported poster formats.
func ImageMIME(raw []byte) (string, error) {
	switch {
	case bytes.HasPrefix(raw, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png", nil
	case bytes.HasPrefix(raw, []byte("\xff\xd8\xff")):
		return "image/jpeg", nil
	case bytes.HasPrefix(raw, []byte("GIF87a")) || bytes.HasPrefix(raw, []byte("GIF89a")):
		return "image/gif", nil
	case bytes.HasPrefix(raw, []byte("RIFF")) && len(raw) >= 12 && string(raw[8:12]) == "WEBP":
		return "image/webp", nil
	case len(raw) >= 12 && string(raw[4:8]) == "ftyp" && (string(raw[8:12]) == "avif" || string(raw[8:12]) == "avis"):
		return "image/avif", nil
	case bytes.HasPrefix(raw, []byte("BM")):
		return "image/bmp", nil
	case bytes.HasPrefix(raw, []byte("\x00\x00\x01\x00")):
		return "image/x-icon", nil
	}
	return "", errors.New("站源未返回可识别的封面图片")
}
