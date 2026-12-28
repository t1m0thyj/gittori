package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// History of the default branch is never lost: previousRef follows it, and when
// it was overwritten or deleted on GitHub, the old version is kept in keptRefs.
// Both are excluded from fetching, so that pruning leaves them alone.
const (
	ownRefs     = "refs/gittori/"
	previousRef = ownRefs + "previous"
	keptRefs    = ownRefs + "kept/" // <time>/<branch>
	keptTime    = "20060102-150405"
)

func revParse(ctx context.Context, dir, ref string) string {
	out, _ := gitCmd(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}").Output()
	return strings.TrimSpace(string(out))
}

// rememberHead is called before fetching. previousRef exists already unless
// this is the first update. If it is behind, an update was interrupted.
func rememberHead(ctx context.Context, dir string, out *runLog) (branch string, err error) {
	name, _ := gitCmd(ctx, dir, "symbolic-ref", "--quiet", "HEAD").Output()
	if head := revParse(ctx, dir, "HEAD"); head != "" && revParse(ctx, dir, previousRef) == "" {
		err = runGit(ctx, dir, "", "", out, "update-ref", previousRef, head)
	}
	return strings.TrimSpace(string(name)), err
}

// keepOverwritten is called after fetching. The previous version is safe if
// one of the branches still contains it.
func keepOverwritten(ctx context.Context, dir, key, oldBranch string, branches []string, out *runLog) error {
	previous := revParse(ctx, dir, previousRef)
	if previous == "" {
		return nil
	}
	safe := false
	for _, branch := range branches {
		safe = safe || gitCmd(ctx, dir, "merge-base", "--is-ancestor", previous, branch).Run() == nil
	}
	if !safe {
		kept, err := gitCmd(ctx, dir, "for-each-ref", "--contains", previous, keptRefs).Output()
		if err != nil {
			return fmt.Errorf("could not look up kept versions: %w", err)
		}
		if len(kept) == 0 {
			name := strings.TrimPrefix(oldBranch, "refs/heads/")
			if err := runGit(ctx, dir, "", "", out, "update-ref", keptRefs+time.Now().Format(keptTime)+"/"+name, previous); err != nil {
				return err
			}
			out.Info("%s: %s was overwritten or deleted on GitHub, kept the old version", key, name)
		}
	}
	if head := revParse(ctx, dir, "HEAD"); head != "" && head != previous {
		return runGit(ctx, dir, "", "", out, "update-ref", previousRef, head)
	}
	return nil
}

const (
	checkInterval = 30 * 24 * time.Hour
	damaged       = "backup is damaged: "
)

// checkRepo finds changed or missing data. It deliberately ignores everything
// git fsck would say about unusual but intact commits.
func checkRepo(ctx context.Context, dir string) error {
	objects := filepath.Join(dir, "objects")
	err := filepath.WalkDir(objects, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name, _ := filepath.Rel(objects, path)
		name = filepath.ToSlash(name)
		switch {
		case packFile.MatchString(name):
			err = checkPack(ctx, path)
		case looseFile.MatchString(name):
			err = checkLoose(ctx, path, strings.ReplaceAll(name, "/", ""))
		}
		if err != nil && ctx.Err() == nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		return err
	})
	if err != nil {
		return err
	}
	// Everything the branches and tags need is there
	cmd := gitCmd(ctx, dir, "rev-list", "--objects", "--all", "--quiet")
	if output, err := cmd.CombinedOutput(); err != nil {
		first, _, _ := strings.Cut(strings.TrimSpace(string(output)), "\n")
		return errors.New(first)
	}
	return ctx.Err()
}

var (
	packFile    = regexp.MustCompile(`^pack/pack-[0-9a-f]{40}\.(pack|idx)$`)
	looseFile   = regexp.MustCompile(`^[0-9a-f]{2}/[0-9a-f]{38}$`)
	errChecksum = errors.New("wrong checksum")
)

// checkPack compares the file with the checksum git stored at its end.
func checkPack(ctx context.Context, path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	hash := sha1.New()
	if _, err := io.CopyN(hash, stoppable{ctx, f}, max(info.Size()-sha1.Size, 0)); err != nil {
		return err
	}
	want, err := io.ReadAll(f)
	if err == nil && !bytes.Equal(hash.Sum(nil), want) {
		err = errChecksum
	}
	return err
}

// checkLoose compares the content with the hash it is named after.
func checkLoose(ctx context.Context, path, want string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	content, err := zlib.NewReader(stoppable{ctx, f})
	if err != nil {
		return err
	}
	hash := sha1.New()
	if _, err := io.Copy(hash, content); err != nil {
		return err
	}
	if hex.EncodeToString(hash.Sum(nil)) != want {
		return errChecksum
	}
	return nil
}

type stoppable struct {
	ctx context.Context
	r   io.Reader
}

func (s stoppable) Read(p []byte) (int, error) {
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	return s.r.Read(p)
}

// checkBackups checks each backup every checkInterval, including those that
// are gone from GitHub. Damaged ones are checked again in every run.
func (b *Backup) checkBackups(ctx context.Context, fail func(key string, err error), out *runLog) {
	checked := 0
	for key, repo := range b.store.Get().Repos {
		dir := b.RepoDir(repo)
		if _, err := os.Stat(dir); err != nil || time.Since(repo.LastCheck) < checkInterval {
			continue
		}
		checkCtx, cancel := context.WithTimeout(ctx, repoTimeout)
		err := checkRepo(checkCtx, dir)
		tooSlow := checkCtx.Err() != nil
		cancel()
		if ctx.Err() != nil {
			return
		}
		if tooSlow {
			out.Info("%s: integrity check took too long, trying again in the next run", key)
			continue
		}
		b.update(func(d *Data) {
			repo := d.Repos[key]
			if err != nil {
				repo.Error = damaged + err.Error()
			} else {
				repo.LastCheck = time.Now()
				if strings.HasPrefix(repo.Error, damaged) {
					repo.Error = ""
				}
			}
			d.Repos[key] = repo
		})
		if err != nil {
			fail(key, fmt.Errorf("%s%w. Move %s away and run again to get a fresh copy", damaged, err, filepath.Base(dir)))
			continue
		}
		checked++
	}
	if checked > 0 {
		out.Info("Integrity check: %s intact", count(checked, "backup is", "backups are"))
	}
}
