package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"yingshi/internal/playback"
)

// A long VOD playlist is rewritten before the decoder can fetch the first segment.
func BenchmarkRewriteVOD(b *testing.B) {
	for _, n := range []int{500, 2000} {
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			const address = "https://example.org/movie/index.m3u8"
			entry := &playback.Entry{URL: address, Origin: "https://example.org"}
			var s strings.Builder
			s.WriteString("#EXTM3U\n")
			for i := 0; i < n; i++ {
				fmt.Fprintf(&s, "#EXTINF:6,\npart%d.ts\n", i)
			}
			s.WriteString("#EXT-X-ENDLIST\n")
			raw := []byte(s.String())
			for b.Loop() {
				app := New(playback.NewRegistry(0), nil, nil)
				rec := httptest.NewRecorder()
				app.writeHLS(rec, entry, raw, address, nil, 0)
				if rec.Code != 200 || strings.Count(rec.Body.String(), "/media/") != n {
					b.Fatal("bad rewrite")
				}
			}
		})
	}
}
