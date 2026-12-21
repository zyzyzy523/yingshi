package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
)

const (
	minParallelDownload = 8 << 20
	downloadRangeSize   = 2 << 20
	maxDownloadRanges   = 1024
)

var errRangeNotSupported = errors.New("站源不支持并行字节范围")

type downloadRange struct {
	start, end int64 // end is exclusive
	written    int64
}

func splitDownloadRanges(total int64) []downloadRange {
	size := max(downloadRangeSize, total/maxDownloadRanges+1)
	var ranges []downloadRange
	for start := int64(0); start < total; {
		end := start + min(size, total-start)
		ranges = append(ranges, downloadRange{start: start, end: end})
		start = end
	}
	return ranges
}

func downloadValidator(etag, modified string) string {
	if strings.HasPrefix(etag, `"`) && strings.HasSuffix(etag, `"`) {
		return etag
	}
	if _, err := http.ParseTime(modified); err == nil {
		return modified
	}
	return ""
}

func (checkpoint *downloadCheckpoint) useSingleStream() {
	// The sequential downloader can retain only the contiguous prefix.
	for _, part := range checkpoint.ranges {
		checkpoint.size = part.start + part.written
		if part.written != part.end-part.start {
			break
		}
	}
	checkpoint.ranges = nil
	checkpoint.singleStream = true
}

func (app *App) saveRanges(ctx context.Context, job *downloadJob, address string) error {
	checkpoint := &job.checkpoint
	file, err := app.openPartial(job)
	if err != nil {
		return err
	}
	defer file.Close()

	ranges := checkpoint.ranges
	for next := 0; next < len(ranges); {
		batch := make([]*downloadRange, 0, downloadWorkers)
		for next < len(ranges) && len(batch) < downloadWorkers {
			part := &ranges[next]
			if part.written != part.end-part.start {
				batch = append(batch, part)
			}
			next++
		}
		results := downloadBatch(len(batch), func(i int) error {
			part := batch[i]
			return app.retryDownload(ctx, job, func() error {
				return app.writeRange(ctx, job, file, address, part)
			})
		})
		var failed error
		for _, err := range results {
			if errors.Is(err, errRangeNotSupported) {
				return err
			}
			if err != nil && failed == nil {
				failed = err
			}
		}
		if failed != nil {
			return failed
		}
		app.downloadMu.Lock()
		job.retrying = false
		app.downloadMu.Unlock()
	}
	if err := file.Close(); err != nil {
		return err
	}
	checkpoint.complete = true
	return nil
}

func (app *App) writeRange(ctx context.Context, job *downloadJob, file *os.File, address string, part *downloadRange) error {
	checkpoint := &job.checkpoint
	start := part.start + part.written
	if start == part.end {
		return nil
	}
	validator := downloadValidator(checkpoint.etag, checkpoint.modified)
	response, err := openDownload(ctx, address, fmt.Sprintf("bytes=%d-%d", start, part.end-1), validator)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusOK, http.StatusRequestedRangeNotSatisfiable, http.StatusMethodNotAllowed:
		return errRangeNotSupported
	case http.StatusPartialContent:
	default:
		return downloadStatusError("分块下载失败", response.StatusCode)
	}

	r := parseContentRange(response.Header.Get("Content-Range"))
	if r == nil || int64(r[0]) != start || int64(r[1]) != part.end-1 || int64(r[2]) != checkpoint.total ||
		response.ContentLength != part.end-start ||
		downloadValidator(response.Header.Get("ETag"), response.Header.Get("Last-Modified")) != validator {
		return errRangeNotSupported
	}
	writer := &rangeDownloadWriter{
		file: file, part: part, progress: func(n int64) {
			app.downloadMu.Lock()
			job.done += n
			app.downloadMu.Unlock()
		},
	}
	_, copyErr := io.Copy(writer, response.Body)
	if writer.err != nil {
		return writer.err
	}
	if part.start+part.written != part.end {
		if copyErr == nil {
			copyErr = io.ErrUnexpectedEOF
		}
		return transientDownloadError{fmt.Errorf("分块连接中断：%w", copyErr)}
	}
	return nil
}

type rangeDownloadWriter struct {
	file     *os.File
	part     *downloadRange
	err      error
	progress func(int64)
}

func (writer *rangeDownloadWriter) Write(data []byte) (int, error) {
	n, err := writer.file.WriteAt(data, writer.part.start+writer.part.written)
	writer.err = err
	writer.part.written += int64(n)
	writer.progress(int64(n))
	return n, err
}
