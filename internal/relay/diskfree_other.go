//go:build !unix

package relay

// diskFree can't measure free space here; backups go ahead unchecked.
func diskFree(string) (uint64, bool) { return 0, false }
