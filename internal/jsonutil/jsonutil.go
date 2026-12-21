// Package jsonutil keeps opaque configuration JSON round-trippable.
package jsonutil

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
)

// DecodeAny decodes JSON into map[string]any, []any, string, bool, nil or
// json.Number. Numbers stay textual so large video identifiers survive a
// load/save round trip unchanged.
func DecodeAny(raw []byte) (any, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, errors.New("JSON 末尾有多余内容")
	}
	return value, nil
}

// DecodeObject decodes a JSON object.
func DecodeObject(raw []byte) (map[string]any, error) {
	value, err := DecodeAny(raw)
	if err != nil {
		return nil, err
	}
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("配置需要是 JSON 对象")
	}
	return object, nil
}

// Marshal encodes without escaping non-ASCII text.
func Marshal(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// MarshalIndent encodes readable configuration files.
func MarshalIndent(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// Text reflects Python's str()/JSON text conventions used by source plugins.
func Text(value any) string {
	switch typed := value.(type) {
	case nil:
		return "None"
	case string:
		return typed
	case bool:
		if typed {
			return "True"
		}
		return "False"
	case json.Number:
		return typed.String()
	case float64:
		return trimFloat(typed)
	default:
		encoded, err := Marshal(value)
		if err != nil {
			return ""
		}
		return string(encoded)
	}
}

func trimFloat(value float64) string {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "0"
	}
	return string(encoded)
}

// Int coerces a JSON value to an int with a fallback.
func Int(value any, fallback int) int {
	switch typed := value.(type) {
	case json.Number:
		if parsed, err := typed.Int64(); err == nil {
			return int(parsed)
		}
		if parsed, err := typed.Float64(); err == nil {
			return int(parsed)
		}
	case float64:
		return int(typed)
	case int:
		return typed
	case int64:
		return int(typed)
	case string:
		var parsed int
		if _, err := fmtSscan(typed, &parsed); err == nil {
			return parsed
		}
	}
	return fallback
}

func fmtSscan(text string, target *int) (int, error) {
	decoded, err := DecodeAny([]byte(text))
	if err != nil {
		return 0, err
	}
	number, ok := decoded.(json.Number)
	if !ok {
		return 0, errors.New("not a number")
	}
	parsed, err := number.Int64()
	if err != nil {
		return 0, err
	}
	*target = int(parsed)
	return 1, nil
}
