package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func gitCmd(ctx context.Context, dir string, args ...string) *exec.Cmd {
	base := []string{"-c", "safe.directory=*", "-c", "gc.autoDetach=false", "-c", "core.quotePath=false",
		// Less memory in exchange for slower repacking
		"-c", "pack.threads=1", "-c", "pack.windowMemory=32m", "-c", "core.deltaBaseCacheLimit=16m"}
	cmd := exec.CommandContext(ctx, "git", append(base, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_LITERAL_PATHSPECS=1", "LC_ALL=C")
	cmd.WaitDelay = 10 * time.Second
	return cmd
}

// withToken makes git authenticate to cloneURL's host without the token ever
// appearing in the arguments, the output or the repository's config.
func withToken(cmd *exec.Cmd, cloneURL, token string) {
	u, err := url.Parse(cloneURL)
	if token == "" || err != nil || u.Scheme != "https" {
		return
	}
	cmd.Env = append(cmd.Env,
		"GITTORI_TOKEN="+token,
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=credential.helper",
		"GIT_CONFIG_VALUE_0=",
		"GIT_CONFIG_KEY_1=credential.https://"+u.Host+".helper",
		`GIT_CONFIG_VALUE_1=!f() { test "$1" = get && echo username=x-access-token && echo "password=$GITTORI_TOKEN"; }; f`,
	)
}

// gitOutput returns at most limit bytes and whether the output was cut off.
func gitOutput(ctx context.Context, dir string, limit int64, args ...string) ([]byte, bool, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := gitCmd(ctx, dir, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, false, err
	}
	if err := cmd.Start(); err != nil {
		return nil, false, err
	}
	out, err := io.ReadAll(io.LimitReader(stdout, limit+1))
	if int64(len(out)) > limit {
		cancel()
		cmd.Wait()
		return out[:limit], true, nil
	}
	if waitErr := cmd.Wait(); waitErr != nil {
		return nil, false, fmt.Errorf("git %s: %s", args[0], strings.TrimSpace(stderr.String()))
	}
	return out, false, err
}

const listLimit = 16 << 20

var errNotFound = errors.New("not found")

type Ref struct{ Full, Short, Kind string }

func listRefs(ctx context.Context, dir string) ([]Ref, error) {
	out, _, err := gitOutput(ctx, dir, listLimit, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags", keptRefs)
	if err != nil {
		return nil, err
	}
	var refs []Ref
	for full := range strings.Lines(string(out)) {
		full = strings.TrimSpace(full)
		if short, ok := strings.CutPrefix(full, "refs/heads/"); ok {
			refs = append(refs, Ref{full, short, "branch"})
		} else if kept, ok := strings.CutPrefix(full, keptRefs); ok {
			at, branch, _ := strings.Cut(kept, "/")
			if t, err := time.ParseInLocation(keptTime, at, time.Local); err == nil {
				at = t.Format("Jan 2 2006, 15:04")
			}
			refs = append(refs, Ref{full, branch + " until " + at, "kept"})
		} else {
			refs = append(refs, Ref{full, strings.TrimPrefix(full, "refs/tags/"), "tag"})
		}
	}
	return refs, nil
}

// resolveRef turns a known ref into a commit hash, so that nothing from the
// request is ever interpreted by git. An empty ref means the default branch.
func resolveRef(ctx context.Context, dir string, refs []Ref, ref string) (full, sha string, err error) {
	if ref == "" {
		if out, _, err := gitOutput(ctx, dir, listLimit, "symbolic-ref", "HEAD"); err == nil {
			ref = strings.TrimSpace(string(out))
		}
	}
	for _, r := range refs {
		if r.Full == ref {
			full = ref
		}
	}
	if full == "" {
		return "", "", errNotFound
	}
	out, _, err := gitOutput(ctx, dir, listLimit, "rev-parse", "--verify", "--quiet", full+"^{commit}")
	if err != nil {
		return "", "", errNotFound
	}
	return full, strings.TrimSpace(string(out)), nil
}

type Entry struct {
	Name, Path string
	Dir        bool
	Submodule  bool
	Size       int64
}

func listTree(ctx context.Context, dir, sha, path string) ([]Entry, error) {
	out, _, err := gitOutput(ctx, dir, listLimit, "ls-tree", "-z", "-l", sha+":"+path)
	if err != nil {
		return nil, err
	}
	var dirs, files []Entry
	for line := range strings.SplitSeq(strings.TrimSuffix(string(out), "\x00"), "\x00") {
		meta, name, ok := strings.Cut(line, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			continue
		}
		e := Entry{Name: name, Path: strings.TrimPrefix(path+"/"+name, "/")}
		e.Dir, e.Submodule = fields[1] == "tree", fields[1] == "commit"
		e.Size, _ = strconv.ParseInt(fields[3], 10, 64)
		if e.Dir {
			dirs = append(dirs, e)
		} else {
			files = append(files, e)
		}
	}
	return append(dirs, files...), nil
}

type Commit struct {
	SHA, Author, Subject string
	Time                 time.Time
}

func listCommits(ctx context.Context, dir, sha, path string, skip, count int) ([]Commit, error) {
	args := []string{"log", "-z", "--format=%H%x1f%an%x1f%at%x1f%s", "--skip=" + strconv.Itoa(skip), "-n", strconv.Itoa(count), sha, "--"}
	if path != "" {
		args = append(args, path)
	}
	out, _, err := gitOutput(ctx, dir, listLimit, args...)
	if err != nil {
		return nil, err
	}
	var commits []Commit
	for line := range strings.SplitSeq(string(out), "\x00") {
		f := strings.SplitN(line, "\x1f", 4)
		if len(f) != 4 {
			continue
		}
		unix, _ := strconv.ParseInt(f[2], 10, 64)
		commits = append(commits, Commit{SHA: f[0], Author: f[1], Time: time.Unix(unix, 0), Subject: f[3]})
	}
	return commits, nil
}
