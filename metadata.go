package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Each backup describes itself in the files git already has for that: the
// description file and the config, both also read by cgit and gitweb.

func saveMetadata(ctx context.Context, dir string, r Repo, out *runLog) error {
	current := readConfig(ctx, dir)
	for _, setting := range [][2]string{
		{"gitweb.owner", r.Owner},
		{"gittori.private", strconv.FormatBool(r.Private)},
		{"gittori.fork", strconv.FormatBool(r.Fork)},
		{"gittori.archived", strconv.FormatBool(r.Archived)},
	} {
		if current[setting[0]] != setting[1] {
			if err := runGit(ctx, dir, "", "", out, "config", "--replace-all", setting[0], setting[1]); err != nil {
				return err
			}
		}
	}
	// Always written, because its date also tells when the last backup was
	description := strings.Join(strings.Fields(r.Description), " ") + "\n"
	return os.WriteFile(filepath.Join(dir, "description"), []byte(description), 0o644)
}

func readConfig(ctx context.Context, dir string) map[string]string {
	values := map[string]string{}
	out, _ := gitCmd(ctx, dir, "config", "--local", "--get-regexp", `^(gitweb|gittori)\.`).Output()
	for line := range strings.Lines(string(out)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		values[key] = value
	}
	return values
}

// RestoreRepos lists the backups on disk again after the settings file was
// lost. They belong to no account until a run finds them on GitHub, so they
// are never deleted automatically before that.
func (b *Backup) RestoreRepos() {
	if len(b.store.Get().Repos) > 0 {
		return
	}
	dirs, _ := filepath.Glob(filepath.Join(b.dataDir, "*", "*.git"))
	repos := map[string]Repo{}
	for _, dir := range dirs {
		r := Repo{Owner: filepath.Base(filepath.Dir(dir)), Name: strings.TrimSuffix(filepath.Base(dir), ".git")}
		if _, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil ||
			!validName.MatchString(r.Name) || !validName.MatchString(r.Owner) || strings.HasPrefix(r.Owner, ".") {
			continue
		}
		path := filepath.Join(dir, "description")
		if raw, err := os.ReadFile(path); err == nil && !strings.HasPrefix(string(raw), "Unnamed repository") {
			r.Description = strings.TrimSpace(string(raw))
		}
		if info, err := os.Stat(path); err == nil {
			r.LastSuccess = info.ModTime()
		}
		config := readConfig(b.ctx, dir)
		r.Private = config["gittori.private"] == "true"
		r.Fork = config["gittori.fork"] == "true"
		r.Archived = config["gittori.archived"] == "true"
		r.Size, r.Issues = b.diskSize(r), b.countIssues(r)
		repos[r.Key()] = r
	}
	if len(repos) > 0 {
		log.Printf("found %d existing backups", len(repos))
		b.update(func(d *Data) { d.Repos = repos })
	}
}
