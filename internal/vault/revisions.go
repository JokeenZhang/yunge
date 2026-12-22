package vault

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/yunge-org/yunge/internal/db/meta"
)

const revisionsDirName = "_revisions"

var safeRevisionFileRE = regexp.MustCompile(`^rev_[0-9]{4,}_[A-Za-z0-9_-]+\.json$`)

// RevisionSnapshot is the self-contained on-disk JSON snapshot stored inside <article_dir>/_revisions/.
type RevisionSnapshot struct {
	ID            string      `json:"id"`
	RevNo         int         `json:"rev_no"`
	Title         string      `json:"title"`
	WordCount     int         `json:"word_count"`
	WordDelta     int         `json:"word_delta"`
	AddedLines    int         `json:"added_lines"`
	RemovedLines  int         `json:"removed_lines"`
	BodySHA256    string      `json:"body_sha256"`
	CaptureEngine string      `json:"capture_engine"`
	CapturedAt    string      `json:"captured_at"`
	CreatedAt     string      `json:"created_at"`
	Blobs         []BlobEntry `json:"blobs,omitempty"`
	ArticleMD     string      `json:"article_md"`
	CleanHTML     string      `json:"clean_html"`
	// SnapshotFile carries the verified on-disk filename during rebuild; excluded from JSON serialization.
	SnapshotFile  string      `json:"-"`
}

// BodySHA256 computes the SHA-256 hex digest of article.md excluding YAML frontmatter.
func BodySHA256(articleMD string) string {
	body := strings.TrimSpace(StripFrontmatter(articleMD))
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// IsSafeRevisionFilename validates revision snapshot filenames against traversal.
func IsSafeRevisionFilename(name string) bool {
	return safeRevisionFileRE.MatchString(name)
}

// WriteRevisionSnapshot atomically writes a historical snapshot inside <vaultDir>/<relDir>/_revisions/.
func WriteRevisionSnapshot(vaultDir, relDir string, snap RevisionSnapshot) (string, error) {
	if !isSafeRelPath(relDir) {
		return "", fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	if snap.ID == "" {
		snap.ID = meta.NewID()
	}
	if snap.RevNo <= 0 {
		return "", fmt.Errorf("invalid revision number %d", snap.RevNo)
	}
	if snap.BodySHA256 == "" {
		snap.BodySHA256 = BodySHA256(snap.ArticleMD)
	}
	filename := fmt.Sprintf("rev_%04d_%s.json", snap.RevNo, SanitizeSlug(snap.ID))
	if !IsSafeRevisionFilename(filename) {
		return "", fmt.Errorf("generated unsafe revision filename %q", filename)
	}
	revDir := filepath.Join(vaultDir, filepath.FromSlash(relDir), revisionsDirName)
	if err := os.MkdirAll(revDir, 0o755); err != nil {
		return "", fmt.Errorf("create revisions dir: %w", err)
	}
	dst := filepath.Join(revDir, filename)
	if err := writeJSONAtomic(vaultDir, dst, snap); err != nil {
		return "", fmt.Errorf("write revision snapshot %s: %w", filename, err)
	}
	return filename, nil
}

// ListRevisionSnapshots returns all historical snapshots for a hot or cold article ordered by rev_no ascending.
func ListRevisionSnapshots(vaultDir, relDir string) ([]RevisionSnapshot, error) {
	if relDir == "" {
		return nil, nil
	}
	if IsColdPath(relDir) {
		bundle, err := ReadColdBundle(vaultDir, relDir)
		if err != nil {
			return nil, err
		}
		out := append([]RevisionSnapshot(nil), bundle.Revisions...)
		for i := range out {
			if out[i].SnapshotFile == "" && out[i].RevNo > 0 {
				out[i].SnapshotFile = fmt.Sprintf("rev_%04d_%s.json", out[i].RevNo, SanitizeSlug(out[i].ID))
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].RevNo < out[j].RevNo })
		return out, nil
	}
	if !isSafeRelPath(relDir) {
		return nil, fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	revDir := filepath.Join(vaultDir, filepath.FromSlash(relDir), revisionsDirName)
	entries, err := os.ReadDir(revDir)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read revisions dir: %w", err)
	}
	var out []RevisionSnapshot
	for _, e := range entries {
		if e.IsDir() || !IsSafeRevisionFilename(e.Name()) {
			continue
		}
		raw, rErr := os.ReadFile(filepath.Join(revDir, e.Name()))
		if rErr != nil {
			return nil, fmt.Errorf("read revision %s: %w", e.Name(), rErr)
		}
		var snap RevisionSnapshot
		if err := json.Unmarshal(raw, &snap); err != nil {
			return nil, fmt.Errorf("parse revision %s: %w", e.Name(), err)
		}
		snap.SnapshotFile = e.Name()
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RevNo < out[j].RevNo })
	return out, nil
}

// ReadRevisionSnapshot reads a single revision snapshot from either a hot _revisions/ directory or a cold .vpack.
func ReadRevisionSnapshot(vaultDir, relDir, filename string, revNo int) (RevisionSnapshot, error) {
	if IsColdPath(relDir) {
		bundle, err := ReadColdBundle(vaultDir, relDir)
		if err != nil {
			return RevisionSnapshot{}, err
		}
		for _, snap := range bundle.Revisions {
			if snap.RevNo == revNo {
				return snap, nil
			}
		}
		return RevisionSnapshot{}, os.ErrNotExist
	}
	if !isSafeRelPath(relDir) {
		return RevisionSnapshot{}, fmt.Errorf("unsafe vault relative path %q", relDir)
	}
	if !IsSafeRevisionFilename(filename) {
		return RevisionSnapshot{}, fmt.Errorf("unsafe revision filename %q", filename)
	}
	path := filepath.Join(vaultDir, filepath.FromSlash(relDir), revisionsDirName, filename)
	raw, err := os.ReadFile(path)
	if err != nil {
		return RevisionSnapshot{}, err
	}
	var snap RevisionSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return RevisionSnapshot{}, fmt.Errorf("parse revision %s: %w", filename, err)
	}
	return snap, nil
}
