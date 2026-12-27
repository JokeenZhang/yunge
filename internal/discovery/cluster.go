package discovery

import (
	"net/url"
	"path"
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
	"/about-me":   true,
	"/contact":    true,
	"/privacy":    true,
	"/terms":      true,
	"/feed":       true,
	"/rss":        true,
	"/atom":       true,
	"/links":      true,
	"/friends":    true,
	"/archives":   true,
	"/archive":    true,
	"/projects":   true,
	"/subscribe":  true,
	"/login":      true,
	"/signup":     true,
	"/wp-content": true,
	"/wp-json":    true,
	"/wp-admin":   true,
	"/wp-login":   true,
	"/cdn-cgi":    true,
	"/resume":     true,
	"/cv":         true,
	"/now":        true,
	"/uses":       true,
	"/guestbook":  true,
	"/comment":    true,
	"/comments":   true,
	"/assets":     true,
	"/static":     true,
	"/sitemap":    true,
}

var nonArticleExts = map[string]bool{
	".png":   true,
	".jpg":   true,
	".jpeg":  true,
	".gif":   true,
	".webp":  true,
	".svg":   true,
	".ico":   true,
	".pdf":   true,
	".zip":   true,
	".gz":    true,
	".xml":   true,
	".json":  true,
	".css":   true,
	".js":    true,
	".woff":  true,
	".woff2": true,
	".mp3":   true,
	".mp4":   true,
	".txt":   true,
}

// IsNonArticleAssetURL reports whether the URL path is a Cloudflare utility path
// or ends with a static media, feed, or archive extension.
func IsNonArticleAssetURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	lowerPath := strings.ToLower(u.Path)
	if lowerPath == "/cdn-cgi" || strings.HasPrefix(lowerPath, "/cdn-cgi/") || lowerPath == "/wp-login.php" {
		return true
	}
	ext := strings.ToLower(path.Ext(u.Path))
	return nonArticleExts[ext]
}

// ExtractPathPrefix computes the clustering path prefix for a discovered URL:
//   - GitHub blob URLs cluster by /<owner>/<repo>/blob/<branch>/<dir>/ (or root branch).
//   - Single-segment flat root paths (Bear Blog, Ghost, flat WordPress permalinks)
//     cluster into "/*" unless the segment is a known excluded utility path.
//   - Multi-segment paths cluster by their first segment (e.g. /posts/, /2026/).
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
	if len(parts) == 1 {
		key := "/" + strings.ToLower(parts[0])
		if defaultExcludedPrefixes[key] {
			return "/" + parts[0] + "/"
		}
		return "/*"
	}
	return "/" + parts[0] + "/"
}

// IsDefaultExcludedPrefix reports whether prefix matches common non-article listing paths.
func IsDefaultExcludedPrefix(prefix string) bool {
	if prefix == "/*" {
		return false
	}
	trimmed := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(prefix)), "/")
	if trimmed == "" {
		return true
	}
	return defaultExcludedPrefixes[trimmed]
}

// IsTaxonomySitemapURL reports whether a child sitemap URL clearly holds tag, category, or author indexes.
func IsTaxonomySitemapURL(rawURL string) bool {
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	base := strings.ToLower(path.Base(u.Path))
	for _, token := range []string{
		"tag-sitemap",
		"post_tag-sitemap",
		"category-sitemap",
		"author-sitemap",
		"taxonomy-sitemap",
		"wp-sitemap-taxonomies-",
		"wp-sitemap-users-",
	} {
		if strings.Contains(base, token) {
			return true
		}
	}
	return false
}
