package media

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 7) % 256), G: uint8((y * 13) % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 3) % 256), G: uint8((y * 5) % 256), B: uint8((x + y) % 256), A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func TestCASShortCircuitAndPassthrough(t *testing.T) {
	dir := t.TempDir()
	db, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := NewStore(filepath.Join(dir, "vault"), db, NewTranscoder("nonexistent-cwebp", "nonexistent-gif2webp", nil), nil)
	ctx := context.Background()

	// Small PNG (< 15 KB) passes through and deduplicates via raw_sha256.
	smallPNG := makeTestPNG(t, 40, 40)
	b1, hit1, err := store.Ingest(ctx, smallPNG, "image/png", "https://example.com/a.png")
	if err != nil {
		t.Fatalf("ingest 1: %v", err)
	}
	if hit1 || b1.Ext != "png" {
		t.Fatalf("unexpected first ingest: hit=%v ext=%s", hit1, b1.Ext)
	}
	b2, hit2, err := store.Ingest(ctx, smallPNG, "image/png", "https://example.com/b.png")
	if err != nil {
		t.Fatalf("ingest 2: %v", err)
	}
	if !hit2 || b2.SHA256 != b1.SHA256 {
		t.Fatalf("expected raw_sha256 short-circuit, got hit=%v sha=%s", hit2, b2.SHA256)
	}
	rel := ArticleRelPath(b1.SHA256, b1.Ext)
	if !strings.HasPrefix(rel, "../../../../_blobs/") {
		t.Fatalf("unexpected rel path: %s", rel)
	}
}

func TestSVGSanitizationInCAS(t *testing.T) {
	dir := t.TempDir()
	db, err := meta.Open(filepath.Join(dir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = db.Close() }()

	store := NewStore(filepath.Join(dir, "vault"), db, NewTranscoder("missing", "missing", nil), nil)
	dirtySVG := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script><rect width="10" height="10"/></svg>`)
	b, _, err := store.Ingest(context.Background(), dirtySVG, "image/svg+xml", "https://example.com/d.svg")
	if err != nil {
		t.Fatalf("ingest svg: %v", err)
	}
	saved, err := os.ReadFile(store.BlobAbsPath(b.SHA256, b.Ext))
	if err != nil {
		t.Fatalf("read saved svg: %v", err)
	}
	if strings.Contains(string(saved), "<script") {
		t.Fatalf("svg script tag not stripped: %s", string(saved))
	}
}

func TestJPEGResizeAndAntiBloatGuard(t *testing.T) {
	// Write a tiny stub cwebp that emits a tiny file (adopted) and a huge file (rejected).
	tmp := t.TempDir()
	smallStub := filepath.Join(tmp, "cwebp-small.sh")
	if err := os.WriteFile(smallStub, []byte("#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\nprintf 'WEBP' > \"$out\"\n"), 0o755); err != nil {
		t.Fatalf("write small stub: %v", err)
	}
	bigStub := filepath.Join(tmp, "cwebp-big.sh")
	if err := os.WriteFile(bigStub, []byte("#!/bin/sh\nout=\"\"\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = \"-o\" ]; then out=\"$2\"; shift 2; else shift; fi\ndone\ndd if=/dev/zero of=\"$out\" bs=1024 count=600 2>/dev/null\n"), 0o755); err != nil {
		t.Fatalf("write big stub: %v", err)
	}

	largeJPEG := makeTestJPEG(t, 2400, 1200)

	// Without cwebp: downscaled to long edge 2048.
	fallbackRes, err := NewTranscoder("missing", "missing", nil).Process(context.Background(), largeJPEG, "image/jpeg")
	if err != nil {
		t.Fatalf("fallback jpeg: %v", err)
	}
	if fallbackRes.Ext != "jpg" || fallbackRes.Width != 2048 || fallbackRes.Height != 1024 {
		t.Fatalf("expected resized 2048x1024 jpg, got %dx%d %s", fallbackRes.Width, fallbackRes.Height, fallbackRes.Ext)
	}

	// With small stub: adopted as webp.
	smallRes, err := NewTranscoder(smallStub, "missing", nil).Process(context.Background(), largeJPEG, "image/jpeg")
	if err != nil {
		t.Fatalf("small stub jpeg: %v", err)
	}
	if smallRes.Ext != "webp" {
		t.Fatalf("expected webp adoption, got %s", smallRes.Ext)
	}

	// With bloated stub: rejected by 90% anti-bloat guard.
	bigRes, err := NewTranscoder(bigStub, "missing", nil).Process(context.Background(), largeJPEG, "image/jpeg")
	if err != nil {
		t.Fatalf("big stub jpeg: %v", err)
	}
	if bigRes.Ext != "jpg" {
		t.Fatalf("expected anti-bloat fallback to jpg, got %s", bigRes.Ext)
	}
}
