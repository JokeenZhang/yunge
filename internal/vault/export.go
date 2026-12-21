package vault

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
)

var blobLinkRE = regexp.MustCompile(`\.\./\.\./\.\./\.\./_blobs/([0-9a-f]{2})/([0-9a-f]{2})/([0-9a-f]{64}\.[a-z0-9]{1,8})`)

// ExportArticleZIP reads article files first (so callers can return HTTP errors before
// writing ZIP headers), then streams a portable ZIP with media rewritten to assets/.
func ExportArticleZIP(w io.Writer, vaultDir string, art meta.Article) error {
	mdBytes, err := ReadArticleFile(vaultDir, art.VaultRelPath, "article.md")
	if err != nil {
		return fmt.Errorf("read article.md: %w", err)
	}
	cleanBytes, err := ReadArticleFile(vaultDir, art.VaultRelPath, "clean.html")
	if err != nil {
		return fmt.Errorf("read clean.html: %w", err)
	}
	metaBytes, err := ReadArticleFile(vaultDir, art.VaultRelPath, "meta.json")
	if err != nil {
		return fmt.Errorf("read meta.json: %w", err)
	}

	zw := zip.NewWriter(w)
	copied := make(map[string]bool)
	copyAsset := func(p1, p2, file string) error {
		if copied[file] {
			return nil
		}
		abs := filepath.Join(vaultDir, "_blobs", p1, p2, file)
		data, readErr := os.ReadFile(abs)
		if readErr != nil {
			if os.IsNotExist(readErr) {
				return nil
			}
			return readErr
		}
		if err := writeZipEntry(zw, "assets/"+file, data); err != nil {
			return err
		}
		copied[file] = true
		return nil
	}

	var copyErr error
	rewrite := func(s string) string {
		return blobLinkRE.ReplaceAllStringFunc(s, func(match string) string {
			sub := blobLinkRE.FindStringSubmatch(match)
			if len(sub) == 4 {
				if err := copyAsset(sub[1], sub[2], sub[3]); err != nil && copyErr == nil {
					copyErr = err
				}
				return "assets/" + sub[3]
			}
			return match
		})
	}

	rewrittenMD := rewrite(string(mdBytes))
	if copyErr != nil {
		_ = zw.Close()
		return copyErr
	}
	rewrittenHTML := rewrite(string(cleanBytes))
	if copyErr != nil {
		_ = zw.Close()
		return copyErr
	}
	if err := writeZipEntry(zw, "article.md", []byte(rewrittenMD)); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipEntry(zw, "clean.html", []byte(rewrittenHTML)); err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipEntry(zw, "meta.json", metaBytes); err != nil {
		_ = zw.Close()
		return err
	}
	return zw.Close()
}

// ExportSiteZIP streams an offline-browseable ZIP archive for a tracked or adhoc site,
// preserving the 4-level directory depth and deduplicated _blobs/ pool so relative links work natively.
func ExportSiteZIP(w io.Writer, vaultDir string, site meta.Site, articles []meta.Article) error {
	zw := zip.NewWriter(w)
	siteJSON, err := json.MarshalIndent(site, "", "  ")
	if err != nil {
		_ = zw.Close()
		return err
	}
	if err := writeZipEntry(zw, "site.json", siteJSON); err != nil {
		_ = zw.Close()
		return err
	}

	copiedBlobs := make(map[string]bool)
	for _, art := range articles {
		if art.VaultRelPath == "" {
			continue
		}
		baseDir := art.VaultRelPath
		if IsColdPath(baseDir) {
			baseDir = ArticleRelDir(site.Mode, site.SiteKey, art.PublishedAt, art.URLHash, art.Title)
		}
		for _, fname := range []string{"meta.json", "article.md", "clean.html"} {
			data, readErr := ReadArticleFile(vaultDir, art.VaultRelPath, fname)
			if readErr != nil {
				if os.IsNotExist(readErr) {
					continue
				}
				_ = zw.Close()
				return fmt.Errorf("read %s for %s: %w", fname, art.ID, readErr)
			}
			if err := writeZipEntry(zw, filepath.ToSlash(filepath.Join(baseDir, fname)), data); err != nil {
				_ = zw.Close()
				return err
			}
			if fname == "article.md" || fname == "clean.html" {
				for _, sub := range blobLinkRE.FindAllStringSubmatch(string(data), -1) {
					if len(sub) != 4 {
						continue
					}
					relBlob := filepath.ToSlash(filepath.Join("_blobs", sub[1], sub[2], sub[3]))
					if copiedBlobs[relBlob] {
						continue
					}
					bData, bErr := os.ReadFile(filepath.Join(vaultDir, filepath.FromSlash(relBlob)))
					if bErr != nil {
						if os.IsNotExist(bErr) {
							continue
						}
						_ = zw.Close()
						return bErr
					}
					if err := writeZipEntry(zw, relBlob, bData); err != nil {
						_ = zw.Close()
						return err
					}
					copiedBlobs[relBlob] = true
				}
			}
		}
	}
	return zw.Close()
}

func writeZipEntry(zw *zip.Writer, name string, data []byte) error {
	safeName := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(name)), "/")
	if safeName == "" || safeName == "." || safeName == ".." || strings.HasPrefix(safeName, "../") {
		return fmt.Errorf("unsafe zip entry name %q", name)
	}
	f, err := zw.Create(safeName)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	return err
}
