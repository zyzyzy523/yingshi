package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLocalVideo(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"样片 #1.TS", "film 100%.mp4", "test.m2ts", "test.mkv", "text.txt", "bad.ts m2ts"} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte("test"), 0600); err != nil {
			t.Fatal(err)
		}
		address, title, err := localVideo(path)
		if name == "text.txt" || name == "bad.ts m2ts" {
			if err == nil {
				t.Fatalf("accepted %s", name)
			}
			continue
		}
		if err != nil || title != name || !strings.HasPrefix(address.String(), "file:///") {
			t.Fatalf("invalid file %q: %v", title, err)
		}
		again, _, err := localVideo(address.String())
		if err != nil || *again != *address {
			t.Fatalf("file URI did not round-trip: %v", err)
		}
	}
	for _, path := range []string{"file://other-host/movie.ts", "movie.ts", "https://example.com/file.ts", dir, filepath.Join(dir, "missing.ts")} {
		if _, _, err := localVideo(path); err == nil {
			t.Fatalf("accepted %s", path)
		}
	}
}
