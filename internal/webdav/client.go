package webdav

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
	"path"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
	"github.com/yunge-org/yunge/internal/security"
)

const (
	// SettingWebDAVConfig stores per-tenant WebDAV connection config inside app_settings.
	SettingWebDAVConfig = "webdav_config_json"
	// MaxBackupBytes caps remote and uploaded JSON backup payloads to 5 MB.
	MaxBackupBytes int64 = 5 << 20
	// DefaultRemoteDir is the default WebDAV subdirectory used for backups.
	DefaultRemoteDir = "/yunge"
)

// ErrRemoteNotFound is returned when the requested backup file does not exist on the WebDAV server.
var ErrRemoteNotFound = errors.New("webdav remote file not found")

// ErrInsecureRedirect is returned when a WebDAV server redirects from HTTPS to plaintext HTTP.
var ErrInsecureRedirect = errors.New("refusing insecure https to http redirect")

// configMu serializes read-modify-write updates to webdav_config_json within the process
// so background status recording cannot clobber concurrent endpoint or password updates.
var configMu sync.Mutex

// alwaysBlockedLANPrefixes remain blocked even when AllowPrivateLAN is enabled,
// preventing cloud metadata (including 100.100.100.200) and non-routable targets.
var alwaysBlockedLANPrefixes = []netip.Prefix{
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
}

// Config holds WebDAV connection settings persisted inside a tenant's app_settings.
type Config struct {
	Endpoint        string `json:"endpoint"`
	Username        string `json:"username"`
	Password        string `json:"password,omitempty"`
	RemoteDir       string `json:"remote_dir"`
	AllowPrivateLAN bool   `json:"allow_private_lan"`
	LastExportAt    string `json:"last_export_at,omitempty"`
	LastImportAt    string `json:"last_import_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// ConfigUpdate describes a user-submitted WebDAV config change.
type ConfigUpdate struct {
	Endpoint        string
	Username        string
	Password        string
	ClearPassword   bool
	RemoteDir       string
	AllowPrivateLAN bool
}

// PublicConfig exposes non-secret WebDAV configuration fields for API and UI responses.
type PublicConfig struct {
	Endpoint        string `json:"endpoint"`
	Username        string `json:"username"`
	HasPassword     bool   `json:"has_password"`
	RemoteDir       string `json:"remote_dir"`
	AllowPrivateLAN bool   `json:"allow_private_lan"`
	LastExportAt    string `json:"last_export_at,omitempty"`
	LastImportAt    string `json:"last_import_at,omitempty"`
	LastError       string `json:"last_error,omitempty"`
}

// Redacted returns a copy of Config safe for API/UI serialization without the password.
func (c Config) Redacted() PublicConfig {
	return PublicConfig{
		Endpoint:        c.Endpoint,
		Username:        c.Username,
		HasPassword:     c.Password != "",
		RemoteDir:       normalizeRemoteDir(c.RemoteDir),
		AllowPrivateLAN: c.AllowPrivateLAN,
		LastExportAt:    c.LastExportAt,
		LastImportAt:    c.LastImportAt,
		LastError:       c.LastError,
	}
}

// LoadConfig reads the tenant WebDAV configuration from meta.sqlite app_settings.
func LoadConfig(ctx context.Context, metaDB *meta.DB) (Config, error) {
	raw, ok, err := metaDB.GetSetting(ctx, SettingWebDAVConfig)
	if err != nil {
		return Config{}, fmt.Errorf("read webdav config: %w", err)
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return Config{RemoteDir: DefaultRemoteDir}, nil
	}
	var cfg Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return Config{}, fmt.Errorf("decode webdav config: %w", err)
	}
	cfg.RemoteDir = normalizeRemoteDir(cfg.RemoteDir)
	return cfg, nil
}

// sameOrigin reports whether two URLs share the same scheme and host (including port).
func sameOrigin(a, b string) bool {
	ua, errA := url.Parse(strings.TrimSpace(a))
	ub, errB := url.Parse(strings.TrimSpace(b))
	if errA != nil || errB != nil {
		return false
	}
	return strings.EqualFold(ua.Scheme, ub.Scheme) && strings.EqualFold(ua.Host, ub.Host)
}

// SaveConfigUpdate merges upd into the latest persisted config without risking credential
// rebinding when endpoint origin (scheme or host) changes.
func SaveConfigUpdate(ctx context.Context, metaDB *meta.DB, upd ConfigUpdate) (Config, error) {
	endpoint := strings.TrimRight(strings.TrimSpace(upd.Endpoint), "/")
	if endpoint != "" {
		if err := ValidateEndpoint(endpoint); err != nil {
			return Config{}, err
		}
	}
	configMu.Lock()
	defer configMu.Unlock()

	cur, err := LoadConfig(ctx, metaDB)
	if err != nil {
		return Config{}, err
	}
	next := Config{
		Endpoint:        endpoint,
		Username:        strings.TrimSpace(upd.Username),
		RemoteDir:       normalizeRemoteDir(upd.RemoteDir),
		AllowPrivateLAN: upd.AllowPrivateLAN,
		LastExportAt:    cur.LastExportAt,
		LastImportAt:    cur.LastImportAt,
		LastError:       cur.LastError,
	}
	switch {
	case upd.ClearPassword:
		next.Password = ""
	case upd.Password != "":
		next.Password = upd.Password
	case sameOrigin(cur.Endpoint, endpoint):
		// Preserve existing password only when endpoint origin is unchanged.
		next.Password = cur.Password
	default:
		// Clear saved password on endpoint origin change so secrets are never sent to a new host.
		next.Password = ""
	}
	return saveConfigLocked(ctx, metaDB, next)
}

// RecordStatus atomically updates only status timestamps/last_error on the freshest persisted config
// so long-running WebDAV I/O never clobbers concurrent endpoint or password updates.
func RecordStatus(ctx context.Context, metaDB *meta.DB, lastExportAt, lastImportAt string, lastError string, clearError bool) error {
	configMu.Lock()
	defer configMu.Unlock()

	cur, err := LoadConfig(ctx, metaDB)
	if err != nil {
		return err
	}
	if lastExportAt != "" {
		cur.LastExportAt = lastExportAt
	}
	if lastImportAt != "" {
		cur.LastImportAt = lastImportAt
	}
	if clearError {
		cur.LastError = ""
	} else if lastError != "" {
		cur.LastError = lastError
	}
	_, err = saveConfigLocked(ctx, metaDB, cur)
	return err
}

// SaveConfig validates and persists WebDAV configuration inside app_settings.
func SaveConfig(ctx context.Context, metaDB *meta.DB, cfg Config) (Config, error) {
	configMu.Lock()
	defer configMu.Unlock()
	return saveConfigLocked(ctx, metaDB, cfg)
}

func saveConfigLocked(ctx context.Context, metaDB *meta.DB, cfg Config) (Config, error) {
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.RemoteDir = normalizeRemoteDir(cfg.RemoteDir)
	if cfg.Endpoint != "" {
		if err := ValidateEndpoint(cfg.Endpoint); err != nil {
			return Config{}, err
		}
	}
	raw, err := json.Marshal(cfg)
	if err != nil {
		return Config{}, fmt.Errorf("encode webdav config: %w", err)
	}
	if err := metaDB.SetSetting(ctx, SettingWebDAVConfig, string(raw)); err != nil {
		return Config{}, fmt.Errorf("save webdav config: %w", err)
	}
	return cfg, nil
}

// ValidateEndpoint validates that endpoint is an http/https URL without embedded userinfo.
func ValidateEndpoint(endpoint string) error {
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil {
		return fmt.Errorf("invalid webdav endpoint: %w", err)
	}
	if err := security.ValidateURLScheme(u.Scheme); err != nil {
		return err
	}
	if u.Host == "" {
		return fmt.Errorf("webdav endpoint host is required")
	}
	if u.User != nil {
		return fmt.Errorf("do not embed credentials in webdav endpoint URL; use username/password fields")
	}
	return nil
}

func normalizeRemoteDir(dir string) string {
	dir = strings.TrimSpace(strings.ReplaceAll(dir, "\\", "/"))
	if dir == "" || dir == "/" {
		return DefaultRemoteDir
	}
	if !strings.HasPrefix(dir, "/") {
		dir = "/" + dir
	}
	cleaned := path.Clean(dir)
	if cleaned == "." || cleaned == "/" {
		return DefaultRemoteDir
	}
	return strings.TrimRight(cleaned, "/")
}

// isAlwaysBlockedMetadataIP blocks cloud metadata (including 100.64.0.0/10 / 100.100.100.200),
// link-local, non-routable 0.0.0.0/8, multicast, broadcast, and unspecified ranges even when
// AllowPrivateLAN is enabled for self-hosted NAS WebDAV endpoints.
func isAlwaysBlockedMetadataIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	unmapped := addr.Unmap()
	if unmapped.IsLinkLocalUnicast() ||
		unmapped.IsLinkLocalMulticast() ||
		unmapped.IsMulticast() ||
		unmapped.IsUnspecified() {
		return true
	}
	for _, p := range alwaysBlockedLANPrefixes {
		if p.Contains(unmapped) {
			return true
		}
	}
	return false
}

// NewHTTPClient creates an HTTP client suitable for WebDAV requests.
// When allowPrivateLAN is false, full socket-level SSRF blocking is enforced.
// When allowPrivateLAN is true, RFC1918/ULA/loopback NAS targets are permitted while
// metadata/link-local/0.0.0.0/8/multicast/unspecified addresses remain blocked.
func NewHTTPClient(allowPrivateLAN bool, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if !allowPrivateLAN {
		base := security.NewSafeHTTPClient(timeout)
		prevCheck := base.CheckRedirect
		base.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if prevCheck != nil {
				if err := prevCheck(req, via); err != nil {
					return err
				}
			}
			return guardRedirectAuth(req, via)
		}
		return base
	}
	dialer := &net.Dialer{
		Timeout:   15 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("%w: invalid address", security.ErrBlockedIP)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%w: unparseable IP", security.ErrBlockedIP)
			}
			if isAlwaysBlockedMetadataIP(addr) {
				return fmt.Errorf("%w: %s", security.ErrBlockedIP, addr.String())
			}
			return nil
		},
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          8,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= security.MaxRedirects {
				return fmt.Errorf("%w: exceeded %d hops", security.ErrTooManyRedirects, security.MaxRedirects)
			}
			if err := security.ValidateURLScheme(req.URL.Scheme); err != nil {
				return err
			}
			if addr, err := netip.ParseAddr(req.URL.Hostname()); err == nil && isAlwaysBlockedMetadataIP(addr) {
				return fmt.Errorf("%w: redirect to %s", security.ErrBlockedIP, addr.String())
			}
			return guardRedirectAuth(req, via)
		},
	}
}

func guardRedirectAuth(req *http.Request, via []*http.Request) error {
	if len(via) == 0 {
		return nil
	}
	prev := via[len(via)-1].URL
	root := via[0].URL
	if strings.EqualFold(prev.Scheme, "https") && strings.EqualFold(req.URL.Scheme, "http") {
		return ErrInsecureRedirect
	}
	if !strings.EqualFold(req.URL.Host, root.Host) || !strings.EqualFold(req.URL.Scheme, root.Scheme) {
		req.Header.Del("Authorization")
	}
	return nil
}

// Client speaks minimal WebDAV (OPTIONS/PROPFIND, MKCOL, PUT, GET) over HTTP(S).
type Client struct {
	cfg        Config
	httpClient *http.Client
}

// NewClient constructs a WebDAV client from cfg. An optional custom httpClient may be supplied for tests.
func NewClient(cfg Config, httpClient *http.Client) (*Client, error) {
	cfg.Endpoint = strings.TrimRight(strings.TrimSpace(cfg.Endpoint), "/")
	cfg.RemoteDir = normalizeRemoteDir(cfg.RemoteDir)
	if cfg.Endpoint == "" {
		return nil, fmt.Errorf("webdav endpoint is required")
	}
	if err := ValidateEndpoint(cfg.Endpoint); err != nil {
		return nil, err
	}
	if httpClient == nil {
		httpClient = NewHTTPClient(cfg.AllowPrivateLAN, 30*time.Second)
	}
	return &Client{cfg: cfg, httpClient: httpClient}, nil
}

func (c *Client) targetURL(remotePath string) (string, error) {
	base, err := url.Parse(c.cfg.Endpoint)
	if err != nil {
		return "", fmt.Errorf("parse webdav endpoint: %w", err)
	}
	rel := path.Clean("/" + strings.TrimPrefix(strings.ReplaceAll(remotePath, "\\", "/"), "/"))
	segs := strings.Split(strings.TrimPrefix(rel, "/"), "/")
	encoded := make([]string, 0, len(segs))
	for _, s := range segs {
		if s == "" {
			continue
		}
		encoded = append(encoded, url.PathEscape(s))
	}
	basePath := strings.TrimRight(base.Path, "/")
	joined := basePath
	if len(encoded) > 0 {
		joined += "/" + strings.Join(encoded, "/")
	}
	if joined == "" {
		joined = "/"
	}
	base.Path = joined
	base.RawPath = ""
	base.User = nil
	base.RawQuery = ""
	base.Fragment = ""
	return base.String(), nil
}

func (c *Client) newRequest(ctx context.Context, method, fullURL string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "Yunge-WebDAV/1.0")
	if c.cfg.Username != "" || c.cfg.Password != "" {
		req.SetBasicAuth(c.cfg.Username, c.cfg.Password)
	}
	return req, nil
}

func (c *Client) sanitizeErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if c.cfg.Password != "" {
		msg = strings.ReplaceAll(msg, c.cfg.Password, "[REDACTED]")
		msg = strings.ReplaceAll(msg, url.QueryEscape(c.cfg.Password), "[REDACTED]")
		msg = strings.ReplaceAll(msg, url.PathEscape(c.cfg.Password), "[REDACTED]")
	}
	if c.cfg.Username != "" && strings.Contains(msg, c.cfg.Username+":") {
		msg = strings.ReplaceAll(msg, c.cfg.Username+":", "[REDACTED]:")
	}
	return errors.New(msg)
}

// Test verifies connectivity and credentials against the configured endpoint using PROPFIND (Depth: 0),
// falling back to OPTIONS if PROPFIND is rejected as unsupported.
func (c *Client) Test(ctx context.Context) error {
	target, err := c.targetURL("/")
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, "PROPFIND", target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Depth", "0")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("webdav test request failed: %w", c.sanitizeErr(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("webdav authentication failed: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		optReq, oErr := c.newRequest(ctx, http.MethodOptions, target, nil)
		if oErr != nil {
			return oErr
		}
		optResp, oErr := c.httpClient.Do(optReq)
		if oErr != nil {
			return fmt.Errorf("webdav options fallback failed: %w", c.sanitizeErr(oErr))
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(optResp.Body, 4096))
		_ = optResp.Body.Close()
		if optResp.StatusCode >= 200 && optResp.StatusCode < 300 {
			return nil
		}
		return fmt.Errorf("webdav test failed: HTTP %d", optResp.StatusCode)
	}
	if resp.StatusCode == http.StatusMultiStatus || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("webdav test failed: HTTP %d", resp.StatusCode)
}

// EnsureDir creates each path segment of c.cfg.RemoteDir via MKCOL, ignoring already-existing directories.
func (c *Client) EnsureDir(ctx context.Context) error {
	dir := normalizeRemoteDir(c.cfg.RemoteDir)
	parts := strings.Split(strings.TrimPrefix(dir, "/"), "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" {
			continue
		}
		cur += "/" + seg
		target, err := c.targetURL(cur)
		if err != nil {
			return err
		}
		req, err := c.newRequest(ctx, "MKCOL", target+"/", nil)
		if err != nil {
			return err
		}
		resp, err := c.httpClient.Do(req)
		if err != nil {
			return fmt.Errorf("webdav MKCOL %s failed: %w", cur, c.sanitizeErr(err))
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusCreated, http.StatusOK, http.StatusNoContent,
			http.StatusMethodNotAllowed, http.StatusMovedPermanently, http.StatusFound:
			continue
		case http.StatusUnauthorized, http.StatusForbidden:
			return fmt.Errorf("webdav MKCOL %s denied: HTTP %d", cur, resp.StatusCode)
		case http.StatusConflict:
			return fmt.Errorf("webdav MKCOL %s conflict: HTTP %d", cur, resp.StatusCode)
		default:
			return fmt.Errorf("webdav MKCOL %s unexpected HTTP %d", cur, resp.StatusCode)
		}
	}
	return nil
}

// PutFile uploads JSON bytes to <remote_dir>/<filename>.
func (c *Client) PutFile(ctx context.Context, filename string, data []byte) error {
	if int64(len(data)) > MaxBackupBytes {
		return fmt.Errorf("backup payload exceeds %d bytes", MaxBackupBytes)
	}
	if err := validateBackupFilename(filename); err != nil {
		return err
	}
	remotePath := normalizeRemoteDir(c.cfg.RemoteDir) + "/" + filename
	target, err := c.targetURL(remotePath)
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodPut, target, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("webdav PUT %s failed: %w", filename, c.sanitizeErr(err))
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("webdav PUT %s denied: HTTP %d", filename, resp.StatusCode)
	}
	return fmt.Errorf("webdav PUT %s failed: HTTP %d", filename, resp.StatusCode)
}

// GetFile downloads <remote_dir>/<filename> with a strict 5 MB size cap.
func (c *Client) GetFile(ctx context.Context, filename string) ([]byte, error) {
	if err := validateBackupFilename(filename); err != nil {
		return nil, err
	}
	remotePath := normalizeRemoteDir(c.cfg.RemoteDir) + "/" + filename
	target, err := c.targetURL(remotePath)
	if err != nil {
		return nil, err
	}
	req, err := c.newRequest(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("webdav GET %s failed: %w", filename, c.sanitizeErr(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: %s", ErrRemoteNotFound, filename)
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("webdav GET %s denied: HTTP %d", filename, resp.StatusCode)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("webdav GET %s failed: HTTP %d", filename, resp.StatusCode)
	}
	data, err := security.ReadLimitedBody(resp, MaxBackupBytes)
	if err != nil {
		return nil, fmt.Errorf("webdav GET %s read failed: %w", filename, c.sanitizeErr(err))
	}
	return data, nil
}

func validateBackupFilename(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
		return fmt.Errorf("invalid backup filename %q", name)
	}
	return nil
}
