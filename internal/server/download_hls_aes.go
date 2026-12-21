package server

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Only the standard HLS identity key format is supported here. Keys come
// from the same authorized media routes used by the player.
type hlsAESKey struct {
	address string
	iv      *[aes.BlockSize]byte
}

func parseHLSKey(base *url.URL, line string) (*hlsAESKey, error) {
	method, format := playlistAttribute(line, "METHOD"), playlistAttribute(line, "KEYFORMAT")
	if method == "NONE" && format == "" {
		return nil, nil
	}
	if method != "AES-128" || (format != "" && format != "identity") {
		return nil, errors.New("此线路使用当前下载器不支持的加密格式，请更换线路")
	}
	if versions := playlistAttribute(line, "KEYFORMATVERSIONS"); versions != "" && !strings.Contains("/"+versions+"/", "/1/") {
		return nil, errors.New("此线路使用当前下载器不支持的密钥版本")
	}
	uri := playlistAttribute(line, "URI")
	address, err := base.Parse(uri)
	if uri == "" || err != nil || !localMedia(base, address) {
		return nil, errors.New("视频清单没有提供可访问的 HLS 密钥地址")
	}
	key := &hlsAESKey{address: address.String()}
	if value := playlistAttribute(line, "IV"); value != "" {
		if !strings.HasPrefix(strings.ToLower(value), "0x") || len(value) <= 2 || len(value) > 2+2*aes.BlockSize {
			return nil, errors.New("HLS 清单中的初始化向量无效")
		}
		digits := value[2:]
		if len(digits)%2 != 0 {
			digits = "0" + digits
		}
		key.iv = new([aes.BlockSize]byte)
		if _, err := hex.Decode(key.iv[aes.BlockSize-len(digits)/2:], []byte(digits)); err != nil {
			return nil, errors.New("HLS 清单中的初始化向量无效")
		}
	}
	return key, nil
}

type hlsKeyCache struct {
	key   *hlsAESKey
	block cipher.Block
}

func (cache *hlsKeyCache) decrypter(ctx context.Context, key *hlsAESKey, sequence uint64) (cipher.BlockMode, error) {
	if cache.key != key {
		response, err := openDownload(ctx, key.address, "", "")
		if err != nil {
			return nil, err
		}
		defer response.Body.Close()
		if response.StatusCode != http.StatusOK {
			return nil, downloadStatusError("读取 HLS 密钥失败", response.StatusCode)
		}
		raw, err := io.ReadAll(io.LimitReader(response.Body, aes.BlockSize+1))
		if err != nil {
			return nil, transientDownloadError{err}
		}
		defer clear(raw)
		if len(raw) != aes.BlockSize {
			return nil, errors.New("HLS 站源未返回有效的 16 字节密钥")
		}
		block, err := aes.NewCipher(raw)
		if err != nil {
			return nil, err
		}
		cache.key, cache.block = key, block
	}
	var iv [aes.BlockSize]byte
	if key.iv != nil {
		iv = *key.iv
	} else {
		binary.BigEndian.PutUint64(iv[8:], sequence)
	}
	return cipher.NewCBCDecrypter(cache.block, iv[:]), nil
}

// The last block contains PKCS#7 padding. Peek one additional byte to
// distinguish the last chunk from a full chunk followed by more ciphertext.
func saveHLSEncrypted(w io.Writer, body io.Reader, size int64, decrypter cipher.BlockMode, checkHeader bool) error {
	const chunkSize = 32 * 1024
	reader := bufio.NewReaderSize(body, chunkSize+1)
	buffer := make([]byte, chunkSize)
	var received int64
	invalid := errors.New("HLS 视频分片数据无效，请重新播放后再试")
	for {
		chunk, err := reader.Peek(chunkSize + 1)
		if err != nil && err != io.EOF {
			return transientDownloadError{err}
		}
		last := err == io.EOF
		n := copy(buffer, chunk)
		received += int64(n)
		if size >= 0 && last && received < size {
			return transientDownloadError{io.ErrUnexpectedEOF}
		}
		if n == 0 || n%aes.BlockSize != 0 || (size >= 0 && received > size) {
			return invalid
		}
		_, _ = reader.Discard(n)
		data := buffer[:n]
		decrypter.CryptBlocks(data, data)
		if last {
			padding := int(data[len(data)-1])
			if padding < 1 || padding > aes.BlockSize || !bytes.Equal(data[len(data)-padding:], bytes.Repeat([]byte{byte(padding)}, padding)) {
				return invalid
			}
			data = data[:len(data)-padding]
		}
		if checkHeader && received == int64(n) && (isInvalidMedia(data) || startsWithM3U8(data)) {
			return invalid
		}
		if _, err := w.Write(data); err != nil {
			return err
		}
		if last {
			return nil
		}
	}
}
