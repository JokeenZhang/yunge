package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/security"
)

const (
	// SettingSiYuanConfig stores per-tenant SiYuan API integration config inside app_settings.
	SettingSiYuanConfig = "siyuan_config_json"
	// MaxSiYuanResponseBytes caps SiYuan HTTP API responses to 2 MB.
	MaxSiYuanResponseBytes int64 = 2 << 20
	// siyuanSyncStartMarker and siyuanSyncEndMarker delimit idempotent synced note sections.
	siyuanSyncStartMarker = "<!-- yunge-siyuan-sync:start -->"
	siyuanSyncEndMarker   = "<!-- yunge-siyuan-sync:end -->"
)

var (
	siyuanConfigMu         sync.Mutex
	siyuanIALTrailingRE    = regexp.MustCompile(`(?m)\n?\{:\s+[^}\n]+\}\s*$`)
	siyuanAlwaysBlockedNet = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("255.255.255.255/32"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("ff00::/8"),
		netip.MustParsePrefix("64:ff9b::/96"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
)

// SiYuanConfig holds per-tenant SiYuan Note connection settings stored in app_settings.
type SiYuanConfig struct {
	Endpoint        string `json:"endpoint"`
	APIToken        string `json:"api_token,omitempty"`
	AllowPrivateLAN bool   `json:"allow_private_lan"`
	LastSyncAt      string `json:"last_sync_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// SiYuanConfigUpdate describes a user-submitted update to SiYuan integration settings.
type SiYuanConfigUpdate struct {
	Endpoint        string
	APIToken        string
	ClearToken      bool
	AllowPrivateLAN bool
}

// PublicSiYuanConfig exposes non-secret SiYuan config fields for API/UI serialization.
type PublicSiYuanConfig struct {
	Endpoint        string `json:"endpoint"`
	HasToken        bool   `json:"has_token"`
	AllowPrivateLAN bool   `json:"allow_private_lan"`
	LastSyncAt      string `json:"last_sync_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// Redacted returns a copy of SiYuanConfig without exposing APIToken.
func (c SiYuanConfig) Redacted() PublicSiYuanConfig {
	return PublicSiYuanConfig{
		Endpoint:        c.Endpoint,
		HasToken:        c.APIToken != "",
		AllowPrivateLAN: c.AllowPrivateLAN,
		LastSyncAt:      c.LastSyncAt,
		LastError:       c.LastError,
	}
}

// ValidateSiYuanEndpoint verifies that endpoint uses http/https with a non-empty host.
func ValidateSiYuanEndpoint(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	u, err := url.Parse(trimmed)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("invalid siyuan endpoint: expected http(s)://host[:port]")
	}
	if u.User != nil {
		return fmt.Errorf("invalid siyuan endpoint: credentials in URL are not allowed")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("invalid siyuan endpoint: query parameters and fragments are not allowed")
	}
	return nil
}

func sameOriginURL(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// LoadSiYuanConfig reads the tenant SiYuan integration settings from meta.sqlite app_settings.
func LoadSiYuanConfig(ctx context.Context, metaDB *meta.DB) (SiYuanConfig, error) {
	raw, ok, err := metaDB.GetSetting(ctx, SettingSiYuanConfig)
	if err != nil {
		return SiYuanConfig{}, fmt.Errorf("read siyuan config: %w", err)
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return SiYuanConfig{}, nil
	}
	var cfg SiYuanConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return SiYuanConfig{}, fmt.Errorf("decode siyuan config: %w", err)
	}
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	return cfg, nil
}

// SaveSiYuanConfigUpdate atomically merges upd into the persisted config.
// Existing API tokens are preserved only when the endpoint origin (scheme + host:port) is unchanged.
func SaveSiYuanConfigUpdate(ctx context.Context, metaDB *meta.DB, upd SiYuanConfigUpdate) (SiYuanConfig, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(upd.Endpoint), "/")
	if err := ValidateSiYuanEndpoint(endpoint); err != nil {
		return SiYuanConfig{}, err
	}
	siyuanConfigMu.Lock()
	defer siyuanConfigMu.Unlock()

	cur, err := LoadSiYuanConfig(ctx, metaDB)
	if err != nil {
		return SiYuanConfig{}, err
	}
	next := SiYuanConfig{
		Endpoint:        endpoint,
		AllowPrivateLAN: upd.AllowPrivateLAN,
		LastSyncAt:      cur.LastSyncAt,
		LastError:       cur.LastError,
	}
	switch {
	case upd.ClearToken:
		next.APIToken = ""
	case upd.APIToken != "":
		next.APIToken = strings.TrimSpace(upd.APIToken)
	case endpoint != "" && sameOriginURL(cur.Endpoint, endpoint):
		next.APIToken = cur.APIToken
	default:
		next.APIToken = ""
	}
	encoded, err := json.Marshal(next)
	if err != nil {
		return SiYuanConfig{}, fmt.Errorf("encode siyuan config: %w", err)
	}
	if err := metaDB.SetSetting(ctx, SettingSiYuanConfig, string(encoded)); err != nil {
		return SiYuanConfig{}, fmt.Errorf("save siyuan config: %w", err)
	}
	return next, nil
}

// RecordSiYuanStatus updates only sync timestamp/last_error on the freshest persisted config.
func RecordSiYuanStatus(ctx context.Context, metaDB *meta.DB, lastSyncAt, lastError string, clearError bool) error {
	siyuanConfigMu.Lock()
	defer siyuanConfigMu.Unlock()

	cur, err := LoadSiYuanConfig(ctx, metaDB)
	if err != nil {
		return err
	}
	if lastSyncAt != "" {
		cur.LastSyncAt = lastSyncAt
	}
	if clearError {
		cur.LastError = ""
	} else if lastError != "" {
		cur.LastError = lastError
	}
	encoded, err := json.Marshal(cur)
	if err != nil {
		return err
	}
	return metaDB.SetSetting(ctx, SettingSiYuanConfig, string(encoded))
}

// NewSiYuanHTTPClient creates an SSRF-hardened HTTP client for calling a SiYuan kernel API.
// Redirects are refused so Authorization tokens never leak to a secondary host.
func NewSiYuanHTTPClient(allowPrivateLAN bool) *http.Client {
	if !allowPrivateLAN {
		c := security.NewSafeHTTPClient(15 * time.Second)
		c.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		}
		return c
	}
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("invalid target address %q: %w", address, err)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("invalid target ip %q", host)
			}
			addr = addr.Unmap().WithZone("")
			if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
				return fmt.Errorf("blocked non-routable or metadata address %s", addr)
			}
			for _, prefix := range siyuanAlwaysBlockedNet {
				if prefix.Contains(addr) {
					return fmt.Errorf("blocked non-routable or metadata address %s", addr)
				}
			}
			return nil
		},
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         dialer.DialContext,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        10,
			IdleConnTimeout:     30 * time.Second,
			TLSHandshakeTimeout: 10 * time.Second,
		},
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func doSiYuanPost(ctx context.Context, client *http.Client, cfg SiYuanConfig, apiPath string, payload any) ([]byte, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	if endpoint == "" {
		return nil, errors.New("siyuan endpoint is not configured")
	}
	if err := ValidateSiYuanEndpoint(endpoint); err != nil {
		return nil, err
	}
	if client == nil {
		client = NewSiYuanHTTPClient(cfg.AllowPrivateLAN)
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+apiPath, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok := strings.TrimSpace(cfg.APIToken); tok != "" {
		req.Header.Set("Authorization", "Token "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("siyuan returned redirect HTTP %d (refused for token safety)", resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("siyuan returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxSiYuanResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > MaxSiYuanResponseBytes {
		return nil, fmt.Errorf("siyuan response exceeds %d bytes", MaxSiYuanResponseBytes)
	}
	return raw, nil
}

// TestSiYuanConnection verifies reachability and token validity via POST /api/system/version.
func TestSiYuanConnection(ctx context.Context, cfg SiYuanConfig, client *http.Client) (string, error) {
	raw, err := doSiYuanPost(ctx, client, cfg, "/api/system/version", map[string]any{})
	if err != nil {
		return "", err
	}
	var res struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data string `json:"data"`
	}
	if err := json.Unmarshal(raw, &res); err != nil {
		return "", fmt.Errorf("decode siyuan version response: %w", err)
	}
	if res.Code != 0 {
		if res.Msg != "" {
			return "", fmt.Errorf("siyuan error (%d): %s", res.Code, res.Msg)
		}
		return "", fmt.Errorf("siyuan error (%d)", res.Code)
	}
	return strings.TrimSpace(res.Data), nil
}

// FetchSiYuanBlockMarkdown fetches a SiYuan document or block as clean Markdown.
// It tries /api/export/exportMdContent first and falls back to /api/block/getBlockKramdown.
func FetchSiYuanBlockMarkdown(ctx context.Context, cfg SiYuanConfig, blockID string, client *http.Client) (content string, sourceKind string, err error) {
	bid := strings.TrimSpace(blockID)
	if !meta.IsValidSiYuanBlockID(bid) || bid == "" {
		return "", "", fmt.Errorf("invalid siyuan_block_id %q", blockID)
	}
	raw, exportErr := doSiYuanPost(ctx, client, cfg, "/api/export/exportMdContent", map[string]any{
		"id": bid,
	})
	if exportErr == nil {
		var res struct {
			Code int    `json:"code"`
			Msg  string `json:"msg"`
			Data struct {
				Content string `json:"content"`
			} `json:"data"`
		}
		if err := json.Unmarshal(raw, &res); err != nil {
			exportErr = fmt.Errorf("decode exportMdContent: %w", err)
		} else if res.Code != 0 {
			exportErr = fmt.Errorf("exportMdContent code %d: %s", res.Code, res.Msg)
		} else if strings.TrimSpace(res.Data.Content) != "" {
			return strings.TrimSpace(res.Data.Content), "export_md", nil
		}
	}

	kRaw, kErr := doSiYuanPost(ctx, client, cfg, "/api/block/getBlockKramdown", map[string]any{
		"id": bid,
	})
	if kErr != nil {
		if exportErr != nil {
			return "", "", fmt.Errorf("exportMdContent failed (%v); getBlockKramdown fallback failed: %w", exportErr, kErr)
		}
		return "", "", kErr
	}
	var kRes struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Kramdown string `json:"kramdown"`
		} `json:"data"`
	}
	if err := json.Unmarshal(kRaw, &kRes); err != nil {
		return "", "", fmt.Errorf("decode siyuan kramdown response: %w", err)
	}
	if kRes.Code != 0 {
		if kRes.Msg != "" {
			return "", "", fmt.Errorf("siyuan kramdown error (%d): %s", kRes.Code, kRes.Msg)
		}
		return "", "", fmt.Errorf("siyuan kramdown error (%d)", kRes.Code)
	}
	cleaned := stripSiYuanIAL(kRes.Data.Kramdown)
	if cleaned == "" {
		return "", "", errors.New("siyuan block returned empty content")
	}
	return cleaned, "kramdown", nil
}

func stripSiYuanIAL(kramdown string) string {
	s := strings.TrimSpace(kramdown)
	for {
		next := strings.TrimSpace(siyuanIALTrailingRE.ReplaceAllString(s, ""))
		if next == s {
			return next
		}
		s = next
	}
}

// MergeSyncedNote applies incoming synced note content according to mode ("merge" or "replace").
// Merge mode wraps the synced block with HTML comment markers so repeat syncs update in place.
func MergeSyncedNote(existing, incoming, mode, blockID string) string {
	body := strings.TrimSpace(incoming)
	if strings.EqualFold(strings.TrimSpace(mode), "replace") {
		return body
	}
	var wrapped strings.Builder
	wrapped.WriteString(siyuanSyncStartMarker)
	wrapped.WriteString("\n")
	if bid := strings.TrimSpace(blockID); bid != "" {
		wrapped.WriteString("> 同步自思源块 `")
		wrapped.WriteString(bid)
		wrapped.WriteString("`\n\n")
	}
	wrapped.WriteString(body)
	wrapped.WriteString("\n")
	wrapped.WriteString(siyuanSyncEndMarker)
	section := wrapped.String()

	trimmedExisting := strings.TrimSpace(existing)
	if trimmedExisting == "" {
		return section
	}
	startIdx := strings.Index(trimmedExisting, siyuanSyncStartMarker)
	endIdx := strings.Index(trimmedExisting, siyuanSyncEndMarker)
	if startIdx >= 0 && endIdx > startIdx {
		afterEnd := endIdx + len(siyuanSyncEndMarker)
		return strings.TrimSpace(trimmedExisting[:startIdx] + section + trimmedExisting[afterEnd:])
	}
	return trimmedExisting + "\n\n" + section
}
