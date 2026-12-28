package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"
)

const (
	keepRuns    = 200
	repoTimeout = 2 * time.Hour
)

var errRunning = errors.New("a backup is already running")

type Backup struct {
	ctx     context.Context
	store   *Store
	github  *GitHub
	dataDir string
	logDir  string
	// For accounts without their own token. Never saved.
	defaultToken string
	changed      chan struct{} // Schedule was edited

	mu     sync.Mutex
	cancel context.CancelFunc // Non-nil while running
	wg     sync.WaitGroup
}

func NewBackup(ctx context.Context, store *Store, github *GitHub, dataDir, logDir string) *Backup {
	return &Backup{ctx: ctx, store: store, github: github, dataDir: dataDir, logDir: logDir, changed: make(chan struct{}, 1)}
}

// NextRun returns the zero time if the schedule is empty.
func NextRun(schedule string, after time.Time) (time.Time, error) {
	if schedule == "" {
		return time.Time{}, nil
	}
	s, err := cron.ParseStandard(schedule)
	if err != nil {
		return time.Time{}, err
	}
	return s.Next(after), nil
}

func (b *Backup) RunSchedule() {
	for {
		next, err := NextRun(b.store.Get().Schedule, time.Now())
		if err != nil {
			log.Printf("invalid schedule: %v", err)
		}
		var timer <-chan time.Time
		if !next.IsZero() {
			timer = time.After(time.Until(next))
		}
		select {
		case <-timer:
			if err := b.Start("schedule"); err != nil {
				log.Printf("scheduled backup skipped: %v", err)
			}
		case <-b.changed:
		case <-b.ctx.Done():
			return
		}
	}
}

func (b *Backup) ScheduleChanged() {
	select {
	case b.changed <- struct{}{}:
	default:
	}
}

// Start begins a backup in the background.
func (b *Backup) Start(trigger string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		return errRunning
	}
	start := time.Now()
	run := Run{ID: start.Format("20060102-150405.000"), Trigger: trigger, Status: RunRunning, Start: start}
	logFile, err := os.Create(b.LogPath(run.ID))
	if err != nil {
		return err
	}
	var expired []Run
	err = b.store.Update(func(d *Data) error {
		d.Runs = append(d.Runs, run)
		if extra := len(d.Runs) - keepRuns; extra > 0 {
			expired = slices.Clone(d.Runs[:extra])
			d.Runs = d.Runs[extra:]
		}
		return nil
	})
	if err != nil {
		logFile.Close()
		return err
	}
	for _, old := range expired {
		os.Remove(b.LogPath(old.ID))
	}

	ctx, cancel := context.WithCancel(b.ctx)
	b.cancel = cancel
	b.wg.Go(func() {
		defer logFile.Close()
		b.run(ctx, run, &runLog{w: logFile})
		dropCache(b.ctx, b.dataDir, run.Start)
		b.mu.Lock()
		defer b.mu.Unlock()
		cancel()
		b.cancel = nil
		debug.FreeOSMemory()
	})
	return nil
}

func (b *Backup) Stop() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cancel != nil {
		b.cancel()
	}
}

func (b *Backup) Wait() { b.wg.Wait() }

func (b *Backup) LogPath(runID string) string { return filepath.Join(b.logDir, runID+".log") }

func (b *Backup) RepoDir(r Repo) string { return filepath.Join(b.dataDir, r.Owner, r.Name+".git") }

type runLog struct{ w io.Writer }

func (l *runLog) printf(level, format string, args ...any) {
	fmt.Fprintf(l.w, "%s %-5s %s\n", time.Now().Format("2006-01-02 15:04:05"), level, fmt.Sprintf(format, args...))
}
func (l *runLog) Info(format string, args ...any)  { l.printf("INFO", format, args...) }
func (l *runLog) Error(format string, args ...any) { l.printf("ERROR", format, args...) }

func (b *Backup) update(fn func(*Data)) {
	if err := b.store.Update(func(d *Data) error { fn(d); return nil }); err != nil {
		log.Printf("could not save state: %v", err)
	}
}

func (b *Backup) run(ctx context.Context, run Run, out *runLog) {
	save := func() {
		b.update(func(d *Data) {
			for i := range d.Runs {
				if d.Runs[i].ID == run.ID {
					d.Runs[i] = run
				}
			}
		})
	}
	// Left over from clones that were cut off
	os.RemoveAll(b.tmpDir())

	accounts := b.store.Get().Accounts
	for i := range accounts {
		accounts[i].Token = cmp.Or(accounts[i].Token, b.defaultToken)
	}
	if len(accounts) == 0 {
		out.Error("No accounts configured, add one under Settings")
		run.Failed++
	}
	type issueItem struct {
		account Account
		repo    Repo
	}
	var withIssues []issueItem
	done := map[string]bool{}
	succeeded, failed := map[string]bool{}, map[string]bool{}
	fail := func(key string, err error) {
		out.Error("%s: %v", key, err)
		if failed[key] {
			return // Count each repository once
		}
		if succeeded[key] {
			run.OK--
		}
		failed[key] = true
		run.Failed++
		save()
	}
	listed := map[string]bool{} // Accounts whose repositories are known in this run
	for _, account := range accounts {
		if ctx.Err() != nil {
			break
		}
		out.Info("Listing repositories of %s", account.Name)
		repos, err := b.github.ListRepos(ctx, account)
		if err != nil {
			if ctx.Err() == nil {
				out.Error("%s: %v", account.Name, err)
				run.Failed++
				save()
			}
			continue
		}
		items := selectRepos(account, repos)
		out.Info("Found %s", count(len(repos), "repository", "repositories"))
		for _, r := range repos {
			if reason := skipReason(account, r); reason != "" {
				out.Info("%s/%s: skipping, %s", r.Owner.Login, r.Name, reason)
			}
		}
		listed[account.ID] = true
		b.markMissing(account, repos, out)

		for _, item := range items {
			if ctx.Err() != nil {
				break
			}
			if done[item.repo.Key()] {
				continue
			}
			done[item.repo.Key()] = true
			err := b.backupRepo(ctx, account, item, out)
			switch {
			case ctx.Err() != nil:
			case errors.Is(err, errNoWiki):
				out.Info("%s: skipping, no wiki found (normal if it has no pages, otherwise check the token's access)", item.repo.Key())
			case err != nil:
				fail(item.repo.Key(), err)
			default:
				succeeded[item.repo.Key()] = true
				run.OK++
			}
			if (account.Issues || account.PullRequests) && !item.wiki && ctx.Err() == nil {
				withIssues = append(withIssues, issueItem{account, item.repo})
			}
			save()
		}
	}

	// After all repositories, as this may have to wait for GitHub's request limit
	for _, item := range withIssues {
		err := b.backupIssues(ctx, item.account, item.repo, out)
		if ctx.Err() != nil {
			break
		}
		size, issues := b.diskSize(item.repo), b.countIssues(item.repo)
		b.update(func(d *Data) {
			repo := d.Repos[item.repo.Key()]
			repo.Size, repo.Issues = size, issues
			if err != nil && repo.Error == "" {
				repo.Error = "issues: " + err.Error()
			}
			d.Repos[item.repo.Key()] = repo
		})
		if err != nil {
			fail(item.repo.Key(), fmt.Errorf("issues: %w", err))
		}
	}

	if ctx.Err() == nil {
		run.Failed += b.deleteMissing(listed, out)
		b.checkBackups(ctx, fail, out)
	}

	run.End = time.Now()
	switch {
	case ctx.Err() != nil:
		run.Status = RunStopped
	case run.Failed > 0:
		run.Status = RunFailed
	default:
		run.Status = RunOK
	}
	verb := "Finished in"
	if run.Status == RunStopped {
		verb = "Stopped after"
	}
	out.Info("%s %s: %d ok, %d failed", verb, run.End.Sub(run.Start).Round(time.Second), run.OK, run.Failed)
	save()
}

type backupItem struct {
	repo          Repo
	cloneURL      string
	defaultBranch string
	wiki          bool
}

// Also guards the paths these names end up in
var validName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9._-]*$|^\.[A-Za-z0-9_-][A-Za-z0-9._-]*$`)

// skipReason returns why a repository is not backed up, or "".
func skipReason(a Account, r apiRepo) string {
	switch {
	case slices.ContainsFunc(a.Exclude, func(name string) bool { return strings.EqualFold(name, r.Name) }):
		return "excluded in the settings"
	case r.Fork && !a.Forks:
		return "forks are turned off"
	case r.Archived && !a.Archived:
		return "archived repositories are turned off"
	case !validName.MatchString(r.Name) || !validName.MatchString(r.Owner.Login) || strings.HasPrefix(r.Owner.Login, "."):
		return "unsupported name"
	}
	return ""
}

func selectRepos(a Account, repos []apiRepo) []backupItem {
	var items []backupItem
	for _, r := range repos {
		if skipReason(a, r) != "" {
			continue
		}
		repo := Repo{Owner: r.Owner.Login, Name: r.Name, Account: a.ID, Description: r.Description,
			Private: r.Private, Fork: r.Fork, Archived: r.Archived}
		items = append(items, backupItem{repo: repo, cloneURL: r.CloneURL, defaultBranch: r.DefaultBranch})
		if r.HasWiki && a.Wikis {
			repo.Name += ".wiki"
			repo.Description = "Wiki of " + r.Name
			items = append(items, backupItem{repo: repo, cloneURL: strings.TrimSuffix(r.CloneURL, ".git") + ".wiki.git", wiki: true})
		}
	}
	return items
}

// markMissing flags backups whose repository is gone from GitHub.
func (b *Backup) markMissing(a Account, repos []apiRepo, out *runLog) {
	listed := map[string]bool{}
	for _, r := range repos {
		listed[r.Owner.Login+"/"+r.Name] = true
	}
	b.update(func(d *Data) {
		for key, repo := range d.Repos {
			missing := !listed[strings.TrimSuffix(key, ".wiki")]
			if repo.Account != a.ID || repo.Missing == missing && missing == !repo.MissingSince.IsZero() {
				continue
			}
			if missing {
				if _, err := os.Stat(b.RepoDir(repo)); errors.Is(err, fs.ErrNotExist) {
					out.Info("%s: no longer on GitHub and never backed up, removing it from the list", key)
					delete(d.Repos, key)
					continue
				}
				if a.DeleteAfterDays > 0 {
					out.Info("%s: no longer on GitHub, keeping the backup for %s", key, count(a.DeleteAfterDays, "day", "days"))
				} else {
					out.Info("%s: no longer on GitHub, keeping the backup", key)
				}
				repo.MissingSince = time.Now()
			} else {
				repo.MissingSince = time.Time{}
			}
			repo.Missing = missing
			d.Repos[key] = repo
		}
	})
}

// deleteMissing removes backups that were missing for longer than configured
// and returns the number of failures. Backups are only considered if their
// account was listed successfully in this run and still doesn't include them.
func (b *Backup) deleteMissing(listed map[string]bool, out *runLog) (failed int) {
	data := b.store.Get()
	days := map[string]int{} // By account
	for _, a := range data.Accounts {
		if listed[a.ID] {
			days[a.ID] = a.DeleteAfterDays
		}
	}
	for key, repo := range data.Repos {
		wait := days[repo.Account]
		if wait <= 0 || !repo.Missing || repo.MissingSince.IsZero() || repo.MissingSince.After(time.Now().AddDate(0, 0, -wait)) ||
			!validName.MatchString(repo.Owner) || !validName.MatchString(repo.Name) {
			continue
		}
		dir := b.RepoDir(repo)
		if err := cmp.Or(os.RemoveAll(b.IssuesDir(repo)), os.RemoveAll(dir)); err != nil {
			out.Error("%s: could not delete the backup: %v", key, err)
			failed++
			continue
		}
		os.Remove(filepath.Dir(dir)) // Only succeeds if the owner has no other backups
		b.update(func(d *Data) { delete(d.Repos, key) })
		out.Info("%s: deleted the backup, not on GitHub since %s", key, repo.MissingSince.Format("2006-01-02"))
	}
	return failed
}

var errNoWiki = errors.New("no wiki")

// explain adds what to do about git's most common errors.
func explain(err error) error {
	if err == nil {
		return nil
	}
	text := strings.ToLower(err.Error())
	switch {
	case strings.Contains(text, "could not read username"), strings.Contains(text, "authentication failed"):
		return fmt.Errorf("no access, check the account's token (%w)", err)
	case strings.Contains(text, "repository") && strings.Contains(text, "not found"):
		return fmt.Errorf("not found, it was deleted or the token has no access to it (%w)", err)
	}
	return err
}

func count(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func (b *Backup) backupRepo(ctx context.Context, a Account, item backupItem, out *runLog) error {
	ctx, cancel := context.WithTimeout(ctx, repoTimeout)
	defer cancel()
	repo := item.repo
	_, statErr := os.Stat(b.RepoDir(repo))
	err := explain(b.mirror(ctx, a, item, out))
	if errors.Is(err, errNoWiki) || errors.Is(ctx.Err(), context.Canceled) {
		return err
	}
	if err == nil {
		err = saveMetadata(ctx, b.RepoDir(repo), repo, out)
	}
	size := b.diskSize(repo)
	b.update(func(d *Data) {
		old := d.Repos[repo.Key()]
		repo.LastSuccess, repo.LastCheck, repo.Issues, repo.Size = old.LastSuccess, old.LastCheck, old.Issues, size
		if err != nil {
			repo.Error = err.Error()
		} else {
			repo.LastSuccess = time.Now()
			if statErr != nil { // git verifies everything it downloads
				repo.LastCheck = repo.LastSuccess
			}
		}
		d.Repos[repo.Key()] = repo
	})
	return err
}

func (b *Backup) tmpDir() string { return filepath.Join(b.dataDir, ".tmp") }

func (b *Backup) mirror(ctx context.Context, a Account, item backupItem, out *runLog) error {
	refs := a.Refs
	if item.defaultBranch == "" { // Unknown for wikis, which only have one branch anyway
		refs = RefsAll
	}
	dir := b.RepoDir(item.repo)
	if _, err := os.Stat(dir); err == nil {
		return fetch(ctx, dir, refs, a.Token, item, out)
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}

	out.Info("%s: cloning", item.repo.Key())
	// Cloned elsewhere first so that a partial clone never looks like a backup
	tmp := filepath.Join(b.tmpDir(), item.repo.Owner, item.repo.Name+".git")
	if err := os.MkdirAll(filepath.Dir(tmp), 0o755); err != nil {
		return err
	}
	if refs == RefsAll {
		var output bytes.Buffer
		err := runGit(ctx, "", a.Token, item.cloneURL, &runLog{w: &output}, "clone", "--quiet", "--mirror", "--", item.cloneURL, tmp)
		if err != nil && item.wiki && strings.Contains(strings.ToLower(err.Error()), "not found") {
			return errNoWiki // Common, so git's alarming messages are left out
		}
		if strings.Contains(output.String(), "cloned an empty repository") {
			out.Info("%s: repository is empty", item.repo.Key())
			output.Reset()
		}
		out.w.Write(output.Bytes())
		if err != nil {
			return err
		}
	} else {
		if err := runGit(ctx, "", "", "", out, "init", "--quiet", "--bare", "--", tmp); err != nil {
			return err
		}
		if err := runGit(ctx, tmp, "", "", out, "config", "remote.origin.url", item.cloneURL); err != nil {
			return err
		}
		if err := fetch(ctx, tmp, refs, a.Token, item, out); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return err
	}
	return os.Rename(tmp, dir)
}

// fetch updates an existing backup so that it contains exactly the wanted refs.
func fetch(ctx context.Context, dir, refs, token string, item backupItem, out *runLog) error {
	head := "refs/heads/" + item.defaultBranch
	specs := []string{"+refs/*:refs/*", "^" + ownRefs + "*"}
	wanted := func(string) bool { return true }
	switch refs {
	case RefsBranches:
		specs = []string{"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*"}
		wanted = func(ref string) bool {
			return strings.HasPrefix(ref, "refs/heads/") || strings.HasPrefix(ref, "refs/tags/")
		}
	case RefsDefault:
		// git adds the tags that belong to the branch by itself
		specs = []string{"+" + head + ":" + head}
		wanted = func(ref string) bool { return ref == head || strings.HasPrefix(ref, "refs/tags/") }
	}
	current, _ := gitCmd(ctx, dir, "config", "--get-all", "remote.origin.fetch").Output()
	if !slices.Equal(strings.Fields(string(current)), specs) {
		for i, spec := range specs {
			action := "--add"
			if i == 0 {
				action = "--replace-all"
			}
			if err := runGit(ctx, dir, "", "", out, "config", action, "remote.origin.fetch", spec); err != nil {
				return err
			}
		}
	}

	existing, err := allRefs(ctx, dir)
	if err != nil {
		return err
	}
	oldBranch, err := rememberHead(ctx, dir, out)
	if err != nil {
		return err
	}
	var output bytes.Buffer
	if err := runGit(ctx, dir, token, item.cloneURL, &runLog{w: &output}, "fetch", "--prune", "origin"); err != nil {
		if len(existing) == 0 && strings.Contains(err.Error(), "couldn't find remote ref") {
			out.Info("%s: repository is empty", item.repo.Key())
			return nil
		}
		out.w.Write(output.Bytes())
		return err
	}
	if output.Len() == 0 {
		out.Info("%s: no changes", item.repo.Key())
	} else if len(existing) > 0 { // Otherwise it was just cloned
		out.Info("%s: updated", item.repo.Key())
		out.w.Write(output.Bytes())
	}
	// Fetching doesn't follow a changed default branch
	if item.defaultBranch != "" && gitCmd(ctx, dir, "show-ref", "--verify", "--quiet", head).Run() == nil {
		if err := runGit(ctx, dir, "", "", out, "symbolic-ref", "HEAD", head); err != nil {
			return err
		}
	}

	branches := []string{"HEAD"}
	if oldBranch != "" && wanted(oldBranch) {
		branches = append(branches, oldBranch)
	}
	if err := keepOverwritten(ctx, dir, item.repo.Key(), oldBranch, branches, out); err != nil {
		return err
	}

	// Left over from before the setting or the default branch changed
	if existing, err = allRefs(ctx, dir); err != nil {
		return err
	}
	var deletions []string
	for _, ref := range existing {
		if !wanted(ref) && !strings.HasPrefix(ref, ownRefs) {
			deletions = append(deletions, "delete "+ref+"\n")
		}
	}
	if len(deletions) == 0 {
		return nil
	}
	out.Info("%s: removing branches and pull requests that are not backed up anymore: %d", item.repo.Key(), len(deletions))
	cmd := gitCmd(ctx, dir, "update-ref", "--stdin")
	cmd.Stdin = strings.NewReader(strings.Join(deletions, ""))
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git update-ref: %s", strings.TrimSpace(string(output)))
	}
	return runGit(ctx, dir, "", "", out, "gc", "--quiet", "--prune=now")
}

func allRefs(ctx context.Context, dir string) ([]string, error) {
	out, err := gitCmd(ctx, dir, "for-each-ref", "--format=%(refname)").Output()
	return strings.Fields(string(out)), err
}

// runGit logs git's output. If it fails, the last line is returned as the error
// instead of being logged.
func runGit(ctx context.Context, dir, token, cloneURL string, out *runLog, args ...string) error {
	cmd := gitCmd(ctx, dir, args...)
	withToken(cmd, cloneURL, token)
	output, err := cmd.CombinedOutput()
	last := ""
	scanner := bufio.NewScanner(strings.NewReader(string(output)))
	for scanner.Scan() {
		// "From <URL>" only repeats what is known
		if line := strings.TrimSpace(scanner.Text()); line != "" && !strings.HasPrefix(line, "From ") {
			if last != "" {
				out.Info("  %s", last)
			}
			last = line
		}
	}
	if err == nil && last != "" {
		out.Info("  %s", last)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fmt.Errorf("timed out after %s", repoTimeout)
	case last != "":
		return errors.New(last)
	}
	return err
}

func dirSize(dir string) (size int64) {
	filepath.WalkDir(dir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return nil
		}
		if info, err := entry.Info(); err == nil {
			size += info.Size()
		}
		return nil
	})
	return size
}
