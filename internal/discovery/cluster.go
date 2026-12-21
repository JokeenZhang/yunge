package discovery

import (
	"net/url"
	"strings"

	"github.com/yunge-org/yunge/internal/capture"
)

var defaultExcludedPrefixes = map[string]bool{
	"/tag":        true,
	"/tags":       true,
	"/category":   true,
	"/categories": true,
	"/page":       true,
	"/author":     true,
	"/authors":    true,
	"/search":     true,
	"/about":      true,
	"/contact":    true,
	"/privacy":    true,
}

// ExtractPathPrefix computes the clustering path prefix for a discovered URL.
// GitHub repository blob URLs cluster by /<owner>/<repo>/blob/<branch>/<dir>/ (or root branch).
func ExtractPathPrefix(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "/"
	}
	cleanPath := strings.Trim(u.Path, "/")
	if cleanPath == "" {
		return "/"
	}
	parts := strings.Split(cleanPath, "/")
	if owner, repo, ok := capture.ParseGitHubRepo(rawURL); ok && len(parts) >= 3 && strings.EqualFold(parts[2], "blob") {
		if len(parts) >= 6 {
			return "/" + owner + "/" + repo + "/blob/" + parts[3] + "/" + parts[4] + "/"
		}
		if len(parts) >= 4 {
			return "/" + owner + "/" + repo + "/blob/" + parts[3] + "/"
		}
		return "/" + owner + "/" + repo + "/blob/"
	}
	return "/" + parts[0] + "/"
}

// IsDefaultExcludedPrefix reports whether prefix matches common non-article listing paths.
func IsDefaultExcludedPrefix(prefix string) bool {
	trimmed := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(prefix)), "/")
	if trimmed == "" {
		return true
	}
	return defaultExcludedPrefixes[trimmed]
}
