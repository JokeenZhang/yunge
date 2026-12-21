package capture

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	maxRendererResponseBytes int64 = 64 << 20
	defaultRenderTimeoutMS         = 35000
	defaultMaxAssetBytes           = 15728640
	defaultMaxTotalBytes           = 52428800
)

// PreloadedAsset holds binary media fetched externally (L2 Playwright interception or L3 extension).
type PreloadedAsset struct {
	Data     []byte
	MimeType string
}

// RenderRequest is sent from Core to the isolated yunge-renderer service.
type RenderRequest struct {
	URL            string `json:"url"`
	TimeoutMS      int    `json:"timeout_ms"`
	ScrollToBottom bool   `json:"scroll_to_bottom"`
	MaxAssetBytes  int    `json:"max_asset_bytes"`
	MaxTotalBytes  int    `json:"max_total_bytes"`
}

// InterceptedAsset mirrors an image captured directly from Chromium's network responses.
type InterceptedAsset struct {
	URL        string `json:"url"`
	MimeType   string `json:"mime_type"`
	DataBase64 string `json:"data_base64"`
}

// RenderResponse is returned by yunge-renderer POST /render.
type RenderResponse struct {
	HTML              string             `json:"html"`
	FinalURL          string             `json:"final_url"`
	HTTPStatus        int                `json:"http_status"`
	InterceptedAssets []InterceptedAsset `json:"intercepted_assets"`
	Error             string             `json:"error,omitempty"`
}

// RendererClient calls the isolated Playwright container over the internal Docker network.
type RendererClient struct {
	baseURL string
	client  *http.Client
}

// NewRendererClient constructs a client pointing to YUNGE_RENDERER_URL.
func NewRendererClient(baseURL string) *RendererClient {
	return &RendererClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		client: &http.Client{
			Timeout: 60 * time.Second,
		},
	}
}

// Enabled reports whether an internal renderer URL is configured.
func (c *RendererClient) Enabled() bool {
	return c != nil && c.baseURL != ""
}

// Render requests full browser rendering and intercepted image streams for targetURL.
func (c *RendererClient) Render(ctx context.Context, targetURL string) (RenderResponse, map[string]PreloadedAsset, error) {
	if !c.Enabled() {
		return RenderResponse{}, nil, fmt.Errorf("renderer URL is not configured")
	}
	payload := RenderRequest{
		URL:            targetURL,
		TimeoutMS:      defaultRenderTimeoutMS,
		ScrollToBottom: true,
		MaxAssetBytes:  defaultMaxAssetBytes,
		MaxTotalBytes:  defaultMaxTotalBytes,
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return RenderResponse{}, nil, fmt.Errorf("marshal render request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/render", bytes.NewReader(body))
	if err != nil {
		return RenderResponse{}, nil, fmt.Errorf("build render request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.client.Do(req)
	if err != nil {
		return RenderResponse{}, nil, fmt.Errorf("call renderer: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, maxRendererResponseBytes+1))
	if err != nil {
		return RenderResponse{}, nil, fmt.Errorf("read renderer response: %w", err)
	}
	if int64(len(rawResp)) > maxRendererResponseBytes {
		return RenderResponse{}, nil, fmt.Errorf("renderer response exceeded %d bytes", maxRendererResponseBytes)
	}

	var out RenderResponse
	if err := json.Unmarshal(rawResp, &out); err != nil {
		return RenderResponse{}, nil, fmt.Errorf("decode renderer response (HTTP %d): %w", resp.StatusCode, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || out.Error != "" {
		msg := out.Error
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return out, nil, fmt.Errorf("renderer error: %s", msg)
	}

	assets := make(map[string]PreloadedAsset, len(out.InterceptedAssets))
	for _, a := range out.InterceptedAssets {
		if a.URL == "" || a.DataBase64 == "" {
			continue
		}
		decoded, decErr := base64.StdEncoding.DecodeString(a.DataBase64)
		if decErr != nil {
			continue
		}
		assets[a.URL] = PreloadedAsset{
			Data:     decoded,
			MimeType: a.MimeType,
		}
	}
	return out, assets, nil
}
