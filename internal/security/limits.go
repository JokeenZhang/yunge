package security

import (
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strings"

	"github.com/andybalholm/brotli"
	_ "golang.org/x/image/webp"
)

const (
	// MaxHTMLBytes caps downloaded HTML documents at 10 MB.
	MaxHTMLBytes int64 = 10 << 20
	// MaxImageBytes caps a single downloaded image at 20 MB.
	MaxImageBytes int64 = 20 << 20
	// MaxArticleTotalBytes caps total media payload fetched for a single article at 50 MB.
	MaxArticleTotalBytes int64 = 50 << 20
	// MaxImagePixels guards against image decompression/pixel bombs (e.g., >5000x5000).
	MaxImagePixels int64 = 25_000_000
	// MaxCompressedRatio caps compressed input relative to maxBytes.
	maxCompressedCap int64 = 25 << 20
)

var (
	// ErrResponseTooLarge is returned when a response body or decoded payload exceeds limits.
	ErrResponseTooLarge = errors.New("response body exceeds size limit")
	// ErrImageTooLarge is returned when an image exceeds pixel or byte limits.
	ErrImageTooLarge = errors.New("image exceeds pixel or byte limit")
)

// ReadLimitedBody safely reads and decompresses an HTTP response body while enforcing
// byte caps on both the raw wire stream and the decompressed output.
func ReadLimitedBody(resp *http.Response, maxBytes int64) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, fmt.Errorf("empty response body")
	}
	if maxBytes <= 0 {
		maxBytes = MaxHTMLBytes
	}
	encoding := strings.ToLower(strings.TrimSpace(resp.Header.Get("Content-Encoding")))
	isCompressed := encoding != "" && encoding != "identity"
	compLimit := maxBytes
	if isCompressed && compLimit > maxCompressedCap {
		compLimit = maxCompressedCap
	}
	rawLimited := io.LimitReader(resp.Body, compLimit+1)

	var reader io.Reader = rawLimited
	var closer io.Closer
	switch encoding {
	case "", "identity":
		// Use rawLimited directly.
	case "gzip":
		gr, err := gzip.NewReader(rawLimited)
		if err != nil {
			return nil, fmt.Errorf("open gzip stream: %w", err)
		}
		reader = gr
		closer = gr
	case "br":
		reader = brotli.NewReader(rawLimited)
	case "deflate":
		zr, err := zlib.NewReader(rawLimited)
		if err != nil {
			return nil, fmt.Errorf("open deflate stream: %w", err)
		}
		reader = zr
		closer = zr
	default:
		return nil, fmt.Errorf("unsupported Content-Encoding %q", encoding)
	}
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}

	data, err := io.ReadAll(io.LimitReader(reader, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("%w: exceeded %d bytes", ErrResponseTooLarge, maxBytes)
	}
	return data, nil
}

// CheckImageDimensions inspects image header dimensions without decoding full pixel buffers
// and rejects images exceeding byte or total pixel budgets.
func CheckImageDimensions(data []byte) (int, int, string, error) {
	if int64(len(data)) > MaxImageBytes {
		return 0, 0, "", fmt.Errorf("%w: %d bytes > %d", ErrImageTooLarge, len(data), MaxImageBytes)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return 0, 0, "", fmt.Errorf("decode image config: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, format, fmt.Errorf("%w: invalid dimensions %dx%d", ErrImageTooLarge, cfg.Width, cfg.Height)
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > MaxImagePixels {
		return cfg.Width, cfg.Height, format, fmt.Errorf(
			"%w: %dx%d (%d pixels > %d)",
			ErrImageTooLarge, cfg.Width, cfg.Height, pixels, MaxImagePixels,
		)
	}
	return cfg.Width, cfg.Height, format, nil
}
