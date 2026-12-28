package main

import (
	"context"
	"fmt"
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
