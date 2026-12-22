package server

import (
	"io"
	"net/http"
	"strconv"
)

// Direct HTML video (including WKWebView) has no buffer duration setting.
// Read ahead within the player's existing HTTP range, without another request.
// Browsers can issue overlapping ranges during scrubbing, so limit both the
// number of buffered responses and the queue size per response.
var readAheadSlots = make(chan struct{}, 4)

func browserReadAhead(request *http.Request, size int) int {
	if size < 1024*1024 {
		return 0
	}
	multiplier, err := strconv.Atoi(request.URL.Query().Get("readAhead"))
	if err != nil || multiplier < 2 || multiplier > 5 {
		return 0
	}
	return min(size, (multiplier-1)*2*1024*1024)
}

// copyAhead returns false if the caller should use its normal streaming loop.
func copyAhead(w http.ResponseWriter, request *http.Request, r io.Reader, size int) (bool, error) {
	ahead := browserReadAhead(request, size)
	if ahead == 0 {
		return false, nil
	}
	select {
	case readAheadSlots <- struct{}{}:
		defer func() { <-readAheadSlots }()
	default:
		return false, nil
	}
	const block = 64 * 1024
	type chunk struct {
		data []byte
		err  error
	}
	count := (ahead + block - 1) / block
	ready := make(chan chunk, count)
	free := make(chan []byte, count)
	done := make(chan struct{})
	defer close(done)
	for i := 0; i < count; i++ {
		free <- make([]byte, block)
	}
	ctx := request.Context()
	go func() {
		defer close(ready)
		for remaining := size; remaining > 0; {
			var buf []byte
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case buf = <-free:
			}
			n, err := r.Read(buf[:min(remaining, len(buf))])
			remaining -= n
			if err == io.EOF {
				if remaining == 0 {
					err = nil
				} else {
					err = io.ErrUnexpectedEOF
				}
			}
			// Each queued block owns one buffer until the writer returns it.
			ready <- chunk{buf[:n], err}
			if err != nil {
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return true, ctx.Err()
		case part, ok := <-ready:
			if !ok {
				return true, ctx.Err()
			}
			if len(part.data) > 0 {
				if _, err := w.Write(part.data); err != nil {
					return true, err
				}
			}
			if part.err != nil {
				return true, part.err
			}
			free <- part.data[:cap(part.data)]
		}
	}
}
