package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yunge-org/yunge/internal/db/meta"
)

func TestTryLockMaintenanceExclusive(t *testing.T) {
	vaultDir := t.TempDir()
	unlock1, err := TryLockMaintenance(vaultDir)
	if err != nil {
		t.Fatalf("first TryLockMaintenance failed: %v", err)
	}
	if _, err2 := TryLockMaintenance(vaultDir); !errors.Is(err2, ErrMaintenanceLocked) {
		t.Fatalf("expected ErrMaintenanceLocked, got %v", err2)
	}
	unlock1()

	unlock2, err := TryLockMaintenance(vaultDir)
	if err != nil {
		t.Fatalf("re-acquire TryLockMaintenance failed: %v", err)
	}
	unlock2()
}

func TestVerifySymlinkAndDeepHashAndCleanStaleStaging(t *testing.T) {
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	dbDir := filepath.Join(tmp, "db")
	if err := Init(vaultDir); err != nil {
		t.Fatalf("init vault: %v", err)
	}
	mdb, err := meta.Open(filepath.Join(dbDir, "meta.sqlite"))
	if err != nil {
		t.Fatalf("open meta db: %v", err)
	}
	defer func() { _ = mdb.Close() }()

	// Absent vault + nil metaDB short-circuits healthy without creating directories.
	absentVault := filepath.Join(tmp, "missing-vault")
	repAbsent, err := Verify(context.Background(), absentVault, filepath.Join(tmp, "missing-db"), nil, VerifyOptions{})
	if err != nil || repAbsent.Status != "healthy" {
		t.Fatalf("expected absent vault healthy, got %+v err=%v", repAbsent, err)
	}
	if _, sErr := os.Stat(absentVault); !errors.Is(sErr, os.ErrNotExist) {
		t.Fatalf("Verify must not create missing vault dir")
	}

	// Put a valid blob and a corrupted blob under _blobs/.
	goodBytes := []byte("valid-image-bytes")
	sum := sha256.Sum256(goodBytes)
	goodSHA := hex.EncodeToString(sum[:])
	goodPath := filepath.Join(vaultDir, "_blobs", goodSHA[:2], goodSHA[2:4], goodSHA+".png")
	if err := os.MkdirAll(filepath.Dir(goodPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(goodPath, goodBytes, 0o644); err != nil {
		t.Fatal(err)
	}

	badSum := sha256.Sum256([]byte("expected-content"))
	badSHA := hex.EncodeToString(badSum[:])
	badPath := filepath.Join(vaultDir, "_blobs", badSHA[:2], badSHA[2:4], badSHA+".png")
	if err := os.MkdirAll(filepath.Dir(badPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badPath, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Place a symlink pointing to /dev/zero inside _blobs/ to verify fail-closed DoS protection.
	linkPath := filepath.Join(vaultDir, "_blobs", "00", "00")
	if err := os.MkdirAll(linkPath, 0o755); err != nil {
		t.Fatal(err)
	}
	zeroLink := filepath.Join(linkPath, "0000000000000000000000000000000000000000000000000000000000000000.png")
	_ = os.Symlink("/dev/zero", zeroLink)

	// Place a stale staging directory, an active staging directory (old parent mtime, fresh child), and a symlink.
	staleDir := filepath.Join(vaultDir, ".staging", "job_stale")
	if err := os.MkdirAll(staleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	staleFile := filepath.Join(staleDir, "meta.json")
	if err := os.WriteFile(staleFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().UTC().Add(-48 * time.Hour)
	_ = os.Chtimes(staleFile, oldTime, oldTime)
	_ = os.Chtimes(staleDir, oldTime, oldTime)

	slowDir := filepath.Join(vaultDir, ".staging", "job_slow")
	slowChildDir := filepath.Join(slowDir, "_revisions")
	if err := os.MkdirAll(slowChildDir, 0o755); err != nil {
		t.Fatal(err)
	}
	slowChildFile := filepath.Join(slowChildDir, "rev_0001.json")
	if err := os.WriteFile(slowChildFile, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(slowDir, oldTime, oldTime)

	outsideTarget := filepath.Join(tmp, "outside_keep")
	if err := os.MkdirAll(outsideTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Symlink(outsideTarget, filepath.Join(vaultDir, ".staging", "evil_link"))

	rep, err := Verify(context.Background(), vaultDir, dbDir, mdb, VerifyOptions{
		VerifyBlobHash:    true,
		StagingGraceHours: 24,
		IncludePaths:      false,
	})
	if err != nil {
		t.Fatalf("Verify failed: %v", err)
	}
	if rep.Status != "error" {
		t.Fatalf("expected error status, got %s", rep.Status)
	}
	if rep.CorruptedBlobs != 1 {
		t.Fatalf("expected 1 corrupted blob, got %d", rep.CorruptedBlobs)
	}
	if rep.SymlinkDetected < 2 {
		t.Fatalf("expected >=2 symlinks detected, got %d", rep.SymlinkDetected)
	}
	if len(rep.SampleRelPaths) != 0 {
		t.Fatalf("expected no sample paths when IncludePaths=false, got %v", rep.SampleRelPaths)
	}

	// CleanStaleStaging must reject graceHours < 1.
	if _, err := CleanStaleStaging(context.Background(), vaultDir, 0, false); err == nil {
		t.Fatalf("expected CleanStaleStaging to reject graceHours=0")
	}

	st, err := CleanStaleStaging(context.Background(), vaultDir, 24, false)
	if err != nil {
		t.Fatalf("CleanStaleStaging failed: %v", err)
	}
	if st.DeletedItems != 1 || st.SymlinkSkipped != 1 {
		t.Fatalf("unexpected staging clean stats: %+v", st)
	}
	if _, err := os.Stat(staleDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected staleDir deleted")
	}
	if _, err := os.Stat(slowDir); err != nil {
		t.Fatalf("expected slowDir with fresh child to be preserved: %v", err)
	}
	if _, err := os.Stat(outsideTarget); err != nil {
		t.Fatalf("expected symlink target preserved: %v", err)
	}
}

func TestRebuildWorkspaceIndexesPreservesIntegrationSettings(t *testing.T) {
	tmp := t.TempDir()
	vaultDir := filepath.Join(tmp, "vault")
	dbDir := filepath.Join(tmp, "db")
	if err := Init(vaultDir); err != nil {
		t.Fatal(err)
	}
	mdb, err := meta.Open(filepath.Join(dbDir, "meta.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if err := mdb.SetSetting(context.Background(), "webdav_config", `{"url":"https://dav.example.com"}`); err != nil {
		t.Fatal(err)
	}
	if err := mdb.SetSetting(context.Background(), "siyuan_config", `{"url":"https://sy.example.com"}`); err != nil {
		t.Fatal(err)
	}
	_ = mdb.Close()

	_, _, err = RebuildWorkspaceIndexes(context.Background(), vaultDir, dbDir, nil)
	if err != nil {
		t.Fatalf("RebuildWorkspaceIndexes failed: %v", err)
	}

	reopened, err := meta.OpenReadOnly(filepath.Join(dbDir, "meta.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()

	wd, ok, err := reopened.GetSetting(context.Background(), "webdav_config")
	if err != nil || !ok || wd != `{"url":"https://dav.example.com"}` {
		t.Fatalf("expected webdav_config preserved, got ok=%v val=%q err=%v", ok, wd, err)
	}
	sy, ok, err := reopened.GetSetting(context.Background(), "siyuan_config")
	if err != nil || !ok || sy != `{"url":"https://sy.example.com"}` {
		t.Fatalf("expected siyuan_config preserved, got ok=%v val=%q err=%v", ok, sy, err)
	}
}
