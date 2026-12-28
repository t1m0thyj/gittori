//go:build amd64 || arm64

package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// dropCache tells Linux not to keep the backups in its file cache. That memory
// is free for other programs anyway, but counts as used by the container.
func dropCache(ctx context.Context, dir string, changedSince time.Time) {
	const dontNeed = 4 // POSIX_FADV_DONTNEED
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil || !entry.Type().IsRegular() {
			return nil
		}
		f, err := os.Open(path)
		if err != nil {
			return nil
		}
		defer f.Close()
		// Only what is on the disk already can be dropped
		if info, err := f.Stat(); err == nil && !info.ModTime().Before(changedSince) {
			f.Sync()
		}
		syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, dontNeed, 0, 0)
		return nil
	})
}
