package media

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/gif"
	"image/jpeg"
	"image/png"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/yunge-org/yunge/internal/security"
	xdraw "golang.org/x/image/draw"
)

const (
	passthroughMinBytes = 15 * 1024
	gifStaticMaxBytes   = 10 * 1024 * 1024
	maxPhotoLongEdge    = 2048
	transcodeTimeout    = 20 * time.Second
)

// TranscodeResult holds the processed media payload and metadata ready for CAS storage.
type TranscodeResult struct {
	Data     []byte
	MimeType string
	Ext      string
	Width    int
	Height   int
}

// Transcoder applies differentiated WebP conversion rules using short-lived cwebp/gif2webp subprocesses.
type Transcoder struct {
	cwebpBin    string
	gif2webpBin string
	logger      *slog.Logger
}

// NewTranscoder resolves optional external WebP tools and logs if unavailable.
func NewTranscoder(cwebpPath, gif2webpPath string, logger *slog.Logger) *Transcoder {
	if logger == nil {
		logger = slog.Default()
	}
	t := &Transcoder{logger: logger}
	if p, err := exec.LookPath(cwebpPath); err == nil {
		t.cwebpBin = p
	} else {
		logger.Warn("cwebp not found; raster images will fall back to original safe format", "configured", cwebpPath)
	}
	if p, err := exec.LookPath(gif2webpPath); err == nil {
		t.gif2webpBin = p
	} else {
		logger.Warn("gif2webp not found; animated GIFs will fall back to original format", "configured", gif2webpPath)
	}
	return t
}

// Process validates, sanitizes, optionally resizes/orients, and transcodes media bytes.
func (t *Transcoder) Process(ctx context.Context, raw []byte, mimeHint string) (TranscodeResult, error) {
	detected := detectMediaType(raw, mimeHint)

	if detected == "image/svg+xml" {
		cleaned, err := security.SanitizeSVG(raw)
		if err != nil {
			return TranscodeResult{}, fmt.Errorf("sanitize svg: %w", err)
		}
		return TranscodeResult{
			Data:     cleaned,
			MimeType: "image/svg+xml",
			Ext:      "svg",
		}, nil
	}

	w, h, format, err := security.CheckImageDimensions(raw)
	if err != nil {
		return TranscodeResult{}, err
	}

	// Already modern formats pass through untouched.
	if format == "webp" || detected == "image/webp" {
		return TranscodeResult{Data: raw, MimeType: "image/webp", Ext: "webp", Width: w, Height: h}, nil
	}
	if detected == "image/avif" {
		return TranscodeResult{Data: raw, MimeType: "image/avif", Ext: "avif", Width: w, Height: h}, nil
	}

	// Small assets (< 15 KB) skip transcoding overhead.
	if len(raw) < passthroughMinBytes {
		return TranscodeResult{
			Data:     raw,
			MimeType: extToMIME(format, detected),
			Ext:      normExt(format, detected),
			Width:    w,
			Height:   h,
		}, nil
	}

	switch format {
	case "gif":
		return t.processGIF(ctx, raw, w, h)
	case "png":
		return t.processPNG(ctx, raw, w, h)
	case "jpeg":
		return t.processJPEG(ctx, raw, w, h)
	default:
		return TranscodeResult{
			Data:     raw,
			MimeType: extToMIME(format, detected),
			Ext:      normExt(format, detected),
			Width:    w,
			Height:   h,
		}, nil
	}
}

func (t *Transcoder) processGIF(ctx context.Context, raw []byte, w, h int) (TranscodeResult, error) {
	if len(raw) > gifStaticMaxBytes {
		// Oversized GIF (> 10 MB): decode only the first frame to avoid multi-frame memory bombs.
		firstFrame, err := gif.Decode(bytes.NewReader(raw))
		if err != nil {
			t.logger.Warn("gif first-frame decode failed, keeping original gif", "err", err)
		} else {
			var pngBuf bytes.Buffer
			if encErr := png.Encode(&pngBuf, firstFrame); encErr != nil {
				t.logger.Warn("gif first-frame png encode failed", "err", encErr)
			} else {
				staticData := pngBuf.Bytes()
				if t.cwebpBin != "" {
					if webpData, err := t.runTool(ctx, t.cwebpBin, []string{"-q", "80", "-metadata", "none"}, staticData, ".png"); err == nil && shouldAdoptWebP(len(webpData), len(raw)) {
						return TranscodeResult{Data: webpData, MimeType: "image/webp", Ext: "webp", Width: w, Height: h}, nil
					}
				}
				if shouldAdoptWebP(len(staticData), len(raw)) {
					return TranscodeResult{Data: staticData, MimeType: "image/png", Ext: "png", Width: w, Height: h}, nil
				}
			}
		}
	}

	if t.gif2webpBin == "" {
		return TranscodeResult{Data: raw, MimeType: "image/gif", Ext: "gif", Width: w, Height: h}, nil
	}
	webpData, err := t.runTool(ctx, t.gif2webpBin, []string{"-q", "75", "-m", "4"}, raw, ".gif")
	if err != nil {
		t.logger.Warn("gif2webp failed, keeping original gif", "err", err)
		return TranscodeResult{Data: raw, MimeType: "image/gif", Ext: "gif", Width: w, Height: h}, nil
	}
	if shouldAdoptWebP(len(webpData), len(raw)) {
		return TranscodeResult{Data: webpData, MimeType: "image/webp", Ext: "webp", Width: w, Height: h}, nil
	}
	return TranscodeResult{Data: raw, MimeType: "image/gif", Ext: "gif", Width: w, Height: h}, nil
}

func (t *Transcoder) processPNG(ctx context.Context, raw []byte, w, h int) (TranscodeResult, error) {
	if t.cwebpBin == "" {
		return TranscodeResult{Data: raw, MimeType: "image/png", Ext: "png", Width: w, Height: h}, nil
	}
	// Try lossless first to keep code screenshots and diagrams razor sharp.
	webpData, err := t.runTool(ctx, t.cwebpBin, []string{"-lossless", "-z", "6", "-metadata", "none"}, raw, ".png")
	if err != nil {
		t.logger.Warn("cwebp lossless failed, trying near_lossless", "err", err)
		webpData, err = t.runTool(ctx, t.cwebpBin, []string{"-near_lossless", "70", "-metadata", "none"}, raw, ".png")
	}
	if err != nil {
		t.logger.Warn("cwebp png failed, keeping original png", "err", err)
		return TranscodeResult{Data: raw, MimeType: "image/png", Ext: "png", Width: w, Height: h}, nil
	}
	if shouldAdoptWebP(len(webpData), len(raw)) {
		return TranscodeResult{Data: webpData, MimeType: "image/webp", Ext: "webp", Width: w, Height: h}, nil
	}
	return TranscodeResult{Data: raw, MimeType: "image/png", Ext: "png", Width: w, Height: h}, nil
}

func (t *Transcoder) processJPEG(ctx context.Context, raw []byte, w, h int) (TranscodeResult, error) {
	orientation := readJPEGEXIFOrientation(raw)
	baseline := raw
	outW, outH := w, h

	// Re-encode JPEG in pure Go when auto-orientation or downscaling (>2048 px) is required;
	// this also strips all EXIF metadata cleanly.
	needsTransform := orientation > 1 || w > maxPhotoLongEdge || h > maxPhotoLongEdge
	if needsTransform {
		img, err := jpeg.Decode(bytes.NewReader(raw))
		if err == nil {
			img = applyOrientation(img, orientation)
			img = resizeLongEdge(img, maxPhotoLongEdge)
			bounds := img.Bounds()
			outW, outH = bounds.Dx(), bounds.Dy()
			var buf bytes.Buffer
			if encErr := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); encErr == nil {
				baseline = buf.Bytes()
			}
		} else {
			t.logger.Warn("jpeg transform decode failed, using raw bytes", "err", err)
		}
	}

	if t.cwebpBin == "" {
		return TranscodeResult{Data: baseline, MimeType: "image/jpeg", Ext: "jpg", Width: outW, Height: outH}, nil
	}
	webpData, err := t.runTool(ctx, t.cwebpBin, []string{"-q", "80", "-metadata", "none"}, baseline, ".jpg")
	if err != nil {
		t.logger.Warn("cwebp jpeg failed, keeping baseline jpeg", "err", err)
		return TranscodeResult{Data: baseline, MimeType: "image/jpeg", Ext: "jpg", Width: outW, Height: outH}, nil
	}
	if shouldAdoptWebP(len(webpData), len(baseline)) {
		return TranscodeResult{Data: webpData, MimeType: "image/webp", Ext: "webp", Width: outW, Height: outH}, nil
	}
	return TranscodeResult{Data: baseline, MimeType: "image/jpeg", Ext: "jpg", Width: outW, Height: outH}, nil
}

func (t *Transcoder) runTool(ctx context.Context, bin string, flags []string, input []byte, inExt string) ([]byte, error) {
	runCtx, cancel := context.WithTimeout(ctx, transcodeTimeout)
	defer cancel()

	inFile, err := os.CreateTemp("", "yunge-in-*"+inExt)
	if err != nil {
		return nil, err
	}
	inPath := inFile.Name()
	defer func() { _ = os.Remove(inPath) }()
	if _, err := inFile.Write(input); err != nil {
		_ = inFile.Close()
		return nil, err
	}
	if err := inFile.Close(); err != nil {
		return nil, err
	}

	outFile, err := os.CreateTemp("", "yunge-out-*.webp")
	if err != nil {
		return nil, err
	}
	outPath := outFile.Name()
	_ = outFile.Close()
	defer func() { _ = os.Remove(outPath) }()

	args := append(append([]string{}, flags...), inPath, "-o", outPath)
	cmd := exec.CommandContext(runCtx, bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s failed: %w (%s)", bin, err, strings.TrimSpace(stderr.String()))
	}
	return os.ReadFile(outPath)
}

// shouldAdoptWebP enforces the anti-bloat guard: adopt WebP only if strictly smaller than 90% of baseline.
func shouldAdoptWebP(webpBytes, baselineBytes int) bool {
	if webpBytes <= 0 || baselineBytes <= 0 {
		return false
	}
	return int64(webpBytes)*10 < int64(baselineBytes)*9
}

func detectMediaType(raw []byte, hint string) string {
	mediaType := ""
	if hint != "" {
		if mt, _, err := mime.ParseMediaType(hint); err == nil {
			mediaType = strings.ToLower(mt)
		}
	}
	if mediaType == "image/svg+xml" || looksLikeSVG(raw) {
		return "image/svg+xml"
	}
	if mediaType == "image/avif" || looksLikeAVIF(raw) {
		return "image/avif"
	}
	sniff := http.DetectContentType(raw)
	if mediaType == "" || mediaType == "application/octet-stream" {
		return strings.ToLower(sniff)
	}
	return mediaType
}

func looksLikeSVG(raw []byte) bool {
	prefix := raw
	if len(prefix) > 512 {
		prefix = prefix[:512]
	}
	s := strings.ToLower(string(prefix))
	return strings.Contains(s, "<svg")
}

func looksLikeAVIF(raw []byte) bool {
	return len(raw) >= 12 && string(raw[4:8]) == "ftyp" && (string(raw[8:12]) == "avif" || string(raw[8:12]) == "avis")
}

func normExt(format, detected string) string {
	switch format {
	case "jpeg":
		return "jpg"
	case "png", "gif", "webp":
		return format
	}
	switch detected {
	case "image/jpeg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/gif":
		return "gif"
	case "image/webp":
		return "webp"
	case "image/avif":
		return "avif"
	case "image/svg+xml":
		return "svg"
	default:
		return "bin"
	}
}

func extToMIME(format, detected string) string {
	switch format {
	case "jpeg":
		return "image/jpeg"
	case "png":
		return "image/png"
	case "gif":
		return "image/gif"
	case "webp":
		return "image/webp"
	}
	if detected != "" {
		return detected
	}
	return "application/octet-stream"
}

// readJPEGEXIFOrientation parses APP1 Exif tag 0x0112 in pure Go without external deps.
func readJPEGEXIFOrientation(data []byte) int {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return 1
	}
	pos := 2
	for pos+4 <= len(data) {
		if data[pos] != 0xFF {
			return 1
		}
		marker := data[pos+1]
		if marker == 0xDA || marker == 0xD9 {
			return 1
		}
		segLen := int(binary.BigEndian.Uint16(data[pos+2 : pos+4]))
		if segLen < 2 || pos+2+segLen > len(data) {
			return 1
		}
		if marker == 0xE1 && segLen >= 14 {
			seg := data[pos+4 : pos+2+segLen]
			if bytes.HasPrefix(seg, []byte("Exif\x00\x00")) {
				return parseTIFFOrientation(seg[6:])
			}
		}
		pos += 2 + segLen
	}
	return 1
}

func parseTIFFOrientation(tiff []byte) int {
	if len(tiff) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(tiff[:2]) {
	case "II":
		bo = binary.LittleEndian
	case "MM":
		bo = binary.BigEndian
	default:
		return 1
	}
	if bo.Uint16(tiff[2:4]) != 0x002A {
		return 1
	}
	ifdOffset := int(bo.Uint32(tiff[4:8]))
	if ifdOffset < 8 || ifdOffset+2 > len(tiff) {
		return 1
	}
	entries := int(bo.Uint16(tiff[ifdOffset : ifdOffset+2]))
	for i := 0; i < entries; i++ {
		off := ifdOffset + 2 + i*12
		if off+12 > len(tiff) {
			break
		}
		if bo.Uint16(tiff[off:off+2]) == 0x0112 {
			return int(bo.Uint16(tiff[off+8 : off+10]))
		}
	}
	return 1
}

func applyOrientation(src image.Image, orientation int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	switch orientation {
	case 3:
		dst := image.NewRGBA(image.Rect(0, 0, w, h))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(w-1-x, h-1-y, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	case 6:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(h-1-y, x, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	case 8:
		dst := image.NewRGBA(image.Rect(0, 0, h, w))
		for y := 0; y < h; y++ {
			for x := 0; x < w; x++ {
				dst.Set(y, w-1-x, src.At(b.Min.X+x, b.Min.Y+y))
			}
		}
		return dst
	default:
		return src
	}
}

func resizeLongEdge(src image.Image, maxEdge int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxEdge && h <= maxEdge {
		return src
	}
	var newW, newH int
	if w >= h {
		newW = maxEdge
		newH = int(float64(h) * float64(maxEdge) / float64(w))
	} else {
		newH = maxEdge
		newW = int(float64(w) * float64(maxEdge) / float64(h))
	}
	if newW < 1 {
		newW = 1
	}
	if newH < 1 {
		newH = 1
	}
	dst := image.NewRGBA(image.Rect(0, 0, newW, newH))
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, b, xdraw.Over, nil)
	return dst
}
