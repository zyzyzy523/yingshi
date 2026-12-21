package tvbox

import (
	"os"
	"reflect"
	"strconv"

	"yingshi/internal/jsonutil"
)

func text(value any) string {
	if value == nil {
		return ""
	}
	return jsonutil.Text(value)
}

func intText(value int) string { return strconv.Itoa(value) }

func cloneMap(value map[string]any) map[string]any {
	copied := make(map[string]any, len(value))
	for key, item := range value {
		copied[key] = item
	}
	return copied
}

func mapsEqual(left, right map[string]any) bool { return reflect.DeepEqual(left, right) }

func userHome() (string, error) { return os.UserHomeDir() }

func fileInfo(path string) (bool, error) {
	info, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return info.Mode().IsRegular(), nil
}
