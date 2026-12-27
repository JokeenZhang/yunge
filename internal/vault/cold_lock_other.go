//go:build !unix

package vault

// LockCold falls back to the in-process per-vault mutex on non-Unix platforms.
func LockCold(vaultDir string) (func(), error) {
	return lockColdInProcess(vaultDir), nil
}
