package provider

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

const openAIAPI = "https://api.openai.com/v1"

// A compatible wire does not imply support for optional features. Custom
// endpoints must be individually opted in by their full API root.
func serviceTier(base string) string {
	tier := os.Getenv("GOLDER_SERVICE_TIER")
	if tier == "priority" && strings.TrimRight(base, "/") == openAIAPI {
		return tier
	}
	if (tier == "priority" || tier == "ultrafast") && endpointOptIn("GOLDER_TIER_ENDPOINTS", base) {
		return tier
	}
	return ""
}

func requestEncoding(base string, wire Wire) string {
	switch os.Getenv("GOLDER_REQUEST_COMPRESSION") {
	case "auto", "1":
	default:
		return ""
	}
	base = strings.TrimRight(base, "/")
	switch {
	case wire == WireMessages && base == anthropicBaseURL, endpointOptIn("GOLDER_GZIP_ENDPOINTS", base):
		return "gzip"
	case wire == WireResponses && base == openAIAPI, endpointOptIn("GOLDER_ZSTD_ENDPOINTS", base):
		return "zstd"
	}
	return ""
}

var fastZstd = sync.OnceValues(func() (*zstd.Encoder, error) {
	return zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(1))
})

// Prepare a separate replayable request. Never consume an unknown reader or
// mutate a request the SDK may reuse on a retry. Keep the original for 415.
func compressRequest(r *http.Request, encoding string) *http.Request {
	if encoding == "" || r.Method != "POST" || r.ContentLength < 32<<10 || r.ContentLength > 32<<20 || r.GetBody == nil || r.Header.Get("Content-Encoding") != "" || r.Context().Err() != nil {
		return r
	}
	started := time.Now()
	reader, err := r.GetBody()
	if err != nil {
		return r
	}
	data, err := io.ReadAll(io.LimitReader(reader, r.ContentLength+1))
	reader.Close()
	if err != nil || int64(len(data)) != r.ContentLength {
		return r
	}
	var packed []byte
	switch encoding {
	case "gzip":
		var buf bytes.Buffer
		z, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if _, err := z.Write(data); err != nil || z.Close() != nil {
			return r
		}
		packed = buf.Bytes()
	case "zstd":
		z, err := fastZstd()
		if err != nil {
			return r
		}
		packed = z.EncodeAll(data, nil)
	default:
		return r
	}
	mbps, err := strconv.Atoi(os.Getenv("GOLDER_UPLINK_MBPS"))
	if err != nil || mbps < 1 || mbps > 100000 {
		mbps = 10
	}
	saved := time.Duration(len(data)-len(packed)) * 8 * time.Microsecond / time.Duration(mbps)
	if saved < 15*time.Millisecond+time.Since(started) {
		return r
	}
	out := r.Clone(r.Context())
	out.Header.Set("Content-Encoding", encoding)
	out.Header.Del("Content-Length")
	out.ContentLength = int64(len(packed))
	out.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(packed)), nil }
	out.Body, _ = out.GetBody()
	return out
}
