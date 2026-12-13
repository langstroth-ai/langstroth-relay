//go:build !unix

package relay

import (
	"os"
	"path/filepath"
)

// lockDataDir can't take an advisory lock here: it only creates the lock
// file. One relay per data dir is then the operator's to keep.
func lockDataDir(dataDir string) (*os.File, error) {
	return os.OpenFile(filepath.Join(dataDir, dataDirLockFile), os.O_RDWR|os.O_CREATE, 0o600)
}
