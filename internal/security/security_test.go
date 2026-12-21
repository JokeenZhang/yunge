package security

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestIsBlockedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1",
		"10.0.0.5",
		"172.16.0.1",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1",
		"0.0.0.0",
		"::1",
		"fc00::1",
		"fe80::1",
		"::ffff:127.0.0.1",
		"::ffff:10.0.0.1",
	}
	for _, ip := range blocked {
		addr := netip.MustParseAddr(ip)
		if !IsBlockedIP(addr) {
			t.Errorf("expected IP %s to be blocked", ip)
		}
	}

	allowed := []string{
		"1.1.1.1",
		"8.8.8.8",
		"93.184.216.34",
		"2606:2800:220:1:248:1893:25c8:1946",
	}
	for _, ip := range allowed {
		addr := netip.MustParseAddr(ip)
		if IsBlockedIP(addr) {
			t.Errorf("expected IP %s to be allowed", ip)
		}
	}
}

func TestSafeHTTPClientBlocksLoopback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("secret metadata"))
	}))
	defer srv.Close()

	client := NewSafeHTTPClient(5 * time.Second)
	_, err := client.Get(srv.URL)
	if err == nil {
		t.Fatalf("expected SSRF dialer to block loopback test server")
	}
	if !errors.Is(err, ErrBlockedIP) {
		t.Fatalf("expected ErrBlockedIP, got %v", err)
	}
}

func TestRedirectLimit(t *testing.T) {
	client := NewSafeHTTPClient(5 * time.Second)
	via := make([]*http.Request, MaxRedirects)
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/final", nil)
	if err := client.CheckRedirect(req, via); !errors.Is(err, ErrTooManyRedirects) {
		t.Fatalf("expected ErrTooManyRedirects, got %v", err)
	}
}

func TestReadLimitedBodyStopsGzipBomb(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	chunk := bytes.Repeat([]byte("A"), 64*1024)
	for i := 0; i < 40; i++ {
		if _, err := gz.Write(chunk); err != nil {
			t.Fatalf("write gzip bomb: %v", err)
		}
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}

	resp := &http.Response{
		Header: http.Header{"Content-Encoding": []string{"gzip"}},
		Body:   io.NopCloser(&compressed),
	}
	_, err := ReadLimitedBody(resp, 512*1024)
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("expected ErrResponseTooLarge, got %v", err)
	}
}

func TestCheckImageDimensionsRejectsPixelBomb(t *testing.T) {
	// Minimal GIF89a header declaring 6000x6000 pixels (36M > 25M limit).
	gifHeader := []byte{
		'G', 'I', 'F', '8', '9', 'a',
		0x70, 0x17,
		0x70, 0x17,
		0x00, 0x00, 0x00,
	}
	_, _, _, err := CheckImageDimensions(gifHeader)
	if !errors.Is(err, ErrImageTooLarge) {
		t.Fatalf("expected ErrImageTooLarge for 6000x6000 GIF, got %v", err)
	}
}

func TestSanitizeHTML(t *testing.T) {
	dirty := `<div><h1>Title</h1><script>alert(1)</script><p onclick="evil()">Text <a href="javascript:alert(2)">bad</a> <a href="//evil.com/p">proto</a> <a href="https://example.com" target="_blank" rel="author">ok</a></p><details open><summary>More</summary><table><tr><td colspan="2">Cell</td></tr></table></details><img src="data:image/svg+xml;base64,abc"><img src="https://tracker.evil/pixel.png"><img src="../../../../_blobs/aa/bb/test.webp" alt="ok"></div>`
	clean, err := SanitizeHTML(dirty)
	if err != nil {
		t.Fatalf("sanitize html: %v", err)
	}
	forbidden := []string{"<script", "onclick=", "javascript:", "svg+xml", "//evil.com", "tracker.evil"}
	for _, s := range forbidden {
		if strings.Contains(strings.ToLower(clean), s) {
			t.Errorf("sanitized HTML still contains %q: %s", s, clean)
		}
	}
	required := []string{"<details", "<summary>", `colspan="2"`, `rel="noopener noreferrer"`, "../../../../_blobs/aa/bb/test.webp"}
	for _, s := range required {
		if !strings.Contains(clean, s) {
			t.Errorf("sanitized HTML missing %q: %s", s, clean)
		}
	}
	if strings.Count(clean, `rel=`) != 1 {
		t.Errorf("expected single deduplicated rel attr: %s", clean)
	}
}

func TestSanitizeSVG(t *testing.T) {
	dirty := `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100" onload="evil()" style="background:url(https://evil.com/x)"><defs><linearGradient id="g"><stop offset="0%" stop-color="#fff"/></linearGradient><clipPath id="c"><rect width="10" height="10"/></clipPath></defs><script>alert(1)</script><foreignObject><div>xss</div></foreignObject><image href="https://evil.com/track.png"/><path d="M0 0 L10 10" fill="url(#g)" clip-path="url(#c)" onclick="boom()"/></svg>`
	cleanBytes, err := SanitizeSVG([]byte(dirty))
	if err != nil {
		t.Fatalf("sanitize svg: %v", err)
	}
	clean := string(cleanBytes)
	for _, bad := range []string{"<script", "foreignobject", "<image", "onload=", "onclick=", "style=", "evil.com"} {
		if strings.Contains(strings.ToLower(clean), bad) {
			t.Errorf("sanitized SVG still contains %q: %s", bad, clean)
		}
	}
	for _, keep := range []string{`viewBox="0 0 100 100"`, "<linearGradient", "<clipPath", "<path", `fill="url(#g)"`} {
		if !strings.Contains(clean, keep) {
			t.Errorf("sanitized SVG lost camelCase/safe element %q: %s", keep, clean)
		}
	}
}
