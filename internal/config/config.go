package config

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/yunge-org/yunge/internal/logging"
)

// Config holds runtime configuration for the Yunge core service and CLI.
type Config struct {
	ListenAddr         string `yaml:"listen_addr"`
	DBDir              string `yaml:"db_dir"`
	DataDir            string `yaml:"data_dir"`
	APIToken           string `yaml:"api_token"`
	PublicBaseURL      string `yaml:"public_base_url"`
	ResetAdminPassword string `yaml:"reset_admin_password"`
	GitHubToken        string `yaml:"github_token"`
	RendererURL        string `yaml:"renderer_url"`
	Workers            int    `yaml:"workers"`
	LogLevel           string `yaml:"log_level"`
	LogFormat          string `yaml:"log_format"`
	LogFile            string `yaml:"log_file"`
	CWebPPath          string `yaml:"cwebp_path"`
	Gif2WebPPath       string `yaml:"gif2webp_path"`
	UserAgent          string `yaml:"user_agent"`
	MCPReadOnly        bool   `yaml:"mcp_read_only"`
}

// Default returns safe production-oriented defaults matching the Yunge spec.
func Default() Config {
	return Config{
		ListenAddr:   ":8080",
		DBDir:        "./data/db",
		DataDir:      "./data/vault",
		Workers:      5,
		LogLevel:     "info",
		LogFormat:    "text",
		CWebPPath:    "cwebp",
		Gif2WebPPath: "gif2webp",
		UserAgent:    "Yunge/1.0 (+https://github.com/yunge-org/yunge)",
	}
}

// Load reads defaults, optionally overlays a YAML config file from
// YUNGE_CONFIG_FILE (or configPath when non-empty), and applies YUNGE_* env vars.
func Load(configPath string) (Config, error) {
	cfg := Default()

	if configPath == "" {
		configPath = strings.TrimSpace(os.Getenv("YUNGE_CONFIG_FILE"))
	}
	if configPath != "" {
		raw, err := os.ReadFile(configPath)
		if err != nil {
			return cfg, fmt.Errorf("read config file %q: %w", configPath, err)
		}
		if err := yaml.Unmarshal(raw, &cfg); err != nil {
			return cfg, fmt.Errorf("parse config file %q: %w", configPath, err)
		}
	}

	applyEnvString("YUNGE_LISTEN_ADDR", &cfg.ListenAddr)
	applyEnvString("YUNGE_DB_DIR", &cfg.DBDir)
	applyEnvString("YUNGE_DATA_DIR", &cfg.DataDir)
	applyEnvString("YUNGE_API_TOKEN", &cfg.APIToken)
	applyEnvString("YUNGE_PUBLIC_BASE_URL", &cfg.PublicBaseURL)
	if cfg.PublicBaseURL != "" {
		cfg.PublicBaseURL = strings.TrimRight(cfg.PublicBaseURL, "/")
		u, err := url.Parse(cfg.PublicBaseURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return cfg, fmt.Errorf("invalid YUNGE_PUBLIC_BASE_URL %q: expected http(s)://host[:port]", cfg.PublicBaseURL)
		}
	}
	// Preserve leading/trailing whitespace in passwords verbatim.
	if v, ok := os.LookupEnv("YUNGE_RESET_ADMIN_PASSWORD"); ok {
		cfg.ResetAdminPassword = v
	}
	applyEnvString("YUNGE_GITHUB_TOKEN", &cfg.GitHubToken)
	applyEnvString("YUNGE_RENDERER_URL", &cfg.RendererURL)
	applyEnvString("YUNGE_LOG_LEVEL", &cfg.LogLevel)
	applyEnvString("YUNGE_LOG_FORMAT", &cfg.LogFormat)
	applyEnvString("YUNGE_LOG_FILE", &cfg.LogFile)
	applyEnvString("YUNGE_CWEBP_PATH", &cfg.CWebPPath)
	applyEnvString("YUNGE_GIF2WEBP_PATH", &cfg.Gif2WebPPath)
	applyEnvString("YUNGE_USER_AGENT", &cfg.UserAgent)

	if v := strings.TrimSpace(os.Getenv("YUNGE_WORKERS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 16 {
			return cfg, fmt.Errorf("invalid YUNGE_WORKERS %q: must be integer in [1, 16]", v)
		}
		cfg.Workers = n
	}

	if v, ok := os.LookupEnv("YUNGE_MCP_READONLY"); ok {
		trimmed := strings.ToLower(strings.TrimSpace(v))
		if trimmed != "" {
			switch trimmed {
			case "0", "false", "no":
				cfg.MCPReadOnly = false
			case "1", "true", "yes":
				cfg.MCPReadOnly = true
			default:
				return cfg, fmt.Errorf("invalid YUNGE_MCP_READONLY %q: expected 1/true/yes or 0/false/no", v)
			}
		}
	}

	if cfg.Workers < 1 {
		cfg.Workers = 5
	}
	if strings.TrimSpace(cfg.DBDir) == "" {
		return cfg, fmt.Errorf("db_dir cannot be empty")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return cfg, fmt.Errorf("data_dir cannot be empty")
	}
	cfg.DBDir = filepath.Clean(cfg.DBDir)
	cfg.DataDir = filepath.Clean(cfg.DataDir)
	cfg.LogLevel = strings.ToLower(strings.TrimSpace(cfg.LogLevel))
	cfg.LogFormat = strings.ToLower(strings.TrimSpace(cfg.LogFormat))
	return cfg, nil
}

// SystemDBPath returns the path to system.sqlite.
func (c Config) SystemDBPath() string {
	return filepath.Join(c.DBDir, "system.sqlite")
}

// MetaDBPath returns the path to meta.sqlite.
func (c Config) MetaDBPath() string {
	return filepath.Join(c.DBDir, "meta.sqlite")
}

// SearchDBPath returns the path to search.sqlite.
func (c Config) SearchDBPath() string {
	return filepath.Join(c.DBDir, "search.sqlite")
}

// Redacted returns a log-safe copy of Config with credentials masked.
func (c Config) Redacted() map[string]any {
	tokenStatus := "unset"
	if c.APIToken != "" {
		tokenStatus = "configured"
	}
	ghTokenStatus := "unset"
	if c.GitHubToken != "" {
		ghTokenStatus = "configured"
	}
	renderer := c.RendererURL
	if renderer != "" {
		renderer = logging.RedactURL(renderer)
	}
	resetPwStatus := "unset"
	if c.ResetAdminPassword != "" {
		resetPwStatus = "configured"
	}
	return map[string]any{
		"listen_addr":          c.ListenAddr,
		"db_dir":               c.DBDir,
		"data_dir":             c.DataDir,
		"api_token":            tokenStatus,
		"public_base_url":      c.PublicBaseURL,
		"reset_admin_password": resetPwStatus,
		"github_token":         ghTokenStatus,
		"renderer_url":         renderer,
		"workers":              c.Workers,
		"log_level":            c.LogLevel,
		"log_format":           c.LogFormat,
		"log_file":             c.LogFile,
		"cwebp_path":           c.CWebPPath,
		"gif2webp_path":        c.Gif2WebPPath,
		"mcp_read_only":        c.MCPReadOnly,
	}
}

func applyEnvString(key string, dst *string) {
	if v, ok := os.LookupEnv(key); ok {
		*dst = strings.TrimSpace(v)
	}
}
