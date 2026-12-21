package tvbox

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/url"
	"regexp"
	"strings"
)

// Unpack decodes an inline TVBox local-proxy playback ticket. Keys are
// supplied by the user's configured parser for the selected video.
func Unpack(rawURL string) (string, map[string]any, error) {
	address, err := url.Parse(rawURL)
	if err != nil || !isLoopback(address.Hostname()) || address.Path != "/proxy" {
		return "", nil, nil
	}
	params := firstValues(address.RawQuery, false)
	kind := params["do"]
	if (kind != "youku4k" && kind != "iqiyi4k") || params["kind"] != "m3u8" || params["m"] == "" {
		return "", nil, errors.New("解析接口返回尚未支持的 TVBox 本机代理，请配置返回标准视频地址的解析接口")
	}
	remoteBytes, err := unbase64(params["m"])
	if err != nil {
		return "", nil, errors.New("TVBox 播放凭据无效，请重新选集")
	}
	remote := string(remoteBytes)
	encoded := params["k"]
	if kind == "iqiyi4k" && encoded != "" {
		wrapped, err := unbase64(encoded)
		if err != nil {
			return "", nil, errors.New("TVBox 播放凭据无效，请重新选集")
		}
		mask := []byte("iq4k2026")
		clear := make([]byte, len(wrapped))
		for index, value := range wrapped {
			clear[index] = value ^ mask[index%len(mask)]
		}
		encoded = string(clear)
	}
	key := []byte{}
	if encoded != "" {
		key, err = hex.DecodeString(encoded)
		if err != nil || len(key) != 16 {
			return "", nil, errors.New("TVBox 播放凭据无效，请重新选集")
		}
	}
	return remote, map[string]any{"kind": kind, "key": hex.EncodeToString(key)}, nil
}

func isLoopback(host string) bool {
	host = strings.ToLower(host)
	return host == "127.0.0.1" || host == "localhost" || host == "::1"
}

func unbase64(value string) ([]byte, error) {
	value = strings.TrimRight(value, "=")
	value = strings.NewReplacer("-", "+", "_", "/").Replace(value)
	if remainder := len(value) % 4; remainder != 0 {
		value += strings.Repeat("=", 4-remainder)
	}
	return base64.StdEncoding.DecodeString(value)
}

func firstValues(query string, keepBlank bool) map[string]string {
	values, _ := url.ParseQuery(query)
	result := map[string]string{}
	for key, items := range values {
		if len(items) == 0 {
			continue
		}
		if items[0] == "" && !keepBlank {
			continue
		}
		result[key] = items[0]
	}
	return result
}

type packetRange struct {
	start  int
	length int
	first  bool
}

func tsRanges(raw []byte, pid int) []packetRange {
	ranges := []packetRange{}
	for start := 0; start <= len(raw)-188; start += 188 {
		if raw[start] != 0x47 || (int(raw[start+1]&31)<<8|int(raw[start+2])) != pid {
			continue
		}
		flags := raw[start+3] >> 4
		offset := 4
		if flags&2 != 0 {
			offset = 5 + int(raw[start+4])
		}
		if flags&1 != 0 && offset < 188 {
			ranges = append(ranges, packetRange{start + offset, 188 - offset, raw[start+1]&64 != 0})
		}
	}
	return ranges
}

func pesHeader(payload []byte) int {
	if len(payload) >= 9 && payload[0] == 0 && payload[1] == 0 && payload[2] == 1 && payload[3] >= 0xbc && payload[3] <= 0xef {
		return 9 + int(payload[8])
	}
	return 0
}

func aesDecryptECB(block cipher.Block, data []byte) {
	blockSize := block.BlockSize()
	for offset := 0; offset+blockSize <= len(data); offset += blockSize {
		block.Decrypt(data[offset:offset+blockSize], data[offset:offset+blockSize])
	}
}

func decodeYouku(raw, key []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("解析接口未提供此视频的有效播放凭据")
	}
	output := append([]byte(nil), raw...)
	video := tsRanges(raw, 256)
	for _, part := range video {
		if !part.first {
			continue
		}
		payload := raw[part.start : part.start+part.length]
		offset := pesHeader(payload)
		if offset+5 <= len(payload) {
			prefix := payload[offset : offset+5]
			if prefix[0] == 0 && prefix[1] == 0 && prefix[2] == 0 && prefix[3] == 1 {
				streamType := (prefix[4] >> 1) & 63
				if streamType == 32 || streamType == 33 || streamType == 34 || streamType == 35 || streamType == 39 {
					return raw, nil
				}
			}
		}
		break
	}
	for _, pid := range []int{256, 257} {
		ranges := tsRanges(raw, pid)
		keepPES := false
		for _, part := range ranges {
			if part.first && part.length >= 4 && pesHeader(raw[part.start:part.start+part.length]) != 0 {
				keepPES = true
				break
			}
		}
		groups := [][]packetRange{}
		group := []packetRange{}
		for _, part := range ranges {
			if part.first && len(group) > 0 {
				groups = append(groups, group)
				group = []packetRange{}
			}
			group = append(group, part)
		}
		if len(group) > 0 {
			groups = append(groups, group)
		}
		for _, group := range groups {
			payload := []byte{}
			for _, part := range group {
				payload = append(payload, raw[part.start:part.start+part.length]...)
			}
			offset := 0
			if keepPES && len(payload) >= 9 {
				offset = 9 + int(payload[8])
			}
			size := (len(payload) - offset) / 16 * 16
			if size <= 0 || offset < 0 || offset+size > len(payload) {
				continue
			}
			aesDecryptECB(block, payload[offset:offset+size])
			position := 0
			for _, part := range group {
				copy(output[part.start:part.start+part.length], payload[position:position+part.length])
				position += part.length
			}
		}
	}
	return output, nil
}

var nalPattern = regexp.MustCompile(`\x00\x00\x01[\x00-\x7e][\x01-\x07]`)

func decodeIqiyi(raw, key []byte) ([]byte, error) {
	marker := regexp.MustCompile(`\|v([0-9a-fA-F]{32})\|`).FindSubmatch(raw[:minInt(2048, len(raw))])
	if marker == nil {
		return nil, errors.New("爱奇艺分片缺少必要的播放标记，请重新选集")
	}
	iv, err := hex.DecodeString(string(marker[1]))
	if err != nil || len(iv) < 12 {
		return nil, errors.New("爱奇艺分片缺少必要的播放标记，请重新选集")
	}
	iv = iv[:12]
	sync := -1
	limit := minInt(564, maxInt(0, len(raw)-376))
	for index := 0; index < limit; index++ {
		if raw[index] == 0x47 && raw[index+188] == 0x47 && raw[index+376] == 0x47 {
			sync = index
			break
		}
	}
	if sync < 0 {
		return nil, errors.New("爱奇艺分片不是有效 TS 视频")
	}
	ranges := [][2]int{}
	leading := []int{}
	started := false
	payload := []byte{}
	for _, part := range tsRanges(raw[sync:], 256) {
		start := part.start + sync
		length := part.length
		if part.first {
			header := pesHeader(raw[start : start+length])
			started = header > 0 && header < length
			if started {
				start += header
				length -= header
			}
		} else if !started {
			leading = append(leading, start)
		}
		if started {
			ranges = append(ranges, [2]int{start, length})
			payload = append(payload, raw[start:start+length]...)
		}
	}
	nals := []int{}
	for _, match := range nalPattern.FindAllIndex(payload, -1) {
		position := match[0]
		if payload[position+3]&129 == 0 {
			nals = append(nals, position)
		}
	}
	if len(nals) == 0 {
		return nil, errors.New("爱奇艺分片未返回可解码的画面")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("解析接口未提供此视频的有效播放凭据")
	}
	counter := make([]byte, aes.BlockSize)
	for index, position := range nals {
		end := len(payload)
		if index+1 < len(nals) {
			end = nals[index+1]
		}
		start := position + 5
		bound := end
		if end-4 > start {
			bound = end - 4
		}
		if start > bound || start > len(payload) || bound > len(payload) {
			continue
		}
		clear := bytes.ReplaceAll(payload[start:bound], []byte{0, 0, 3}, []byte{0, 0})
		if len(clear) == 0 {
			continue
		}
		mask := make([]byte, 0, len(clear))
		for blockIndex := 0; blockIndex < (len(clear)+15)/16; blockIndex++ {
			copy(counter, iv)
			value := blockIndex + 1
			counter[12] = byte(value >> 24)
			counter[13] = byte(value >> 16)
			counter[14] = byte(value >> 8)
			counter[15] = byte(value)
			if blockIndex%10 == 0 || len(clear)-blockIndex*16 < 17 {
				encrypted := make([]byte, aes.BlockSize)
				block.Encrypt(encrypted, counter)
				mask = append(mask, encrypted...)
			} else {
				mask = append(mask, counter...)
			}
		}
		for offset := 0; offset < len(clear); offset++ {
			payload[start+offset] = clear[offset] ^ mask[offset]
		}
	}
	output := append([]byte(nil), raw...)
	position := 0
	for _, item := range ranges {
		copy(output[item[0]:item[0]+item[1]], payload[position:position+item[1]])
		position += item[1]
	}
	if len(leading) > 0 && len(ranges) > 0 {
		firstPacket := (ranges[0][0]-sync)/188*188 + sync
		for start := sync; start < firstPacket; start += 188 {
			if start+188 <= len(output) && (int(output[start+1]&31)<<8|int(output[start+2])) == 256 {
				copy(output[start+1:start+188], append([]byte{0x1f, 0xff, 0x10}, bytes.Repeat([]byte{0xff}, 184)...))
			}
		}
	}
	return output, nil
}

// HTTPURL expands TVBox's proxy:// shorthand.
func HTTPURL(raw string) string {
	if strings.HasPrefix(strings.ToLower(raw), "proxy://") {
		return "http://127.0.0.1:9978/proxy?" + strings.TrimLeft(raw[len("proxy://"):], "?")
	}
	return raw
}

// ProxyParams returns TVBox local-proxy parameters when the address belongs
// to a TVBox proxy endpoint.
func ProxyParams(raw string) map[string]string {
	address, err := url.Parse(HTTPURL(raw))
	if err != nil || (address.Scheme != "http" && address.Scheme != "https") ||
		!isLoopback(address.Hostname()) || address.Path != "/proxy" {
		return nil
	}
	params := firstValues(address.RawQuery, true)
	if address.Port() == "9978" {
		return params
	}
	switch params["do"] {
	case "py", "js", "youku4k", "iqiyi4k":
		return params
	}
	return nil
}

// ProxySourceType maps a proxy action to the source type that can serve it.
func ProxySourceType(params map[string]string) string {
	switch params["do"] {
	case "py":
		return "python"
	case "js":
		return "js"
	}
	return ""
}

// MediaExtension guesses a media suffix from proxy parameters or a MIME type.
func MediaExtension(params map[string]string, mediaFormat string) string {
	for _, key := range []string{"kind", "type", "format"} {
		switch strings.ToLower(params[key]) {
		case "m3u8", "hls", "playlist":
			return ".m3u8"
		case "mpd", "mp4", "ts":
			return "." + strings.ToLower(params[key])
		}
	}
	mime := strings.ToLower(strings.TrimSpace(strings.SplitN(mediaFormat, ";", 2)[0]))
	switch mime {
	case "application/vnd.apple.mpegurl", "application/x-mpegurl":
		return ".m3u8"
	case "application/dash+xml":
		return ".mpd"
	case "video/mp4":
		return ".mp4"
	case "video/mp2t":
		return ".ts"
	}
	return ""
}

// DecodeSegment decrypts a TVBox youku/iqiyi media segment when required.
func DecodeSegment(raw []byte, transform map[string]any) ([]byte, error) {
	if encrypted, ok := transform["encrypted"].(bool); ok && !encrypted {
		return raw, nil
	}
	keyText, _ := transform["key"].(string)
	key, err := hex.DecodeString(keyText)
	if err != nil || len(key) != 16 {
		return nil, errors.New("解析接口未提供此视频的有效播放凭据")
	}
	if transform["kind"] == "youku4k" {
		return decodeYouku(raw, key)
	}
	return decodeIqiyi(raw, key)
}

func minInt(left, right int) int {
	if left < right {
		return left
	}
	return right
}

func maxInt(left, right int) int {
	if left > right {
		return left
	}
	return right
}
