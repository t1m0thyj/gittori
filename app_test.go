package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const testToken = "ghp_secret"

type fixture struct {
	t        *testing.T
	upstream string
	repos    map[string][]map[string]any // API path -> repositories
	store    *Store
	backup   *Backup
	web      http.Handler
	handle   http.HandlerFunc // For /repos/
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	root := t.TempDir()
	f := &fixture{t: t, upstream: filepath.Join(root, "upstream"), repos: map[string][]map[string]any{}}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/user", "/users/me":
			if r.URL.Path == "/user" && r.Header.Get("Authorization") != "Bearer "+testToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"login":"me","type":"User"}`)
			return
		case "/users/org":
			fmt.Fprint(w, `{"login":"org","type":"Organization"}`)
			return
		}
		if f.handle != nil && strings.HasPrefix(r.URL.Path, "/repos/") {
			f.handle(w, r)
			return
		}
		repos, ok := f.repos[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"message":"Not Found"}`)
			return
		}
		// One repository per page
		page := 0
		fmt.Sscan(r.FormValue("page"), &page)
		if page+1 < len(repos) {
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?page=%d>; rel="next"`, r.Host, r.URL.Path, page+1))
		}
		json.NewEncoder(w).Encode(repos[min(page, len(repos)):min(page+1, len(repos))])
	}))
	t.Cleanup(api.Close)

	f.git("", "init", "-q", "-b", "main", f.upstream)
	f.write("README.md", "# hello <script>alert(1)</script>\n")
	f.write("src/dir/main.go", "package main\n")
	f.write("logo.png", "\x89PNG\x00")
	f.write("page.html", "<script>alert(2)</script>")
	f.commit("first <b>commit</b>")

	var err error
	if f.store, err = OpenStore(filepath.Join(root, "config", "gittori.json")); err != nil {
		t.Fatal(err)
	}
	data, logs := filepath.Join(root, "data"), filepath.Join(root, "logs")
	os.MkdirAll(data, 0o755)
	os.MkdirAll(logs, 0o755)
	f.backup = NewBackup(t.Context(), f.store, NewGitHub(api.URL), data, logs)
	f.web = NewWeb(f.store, f.backup, "pw")
	return f
}

func (f *fixture) git(dir string, args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "core.autocrlf=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) write(name, content string) {
	path := filepath.Join(f.upstream, name)
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) commit(message string) {
	f.git(f.upstream, "add", ".")
	f.git(f.upstream, "commit", "-q", "-m", message)
}

func (f *fixture) repo(owner, name string, extra ...string) map[string]any {
	r := map[string]any{"name": name, "clone_url": f.upstream, "default_branch": "main", "owner": map[string]any{"login": owner}}
	for _, flag := range extra {
		r[flag] = true
	}
	return r
}

func (f *fixture) accounts(accounts ...Account) {
	f.store.Update(func(d *Data) error { d.Accounts = accounts; return nil })
}

func (f *fixture) run() Run {
	f.t.Helper()
	if err := f.backup.Start("test"); err != nil {
		f.t.Fatal(err)
	}
	f.backup.Wait()
	runs := f.store.Get().Runs
	return runs[len(runs)-1]
}

func (f *fixture) log(run Run) string {
	raw, _ := os.ReadFile(f.backup.LogPath(run.ID))
	return string(raw)
}

func (f *fixture) request(method, target string, form url.Values, headers ...string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	r.SetBasicAuth("x", "pw")
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for i := 0; i < len(headers); i += 2 {
		r.Header.Set(headers[i], headers[i+1])
	}
	w := httptest.NewRecorder()
	f.web.ServeHTTP(w, r)
	return w
}

func (f *fixture) keys() []string {
	var keys []string
	for key := range f.store.Get().Repos {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

func TestSelectsReposPerAccount(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a", "private"), f.repo("me", "forked", "fork"),
		f.repo("me", "old", "archived"), f.repo("me", "Skip"), f.repo("me", "../evil"), f.repo("me", "..")}
	f.repos["/orgs/org/repos"] = []map[string]any{f.repo("org", "b"), f.repo("org", "b2", "fork")}
	f.repos["/orgs/org/teams/devs/repos"] = []map[string]any{f.repo("org", "b"), f.repo("org", "c")}
	f.accounts(
		Account{ID: "1", Name: "me", Token: testToken, Archived: true, Exclude: []string{"skip"}},
		Account{ID: "2", Name: "org", Forks: true},
		Account{ID: "3", Name: "org/devs"},
	)
	run := f.run()
	if run.Status != RunOK || run.OK != 5 {
		t.Fatalf("got %+v\n%s", run, f.log(run))
	}
	if got, want := f.keys(), []string{"me/a", "me/old", "org/b", "org/b2", "org/c"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestUpdatesFollowUpstream(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.git(f.upstream, "branch", "gone")
	repo := f.repo("me", "a")
	f.repos["/user/repos"] = []map[string]any{repo}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()

	f.git(f.upstream, "branch", "-D", "gone")
	f.git(f.upstream, "branch", "-m", "main", "trunk")
	f.write("new.txt", "new")
	f.commit("second")
	repo["default_branch"] = "trunk"
	if run := f.run(); run.Status != RunOK {
		t.Fatal(f.log(run))
	}
	dir := f.backup.RepoDir(f.store.Get().Repos["me/a"])
	if got, want := f.git(dir, "rev-parse", "HEAD"), f.git(f.upstream, "rev-parse", "trunk"); got != want {
		t.Errorf("HEAD is %s, want %s", got, want)
	}
	if got := f.git(dir, "for-each-ref", "--format=%(refname)", "refs/heads", "refs/tags", keptRefs); got != "refs/heads/trunk" {
		t.Errorf("refs: %s", got)
	}
}

func TestFailuresKeepBackups(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a, b := f.repo("me", "a"), f.repo("me", "b")
	f.repos["/user/repos"] = []map[string]any{a, b}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()
	before := f.store.Get().Repos["me/a"]

	// Deleted on GitHub
	f.repos["/user/repos"] = []map[string]any{b}
	f.run()
	if got := f.store.Get().Repos["me/a"]; !got.Missing || got.LastSuccess != before.LastSuccess {
		t.Errorf("deleted upstream: %+v", got)
	}
	// Listing fails
	delete(f.repos, "/user/repos")
	if run := f.run(); run.Status != RunFailed || !strings.Contains(f.log(run), "ERROR me: not found on GitHub") {
		t.Errorf("listing: %+v\n%s", run, f.log(run))
	}
	if f.store.Get().Repos["me/b"].Missing {
		t.Error("failed listing marked repositories as missing")
	}
	// Fetching fails
	f.repos["/user/repos"] = []map[string]any{a, b}
	os.Rename(f.upstream, f.upstream+"-moved")
	run := f.run()
	got := f.store.Get().Repos["me/a"]
	if run.Failed != 2 || got.Error == "" || got.Missing || !got.LastSuccess.Equal(before.LastSuccess) {
		t.Errorf("fetch: %+v %+v", run, got)
	}
	if _, err := os.Stat(filepath.Join(f.backup.RepoDir(got), "HEAD")); err != nil {
		t.Error(err)
	}
}

func TestTokenStaysPrivate(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a")}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	run := f.run()
	check := func(where string, content []byte) {
		if bytes.Contains(content, []byte(testToken)) {
			t.Errorf("token found in %s", where)
		}
	}
	check("log", []byte(f.log(run)))
	check("settings page", f.request("GET", "/settings", nil).Body.Bytes())
	filepath.WalkDir(f.backup.dataDir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(path)
			check(path, raw)
		}
		return nil
	})

	fill := func(host string) string {
		cmd := gitCmd(context.Background(), "", "credential", "fill")
		withToken(cmd, "https://github.com/me/a.git", testToken)
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + host + "\n\n")
		out, _ := cmd.Output()
		check("git arguments", []byte(strings.Join(cmd.Args, " ")))
		return string(out)
	}
	if out := fill("github.com"); !strings.Contains(out, "password="+testToken) {
		t.Errorf("git did not get the token: %s", out)
	}
	if out := fill("example.com"); strings.Contains(out, testToken) {
		t.Error("token was offered to another host")
	}
}

func TestAccessControl(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, target := range []string{"/", "/settings", "/r/me/a", "/static/style.css"} {
		w := httptest.NewRecorder()
		f.web.ServeHTTP(w, httptest.NewRequest("GET", target, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s without password: %d", target, w.Code)
		}
	}
	w := httptest.NewRecorder()
	f.web.ServeHTTP(w, httptest.NewRequest("GET", "/healthz", nil))
	if w.Code != http.StatusOK {
		t.Errorf("healthz: %d", w.Code)
	}
	if w := f.request("POST", "http://nas:8181/run", nil, "Origin", "http://evil.example"); w.Code != http.StatusForbidden {
		t.Errorf("cross-site POST: %d", w.Code)
	}
	if w := f.request("POST", "http://nas:8181/settings/schedule", url.Values{"schedule": {""}}, "Origin", "http://nas:8181"); w.Code != http.StatusSeeOther {
		t.Errorf("same-site POST: %d", w.Code)
	}
}

func TestSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	post := func(path string, form url.Values, want int) string {
		t.Helper()
		w := f.request("POST", path, form)
		if w.Code != want {
			t.Fatalf("%s %v: got %d, want %d", path, form, w.Code, want)
		}
		return w.Body.String()
	}
	if body := post("/settings/schedule", url.Values{"schedule": {"nonsense"}}, 400); !strings.Contains(body, `value="nonsense"`) {
		t.Error("submitted schedule was lost")
	}
	post("/settings/schedule", url.Values{"schedule": {"30 4 * * *"}}, 303)
	post("/settings/account", url.Values{"name": {"me"}, "token": {testToken}, "exclude": {"a, b"}, "forks": {"on"}}, 303)
	post("/settings/account", url.Values{"name": {"org/devs"}}, 303)
	post("/settings/account", url.Values{"name": {"ME"}}, 400)
	if body := post("/settings/account", url.Values{"name": {"a/b/c"}}, 400); !strings.Contains(body, `value="a/b/c"`) {
		t.Error("submitted account was lost")
	}
	if body := f.request("GET", "/settings", nil).Body.String(); strings.Contains(body, "<details class=\"panel account\" open") || !strings.Contains(body, "includes forks · 2 skipped") {
		t.Error("accounts are not collapsed to a summary")
	}
	d := f.store.Get()
	if d.Schedule != "30 4 * * *" || len(d.Accounts) != 2 || !slices.Equal(d.Accounts[0].Exclude, []string{"a", "b"}) {
		t.Fatalf("%+v", d)
	}
	post("/settings/account", url.Values{"id": {d.Accounts[0].ID}, "name": {"me"}, "wikis": {"on"}}, 303)
	if a := f.store.Get().Accounts[0]; a.Token != testToken || a.Forks || !a.Wikis {
		t.Errorf("after edit: %+v", a)
	}
	post("/settings/account/delete", url.Values{"id": {d.Accounts[0].ID}}, 303)
	devs := func(delete, days string) url.Values {
		return url.Values{"id": {d.Accounts[1].ID}, "name": {"org/devs"}, "delete": {delete}, "days": {days}}
	}
	deleteAfter := func() int { return f.store.Get().Accounts[0].DeleteAfterDays }
	for _, days := range []string{"", "0", "-1", "x", "99999999999"} {
		if body := post("/settings/account", devs("on", days), 400); strings.Count(body, "<details class=\"panel account\" open") != 1 {
			t.Error("account with the error is not open")
		}
	}
	post("/settings/account", devs("on", "45"), 303)
	if deleteAfter() != 45 || !strings.Contains(f.request("GET", "/settings", nil).Body.String(), `value="45"`) {
		t.Errorf("delete after %d days", deleteAfter())
	}
	post("/settings/account", devs("", "45"), 303)
	if deleteAfter() != 0 {
		t.Errorf("delete after %d days, want never", deleteAfter())
	}
	for _, accent := range []string{"", "red", "#123456"} {
		post("/settings/appearance", url.Values{"accent": {accent}}, 400)
	}
	css := func() string { return f.request("GET", "/accent.css", nil).Body.String() }
	linked := func() bool {
		return strings.Contains(f.request("GET", "/", nil).Body.String(), `href="/accent.css"`)
	}
	if css() != "" || linked() {
		t.Error("custom accent without a setting")
	}
	for accent, text := range map[string]string{"#d99a00": "#000", "#2563eb": "#fff"} {
		post("/settings/appearance", url.Values{"accent": {accent}}, 303)
		if got := css(); !linked() || !strings.Contains(got, "--fill: "+accent+"; --on-accent: "+text) {
			t.Errorf("accent %s: %s", accent, got)
		}
	}
	post("/settings/appearance", url.Values{"theme": {"blue"}}, 400)
	post("/settings/appearance", url.Values{"accent": {"#2563eb"}}, 303)
	post("/settings/appearance", url.Values{"theme": {"dark"}}, 303)
	if body := f.request("GET", "/settings", nil).Body.String(); !strings.Contains(body, `data-default="dark"`) || !linked() ||
		!strings.Contains(body, `value="dark" aria-pressed="true"`) {
		t.Error("theme was not applied, or changed the accent")
	}
	post("/settings/appearance", url.Values{"accent": {defaultAccent}}, 303)
	if got := f.store.Get().Theme; got != "dark" {
		t.Errorf("accent changed the theme to %q", got)
	}
	if css() != "" || linked() {
		t.Error("accent was not reset")
	}
	reopened, err := OpenStore(f.store.path)
	if err != nil || len(reopened.Get().Accounts) != 1 {
		t.Errorf("reopened: %v %+v", err, reopened)
	}
}

func TestBrowse(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.git(f.upstream, "tag", "v1")
	f.write("later.txt", "later")
	f.commit("second")
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a")}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()
	sha := f.git(f.upstream, "rev-parse", "v1")

	for _, c := range []struct {
		target     string
		code       int
		want, deny string
	}{
		{"/", 200, "/r/me/a", ""},
		{"/r/me/a", 200, "later.txt", "<b>commit"},
		{"/r/me/a?ref=refs/tags/v1", 200, "README.md", "later.txt"},
		{"/r/me/a?path=src/dir", 200, "main.go", ""},
		{"/r/me/a?path=README.md", 200, "&lt;script&gt;alert", "<script>alert"},
		{"/r/me/a?path=logo.png", 200, "<img", ""},
		{"/r/me/a?path=nope", 404, "", ""},
		{"/r/me/a?path=../../x", 404, "", ""},
		{"/r/me/a?ref=--output=x", 404, "", ""},
		{"/r/me/a?ref=" + sha, 404, "", ""},
		{"/r/me/nope", 404, "", ""},
		{"/r/me/..%2f..%2fconfig", 404, "", ""},
		{"/r/me/a/commits", 200, "&lt;b&gt;commit", "<b>commit"},
		{"/r/me/a/commits?path=later.txt", 200, "second", "first"},
		{"/r/me/a/commit/" + sha, 200, "alert(1)", "<script>"},
		{"/r/me/a/commit/" + sha, 200, `<span class="add">&#43;package main`, `class="add">&#43;&#43;&#43;`},
		{"/r/me/a/commit/HEAD", 404, "", ""},
		{"/run/nope", 404, "", ""},
	} {
		w := f.request("GET", c.target, nil)
		body := w.Body.String()
		if w.Code != c.code || !strings.Contains(body, c.want) || c.deny != "" && strings.Contains(body, c.deny) {
			t.Errorf("%s: %d\n%s", c.target, w.Code, body)
		}
	}
	const highlighter = "/static/highlight-11.13.0/highlight.min.js"
	if body := f.request("GET", "/r/me/a?path=src/dir/main.go", nil).Body.String(); !strings.Contains(body, highlighter) || !strings.Contains(body, `data-lang="go"`) {
		t.Errorf("file page: %s", body)
	}
	if body := f.request("GET", "/r/me/a", nil).Body.String(); strings.Contains(body, "/static/highlight") {
		t.Error("highlighter loaded on a page without code")
	}
	if w := f.request("GET", highlighter, nil); w.Code != 200 || !strings.Contains(w.Header().Get("Cache-Control"), "immutable") {
		t.Errorf("highlighter: %d %v", w.Code, w.Header())
	}
	raw := f.request("GET", "/r/me/a/raw?path=page.html", nil)
	if raw.Body.String() != "<script>alert(2)</script>" || !strings.HasPrefix(raw.Header().Get("Content-Disposition"), "attachment") {
		t.Errorf("raw: %v %q", raw.Header(), raw.Body)
	}
	if zip := f.request("GET", "/r/me/a/zip", nil); !strings.HasPrefix(zip.Body.String(), "PK") {
		t.Error("zip is not a zip")
	}
	if id := f.store.Get().Runs[0].ID; !strings.Contains(f.request("GET", "/logs", nil).Body.String(), "/run/"+id) {
		t.Error("run is not listed under logs")
	}
	if log := f.request("GET", "/run/"+f.store.Get().Runs[0].ID, nil); !strings.Contains(log.Body.String(), "me/a: cloning") {
		t.Errorf("log page: %s", log.Body)
	}
}

func TestEmptyRepoAndRestart(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	empty := f.repo("me", "empty")
	empty["clone_url"] = filepath.Join(t.TempDir(), "empty")
	f.git("", "init", "-q", empty["clone_url"].(string))
	f.repos["/user/repos"] = []map[string]any{empty}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()
	if run := f.run(); run.Status != RunOK {
		t.Error(f.log(run))
	}
	if w := f.request("GET", "/r/me/empty", nil); w.Code != 200 || !strings.Contains(w.Body.String(), "no branches or tags") {
		t.Errorf("empty: %d", w.Code)
	}
	f.store.Update(func(d *Data) error { d.Runs[0].Status = RunRunning; return nil })
	if s, err := OpenStore(f.store.path); err != nil || s.Get().Runs[0].Status != RunStopped {
		t.Error("interrupted run still shown as running")
	}
}

func TestScheduleStartsRuns(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.store.Update(func(d *Data) error { d.Schedule = ""; return nil })
	go f.backup.RunSchedule()
	time.Sleep(50 * time.Millisecond)
	f.store.Update(func(d *Data) error { d.Schedule = "@every 1s"; return nil })
	f.backup.ScheduleChanged()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if runs := f.store.Get().Runs; len(runs) > 0 && runs[0].Status != RunRunning {
			f.store.Update(func(d *Data) error { d.Schedule = ""; return nil })
			f.backup.ScheduleChanged()
			f.backup.Wait()
			return
		}
	}
	t.Error("nothing ran")
}

func TestDashboardFilters(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.store.Update(func(d *Data) error {
		for _, r := range []Repo{{Name: "plain"}, {Name: "secret", Private: true}, {Name: "forked", Fork: true}, {Name: "old", Private: true, Archived: true}} {
			r.Owner = "me"
			d.Repos[r.Key()] = r
		}
		return nil
	})
	for query, want := range map[string]string{
		"": "forked plain secret",
		"filter=1&private=on&forks=on&archived=on": "forked old plain secret",
		"filter=1":                        "plain",
		"filter=1&private=on":             "plain secret",
		"filter=1&private=on&archived=on": "old plain secret",
		"filter=1&forks=on":               "forked plain",
		"filter=1&forks=on&q=fork":        "forked",
		"q=nope":                          "",
	} {
		body := f.request("GET", "/?"+query, nil).Body.String()
		var got []string
		for _, name := range []string{"forked", "old", "plain", "secret"} {
			if strings.Contains(body, "/r/me/"+name+`"`) {
				got = append(got, name)
			}
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%q: got %v, want %s", query, got, want)
		}
	}
	body := f.request("GET", "/?filter=1&forks=on", nil).Body.String()
	if !strings.Contains(body, `name="forks" checked`) || strings.Contains(body, `name="private" checked`) {
		t.Error("chosen filter is not kept")
	}
	if body := f.request("GET", "/", nil).Body.String(); !strings.Contains(body, "Showing 3 of 4") || strings.Contains(body, "Clear filters") {
		t.Error("hidden archived repositories are not mentioned")
	}
	f.store.Update(func(d *Data) error {
		r := d.Repos["me/old"]
		r.Error = "broken"
		d.Repos["me/old"] = r
		return nil
	})
	if body := f.request("GET", "/", nil).Body.String(); !strings.Contains(body, `/r/me/old"`) {
		t.Error("failing archived repository is hidden")
	}
}

func TestBackupHealth(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	for _, c := range []struct {
		runs []string
		want int
	}{
		{nil, 200},
		{[]string{RunFailed, RunOK}, 200},
		{[]string{RunOK, RunFailed}, 503},
		{[]string{RunOK, RunFailed, RunStopped, RunRunning}, 503},
		{[]string{RunOK, RunRunning}, 200},
	} {
		f.store.Update(func(d *Data) error {
			d.Runs = nil
			for _, status := range c.runs {
				d.Runs = append(d.Runs, Run{Status: status})
			}
			return nil
		})
		// Without a password, like the container's health check
		w := httptest.NewRecorder()
		f.web.ServeHTTP(w, httptest.NewRequest("GET", "/healthz/backup", nil))
		if w.Code != c.want {
			t.Errorf("%v: got %d, want %d", c.runs, w.Code, c.want)
		}
	}
}

func TestDeletesMissingRepos(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	a, b := f.repo("gone", "a"), f.repo("me", "b")
	f.repos["/user/repos"] = []map[string]any{a, b}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()
	dir := f.backup.RepoDir(f.store.Get().Repos["gone/a"])
	exists := func() bool { _, err := os.Stat(dir); return err == nil }
	age := func(days int) {
		f.store.Update(func(d *Data) error {
			r := d.Repos["gone/a"]
			r.MissingSince = time.Now().AddDate(0, 0, -days)
			d.Repos["gone/a"] = r
			return nil
		})
	}

	f.repos["/user/repos"] = []map[string]any{b}
	f.run()
	age(1000)
	if f.run(); !exists() {
		t.Fatal("deleted although the setting is off")
	}
	// The setting used to be shared by all accounts, and is another account's here
	f.accounts(Account{ID: "1", Name: "me", Token: testToken}, Account{ID: "2", Name: "org/devs", DeleteAfterDays: 30})
	if f.run(); !exists() {
		t.Fatal("deleted because of another account's setting")
	}
	f.store.Update(func(d *Data) error { d.Accounts, d.OldDeleteAfterDays = d.Accounts[:1], 30; return nil })
	reopened, err := OpenStore(f.store.path)
	if err != nil || reopened.Get().Accounts[0].DeleteAfterDays != 30 || reopened.Get().OldDeleteAfterDays != 0 {
		t.Fatalf("old setting not moved: %v %+v", err, reopened.Get().Accounts)
	}
	f.accounts(reopened.Get().Accounts...)
	age(29)
	if f.run(); !exists() {
		t.Fatal("deleted too early")
	}
	age(31)
	delete(f.repos, "/user/repos")
	if f.run(); !exists() {
		t.Fatal("deleted although GitHub could not be listed")
	}
	// Back on GitHub, then gone again: the waiting period starts over
	f.repos["/user/repos"] = []map[string]any{a, b}
	f.run()
	f.repos["/user/repos"] = []map[string]any{b}
	if f.run(); !exists() {
		t.Fatal("waiting period did not start over")
	}
	age(31)
	run := f.run()
	if exists() || !slices.Equal(f.keys(), []string{"me/b"}) || run.Status != RunOK {
		t.Errorf("not deleted: %v\n%s", f.keys(), f.log(run))
	}
	if _, err := os.Stat(f.backup.RepoDir(f.store.Get().Repos["me/b"])); err != nil {
		t.Error("deleted the wrong backup")
	}
}

func TestRefSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.git(f.upstream, "tag", "v1")
	f.git(f.upstream, "checkout", "-q", "-b", "feature")
	f.write("feature.txt", "x")
	f.commit("feature")
	f.git(f.upstream, "tag", "feature-tag")
	f.git(f.upstream, "update-ref", "refs/pull/1/head", "feature")
	f.git(f.upstream, "checkout", "-q", "main")
	empty := f.repo("me", "empty")
	empty["clone_url"] = filepath.Join(t.TempDir(), "empty")
	f.git("", "init", "-q", empty["clone_url"].(string))
	a := f.repo("me", "a")
	f.repos["/user/repos"] = []map[string]any{a, empty}

	check := func(refs, want string) {
		t.Helper()
		f.accounts(Account{ID: "1", Name: "me", Token: testToken, Refs: refs})
		run := f.run()
		dir := f.backup.RepoDir(f.store.Get().Repos["me/a"])
		if got := strings.Join(strings.Fields(f.git(dir, "for-each-ref", "--format=%(refname:lstrip=1)", "refs/heads", "refs/tags", "refs/pull", keptRefs)), " "); run.Status != RunOK || got != want {
			t.Errorf("%q: got %s, want %s\n%s", refs, got, want, f.log(run))
		}
		if got := f.git(dir, "symbolic-ref", "HEAD"); got != "refs/heads/"+a["default_branch"].(string) {
			t.Errorf("%q: HEAD is %s", refs, got)
		}
	}
	// New backup, then switching back and forth
	check(RefsDefault, "heads/main tags/v1")
	check(RefsBranches, "heads/feature heads/main tags/feature-tag tags/v1")
	check(RefsAll, "heads/feature heads/main pull/1/head tags/feature-tag tags/v1")
	check(RefsBranches, "heads/feature heads/main tags/feature-tag tags/v1")
	check(RefsDefault, "heads/main tags/feature-tag tags/v1")
	a["default_branch"] = "feature"
	check(RefsDefault, "heads/feature tags/feature-tag tags/v1")

	f.request("POST", "/settings/account", url.Values{"id": {"1"}, "name": {"me"}, "refs": {"branches"}})
	if got := f.store.Get().Accounts[0].Refs; got != RefsBranches {
		t.Errorf("saved %q", got)
	}
}

func TestMetadataSurvivesLostSettings(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	kept, gone := f.repo("me", "kept", "private", "archived"), f.repo("me", "gone", "fork")
	kept["description"] = "Line one\nline two"
	f.repos["/user/repos"] = []map[string]any{kept, gone}
	account := Account{ID: "1", Name: "me", Token: testToken, Forks: true, Archived: true}
	f.accounts(account)
	if run := f.run(); run.Status != RunOK {
		t.Fatal(f.log(run))
	}
	dir := f.backup.RepoDir(Repo{Owner: "me", Name: "kept"})
	if raw, _ := os.ReadFile(filepath.Join(dir, "description")); string(raw) != "Line one line two\n" {
		t.Errorf("description: %q", raw)
	}
	if owner := f.git(dir, "config", "gitweb.owner"); owner != "me" {
		t.Errorf("owner: %q", owner)
	}

	before := f.store.Get().Repos
	os.MkdirAll(filepath.Join(f.backup.dataDir, "me", "not-a-repo.git"), 0o755)
	os.MkdirAll(filepath.Join(f.backup.tmpDir(), "partial.git"), 0o755)
	os.WriteFile(filepath.Join(f.backup.tmpDir(), "partial.git", "HEAD"), nil, 0o644)
	f.store.Update(func(d *Data) error { *d = Data{Repos: map[string]Repo{}}; return nil })
	f.backup.RestoreRepos()
	after := f.store.Get().Repos
	if len(after) != 2 {
		t.Fatalf("restored %v", f.keys())
	}
	for key, r := range after {
		b := before[key]
		if r.Private != b.Private || r.Fork != b.Fork || r.Archived != b.Archived || r.Size == 0 ||
			b.LastSuccess.Sub(r.LastSuccess).Abs() > time.Minute {
			t.Errorf("restored %+v, want %+v", r, b)
		}
	}
	if after["me/kept"].Description != "Line one line two" {
		t.Errorf("restored description %q", after["me/kept"].Description)
	}

	// Found again on GitHub: belongs to the account. Not found: kept.
	f.repos["/user/repos"] = []map[string]any{kept}
	account.DeleteAfterDays = 1
	f.accounts(account)
	if run := f.run(); run.Status != RunOK {
		t.Fatal(f.log(run))
	}
	repos := f.store.Get().Repos
	if repos["me/kept"].Account != "1" || repos["me/gone"].Name != "gone" {
		t.Errorf("after the next run: %+v", repos)
	}
	if _, err := os.Stat(f.backup.RepoDir(repos["me/gone"])); err != nil {
		t.Error(err)
	}
}

func TestIssues(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	post := func(id, second int, extra map[string]any) map[string]any {
		at := time.Date(2024, 1, 1, 0, 0, second, 0, time.UTC)
		p := map[string]any{"id": id, "number": id, "state": "open", "title": fmt.Sprint("Title ", id), "body": fmt.Sprint("body ", id),
			"user": map[string]any{"login": "ann"}, "created_at": at, "updated_at": at, "extra": "kept"}
		maps.Copy(p, extra)
		return p
	}
	const api = "/repos/me/a"
	lists := map[string][]map[string]any{
		// 2 and 3 were updated in the same second
		api + "/issues": {post(1, 1, map[string]any{"body": "<script>alert(3)</script>\n\n**bold**", "labels": []any{map[string]any{"name": "bug"}}}),
			post(2, 2, map[string]any{"state": "closed", "user": nil}),
			post(3, 2, map[string]any{"state": "closed", "pull_request": map[string]any{"merged_at": "2024-01-02T00:00:00Z"}}),
			post(4, 4, nil)},
		api + "/issues/comments": {post(11, 5, map[string]any{"issue_url": "https://x/issues/1"}), post(12, 6, map[string]any{"issue_url": "https://x/issues/1"})},
		api + "/pulls/comments":  {post(21, 7, map[string]any{"pull_request_url": "https://x/pulls/3", "path": "main.go", "diff_hunk": "@@ -1 +1 @@\n+new"})},
		api + "/pulls/3/reviews": {
			{"id": 31, "state": "APPROVED", "body": "", "user": map[string]any{"login": "bob"}, "submitted_at": "2024-01-01T01:00:00Z"},
			{"id": 32, "state": "COMMENTED", "body": "", "user": map[string]any{"login": "silent"}, "submitted_at": "2024-01-01T02:00:00Z"}},
	}
	var mu sync.Mutex
	requests := map[string]int{}
	limited, broken := false, ""
	f.handle = func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		requests[r.URL.Path]++
		if !limited {
			limited = true
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		list, ok := lists[r.URL.Path]
		if !ok || r.URL.Path == broken {
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `{"message":"Resource not accessible by personal access token"}`)
			return
		}
		if since, err := time.Parse(time.RFC3339, r.FormValue("since")); err == nil {
			list = slices.Clone(list)
			list = slices.DeleteFunc(list, func(p map[string]any) bool { return p["updated_at"].(time.Time).Before(since) })
		}
		page := 1 // One entry per page
		fmt.Sscan(r.FormValue("page"), &page)
		if page < len(list) {
			q := r.URL.Query()
			q.Set("page", fmt.Sprint(page+1))
			w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?%s>; rel="next"`, r.Host, r.URL.Path, q.Encode()))
		}
		json.NewEncoder(w).Encode(list[min(page-1, len(list)):min(page, len(list))])
	}
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a")}
	account := Account{ID: "1", Name: "me", Token: testToken}
	f.accounts(account)
	f.run()
	if len(requests) != 0 || strings.Contains(f.request("GET", "/r/me/a", nil).Body.String(), "/r/me/a/issues") {
		t.Fatal("issues backed up although the setting is off")
	}

	nav := func() bool {
		return strings.Contains(f.request("GET", "/", nil).Body.String(), `<a href="/issues"`)
	}
	if nav() {
		t.Error("Issues shown in the header without any")
	}

	// A failure is shown, keeps the progress and doesn't affect the repository
	account.Issues, account.PullRequests = true, true
	f.accounts(account)
	if !nav() {
		t.Error("Issues not shown in the header")
	}
	broken = api + "/pulls/comments"
	run := f.run()
	if repo := f.store.Get().Repos["me/a"]; run.OK != 0 || run.Failed != 1 || !strings.Contains(repo.Error, "not accessible") || repo.LastSuccess.IsZero() {
		t.Errorf("%+v %+v", run, repo)
	}
	if !strings.Contains(f.log(run), "request limit") {
		t.Error("did not wait for the request limit")
	}
	broken = ""
	if run := f.run(); run.Status != RunOK || run.OK != 1 || f.store.Get().Repos["me/a"].Error != "" {
		t.Fatal(f.log(run))
	}
	if log := f.log(f.run()); strings.Contains(log, "new or changed") {
		t.Errorf("nothing changed: %s", log)
	}
	if n := requests[api+"/pulls/3/reviews"]; n != 2 { // Two pages
		t.Errorf("reviews of an unchanged pull request were requested %d times", n)
	}

	get := func(path string, want ...string) string {
		t.Helper()
		w := f.request("GET", path, nil)
		body := w.Body.String()
		for _, text := range want {
			if w.Code != 200 || !strings.Contains(body, text) {
				t.Errorf("%s: %d, no %q in %s", path, w.Code, text, body)
			}
		}
		return body
	}
	get("/r/me/a", `href="/r/me/a/issues"`)
	if body := get("/r/me/a/issues", "Title 1", "Title 4", "Showing 2 of 4"); strings.Contains(body, "Title 2") || strings.Contains(body, "Clear filters") {
		t.Error("closed issues shown by default")
	}
	get("/r/me/a/issues?filter=1&issues=on&pulls=on&open=on&closed=on", "Title 1", "Title 2", "Title 3", "Title 4", "merged", "pull request", "bug", "deleted user")
	if body := get("/r/me/a/issues?filter=1&issues=on&pulls=on&closed=on&q=title", "Title 2", "Title 3", "Showing 2 of 4"); strings.Contains(body, "Title 1") {
		t.Error("open issue shown")
	}
	get("/r/me/a/issues?page=99", "Title 1")
	get("/r/me/a/pull/3", "Title 3")
	if body := get("/issues", "Title 1", "me/a", `href="/r/me/a/issues/4"`); strings.Index(body, "Title 4") > strings.Index(body, "Title 1") {
		t.Error("newest issue not first")
	}
	get("/issues?q=ME/A", "Showing 2 of 4", "Clear filters")
	f.store.Update(func(d *Data) error { d.Accounts[0].Issues, d.Accounts[0].PullRequests = false, false; return nil })
	if !nav() {
		t.Error("saved issues hidden after turning the setting off")
	}
	f.accounts(account)
	if body := get("/r/me/a/issues/1", "<strong>bold</strong>", "body 11", "body 12"); strings.Contains(body, "<script>alert") {
		t.Error("script in an issue was not removed")
	}
	if body := get("/r/me/a/issues/3", "bob", "approved", "main.go", "&#43;new", "body 21"); strings.Contains(body, "silent") {
		t.Error("empty review shown")
	}
	for _, path := range []string{"/r/me/a/issues/99", "/r/me/a/issues/index", "/r/me/a/issues/-1", "/r/me/b/issues"} {
		if w := f.request("GET", path, nil); w.Code != 404 {
			t.Errorf("%s: %d", path, w.Code)
		}
	}
	if raw, _ := os.ReadFile(issuePath(f.backup.IssuesDir(Repo{Owner: "me", Name: "a"}), 1)); !strings.Contains(string(raw), `"extra": "kept"`) {
		t.Errorf("GitHub's data was not kept as is: %s", raw)
	}

	if body := get("/issues?filter=1&pulls=on&open=on&closed=on", "Title 3", "Showing 1 of 4"); strings.Contains(body, "Title 1") {
		t.Error("issue shown although only pull requests are ticked")
	}

	// Changes replace the old version
	lists[api+"/issues"] = append(lists[api+"/issues"][1:], post(1, 9, map[string]any{"title": "Renamed", "state": "closed"}))
	lists[api+"/issues/comments"] = append(lists[api+"/issues/comments"][1:], post(11, 10, map[string]any{"issue_url": "https://x/issues/1", "body": "edited"}))
	if run := f.run(); run.Status != RunOK {
		t.Fatal(f.log(run))
	}
	if body := get("/r/me/a/issues/1", "Renamed", "closed", "edited", "body 12"); strings.Contains(body, "body 11") {
		t.Error("old comment still there")
	}

	// Only one kind, then the other one added later
	lists[api+"/issues/comments"] = append(lists[api+"/issues/comments"],
		post(13, 11, map[string]any{"issue_url": "https://x/issues/3", "html_url": "https://github.com/me/a/pull/3#issuecomment-13"}))
	os.RemoveAll(f.backup.IssuesDir(Repo{Owner: "me", Name: "a"}))
	account.PullRequests = false
	f.accounts(account)
	f.run()
	if body := get("/r/me/a/issues?filter=1&issues=on&pulls=on&open=on&closed=on", "Title 2", "Title 4"); strings.Contains(body, "Title 3") || f.store.Get().Repos["me/a"].Issues != 3 {
		t.Error("pull request backed up although only issues are on")
	}
	if _, err := os.Stat(issuePath(f.backup.IssuesDir(Repo{Owner: "me", Name: "a"}), 3)); err == nil {
		t.Error("comment of a pull request saved")
	}
	account.PullRequests = true
	f.accounts(account)
	f.run()
	get("/r/me/a/issues/3", "Title 3", "body 13", "body 21", "approved")

	// Deleted together with the repository
	account.DeleteAfterDays = 1
	f.accounts(account)
	f.repos["/user/repos"] = []map[string]any{}
	f.run()
	f.store.Update(func(d *Data) error {
		r := d.Repos["me/a"]
		r.MissingSince = time.Now().AddDate(0, 0, -2)
		d.Repos["me/a"] = r
		return nil
	})
	f.run()
	if _, err := os.Stat(f.backup.IssuesDir(Repo{Owner: "me", Name: "a"})); !os.IsNotExist(err) {
		t.Error("issues of a deleted backup were kept")
	}
}

func TestKeepsOverwrittenHistory(t *testing.T) {
	t.Parallel()
	for _, refs := range []string{RefsAll, RefsBranches, RefsDefault} {
		t.Run(refs, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			f.repos["/user/repos"] = []map[string]any{f.repo("me", "a")}
			f.accounts(Account{ID: "1", Name: "me", Token: testToken, Refs: refs})
			f.run()
			dir := f.backup.RepoDir(Repo{Owner: "me", Name: "a"})
			kept := func() []string {
				return strings.Fields(f.git(dir, "for-each-ref", "--format=%(objectname)", keptRefs))
			}
			update := func(want ...string) string {
				t.Helper()
				run := f.run()
				f.git(dir, "gc", "-q", "--prune=now")
				if got := kept(); run.Status != RunOK || !slices.Equal(got, want) {
					t.Fatalf("%q: kept %v, want %v\n%s", refs, got, want, f.log(run))
				}
				return f.log(run)
			}

			f.write("second.txt", "2")
			f.commit("second")
			update() // A normal push
			old := f.git(f.upstream, "rev-parse", "main")

			f.git(f.upstream, "checkout", "-q", "--orphan", "wiped")
			f.git(f.upstream, "commit", "-q", "-m", "wiped")
			f.git(f.upstream, "branch", "-M", "wiped", "main")
			if log := update(old); !strings.Contains(log, "main was overwritten") {
				t.Error(log)
			}
			if got, want := f.git(dir, "rev-parse", "main"), f.git(f.upstream, "rev-parse", "main"); got != want {
				t.Errorf("main is %s, want %s", got, want)
			}
			update(old) // Only once
			ref := f.git(dir, "for-each-ref", "--format=%(refname)", keptRefs)
			body := f.request("GET", "/r/me/a?ref="+ref, nil).Body.String()
			if !strings.Contains(body, "second.txt") || !strings.Contains(body, "main until ") {
				t.Errorf("kept version can't be browsed: %s", body)
			}

			// Interrupted after fetching, before the old version was kept
			wiped := f.git(dir, "rev-parse", "main")
			f.git(f.upstream, "commit", "-q", "--amend", "-m", "amended")
			f.git(dir, "fetch", "-q", "origin")
			if got := f.git(dir, "rev-parse", "main"); got == wiped {
				t.Fatal("not fetched")
			}
			f.run()
			if got := kept(); len(got) != 2 || !slices.Contains(got, wiped) {
				t.Errorf("%q: kept %v, want also %s", refs, got, wiped)
			}
		})
	}
}

func TestIntegrityCheck(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a"), f.repo("me", "b")}
	f.accounts(Account{ID: "1", Name: "me", Token: testToken})
	f.run()
	dir := f.backup.RepoDir(Repo{Owner: "me", Name: "a"})
	due := func() {
		f.store.Update(func(d *Data) error {
			for key, r := range d.Repos {
				if r.LastCheck.IsZero() && r.Error == "" {
					t.Errorf("%s has no check date", key)
				}
				r.LastCheck = time.Now().Add(-checkInterval - time.Hour)
				d.Repos[key] = r
			}
			return nil
		})
	}
	if log := f.log(f.run()); strings.Contains(log, "Integrity") {
		t.Error("checked again right away")
	}
	// Unusual, but intact: git fsck complains about this commit
	tree := f.git(f.upstream, "rev-parse", "HEAD^{tree}")
	raw := filepath.Join(t.TempDir(), "commit")
	os.WriteFile(raw, []byte("tree "+tree+"\nparent "+f.git(f.upstream, "rev-parse", "HEAD")+"\nauthor T <t@example.com 0 +0000\ncommitter T <t@example.com> 0 +0000\n\nodd\n"), 0o644)
	f.git(f.upstream, "update-ref", "refs/heads/main", f.git(f.upstream, "hash-object", "-t", "commit", "-w", "--literally", raw))
	due()
	if run := f.run(); run.Status != RunOK || !strings.Contains(f.log(run), "2 backups are intact") {
		t.Fatal(f.log(run))
	}

	// Loose objects first, then the same in a pack
	for _, pattern := range []string{"objects/??/*", "objects/pack/*.pack", "objects/pack/*.idx"} {
		if strings.Contains(pattern, "pack") {
			f.git(dir, "gc", "-q")
		}
		files, _ := filepath.Glob(filepath.Join(dir, pattern))
		if len(files) == 0 {
			t.Fatalf("no %s", pattern)
		}
		file := files[0]
		good, _ := os.ReadFile(file)
		bad := slices.Clone(good)
		bad[len(bad)/2] ^= 1
		os.Chmod(file, 0o644)
		os.WriteFile(file, bad, 0o644)
		if err := checkRepo(t.Context(), dir); err == nil {
			t.Errorf("%s: damage not found", pattern)
		}
		os.WriteFile(file, good, 0o644)
		if err := checkRepo(t.Context(), dir); err != nil {
			t.Errorf("%s: %v", pattern, err)
		}
	}

	// Reported until repaired, also when it's not on GitHub anymore
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "b")}
	pack, _ := filepath.Glob(filepath.Join(dir, "objects/pack/*.pack"))
	good, _ := os.ReadFile(pack[0])
	os.Chmod(pack[0], 0o644)
	os.WriteFile(pack[0], append([]byte("X"), good[1:]...), 0o644)
	due()
	for range 2 {
		if run := f.run(); run.OK != 1 || run.Failed != 1 || !strings.HasPrefix(f.store.Get().Repos["me/a"].Error, damaged) {
			t.Errorf("damage not reported: %+v %s", run, f.log(run))
		}
	}
	os.WriteFile(pack[0], good, 0o644)
	if run := f.run(); run.Status != RunOK || f.store.Get().Repos["me/a"].Error != "" {
		t.Errorf("still failing: %s", f.log(run))
	}

	// Missing data
	os.Remove(pack[0])
	if err := checkRepo(t.Context(), dir); err == nil {
		t.Error("missing data not found")
	}
}

func TestDefaultToken(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.backup.defaultToken = testToken
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a")} // Needs the token
	f.accounts(Account{ID: "1", Name: "me"})
	if run := f.run(); run.Status != RunOK || run.OK != 1 {
		t.Fatal(f.log(run))
	}
	body := f.request("GET", "/settings", nil).Body.String()
	saved, _ := os.ReadFile(f.store.path)
	if !strings.Contains(body, "use GITHUB_TOKEN") || strings.Contains(body+string(saved), testToken) {
		t.Error("default token is not mentioned, or was exposed")
	}
	f.accounts(Account{ID: "1", Name: "me", Token: "own"})
	if run := f.run(); run.Status != RunFailed {
		t.Error("the account's own token was not used")
	}
}

func TestOptionalPassword(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	open := NewWeb(f.store, f.backup, "")
	for name, test := range map[string]struct {
		web    http.Handler
		method string
		site   string
		want   int
	}{
		"no password set":              {open, "GET", "", 200},
		"password set but not given":   {f.web, "GET", "", 401},
		"no password, from other site": {open, "POST", "cross-site", 403},
	} {
		r := httptest.NewRequest(test.method, "/settings", nil)
		if test.method == "POST" {
			r = httptest.NewRequest("POST", "/stop", nil)
			r.Header.Set("Sec-Fetch-Site", test.site)
		}
		w := httptest.NewRecorder()
		test.web.ServeHTTP(w, r)
		if w.Code != test.want {
			t.Errorf("%s: got %d, want %d", name, w.Code, test.want)
		}
	}
}

func TestOwnerPicker(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	add := func(owner, name string) {
		f.store.Update(func(d *Data) error {
			r := Repo{Owner: owner, Name: name, Issues: 1}
			d.Repos[r.Key()] = r
			return nil
		})
		dir := f.backup.IssuesDir(Repo{Owner: owner, Name: name})
		os.MkdirAll(dir, 0o755)
		if err := writeJSON(filepath.Join(dir, "index.json"), issueIndex{List: map[int]Issue{1: {Number: 1, Title: "about " + name, State: "open"}}}); err != nil {
			t.Fatal(err)
		}
	}
	get := func(path string) string { return f.request("GET", path, nil).Body.String() }
	add("me", "mine")
	if strings.Contains(get("/"), `name="owner"`) {
		t.Error("picker shown for a single owner")
	}
	add("work", "theirs")
	f.store.Update(func(d *Data) error {
		r := d.Repos["me/mine"]
		r.Error = "broken"
		d.Repos["me/mine"] = r
		return nil
	})
	for _, path := range []string{"/", "/issues"} {
		if body := get(path); !strings.Contains(body, "/r/me/mine") || !strings.Contains(body, "/r/work/theirs") {
			t.Errorf("%s: not everything shown by default", path)
		}
		body := get(path + "?owner=work")
		if strings.Contains(body, "/r/me/mine") || !strings.Contains(body, "/r/work/theirs") ||
			!strings.Contains(body, "<option selected>work") || !strings.Contains(body, "Clear filters") {
			t.Errorf("%s: not limited to the picked owner", path)
		}
		if path == "/" && !strings.Contains(body, `<span class="bad">1 failing</span>`) {
			t.Error("problem of another account is hidden")
		}
		if body := get(path + "?owner=gone"); !strings.Contains(body, "/r/me/mine") {
			t.Errorf("%s: nothing shown for an unknown owner", path)
		}
	}
	f.store.Update(func(d *Data) error {
		r := d.Repos["work/theirs"]
		r.Archived = true
		d.Repos["work/theirs"] = r
		return nil
	})
	if body := get("/issues"); strings.Contains(body, "about theirs") || !strings.Contains(body, "about mine") {
		t.Error("issues of an archived repository are listed")
	}
	if body := get("/issues"); strings.Contains(body, `name="owner"`) {
		t.Error("picker offers an account without listed issues")
	}
}

func TestMissingWikiIsQuiet(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	missing := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(missing.Close)
	for _, wiki := range []bool{true, false} {
		var log bytes.Buffer
		item := backupItem{repo: Repo{Owner: "me", Name: "a"}, cloneURL: missing.URL + "/me/a.git", wiki: wiki}
		err := f.backup.mirror(t.Context(), Account{}, item, &runLog{w: &log})
		if err == nil || errors.Is(err, errNoWiki) != wiki {
			t.Errorf("wiki %v: %v", wiki, err)
		}
		if strings.Contains(log.String(), "fatal:") || !wiki && !strings.Contains(err.Error(), "fatal:") {
			t.Errorf("wiki %v: %v, log: %s", wiki, err, log.String())
		}
	}
}

func TestLogIsClear(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	missing := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(missing.Close)
	gone, empty := f.repo("me", "gone"), f.repo("me", "empty")
	gone["clone_url"] = missing.URL + "/me/gone.git"
	empty["clone_url"] = filepath.Join(t.TempDir(), "empty")
	f.git("", "init", "-q", empty["clone_url"].(string))
	account := Account{ID: "1", Name: "me", Token: testToken, Exclude: []string{"skipped"}}
	expect := func(name string, want, not []string) {
		t.Helper()
		log := f.log(f.run())
		for _, text := range want {
			if strings.Count(log, text) != 1 {
				t.Errorf("%s: want %q once in\n%s", name, text, log)
			}
		}
		for _, text := range not {
			if strings.Contains(log, text) {
				t.Errorf("%s: %q in\n%s", name, text, log)
			}
		}
	}

	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a"), f.repo("me", "skipped"), f.repo("me", "forked", "fork"), f.repo("me", "old", "archived"), empty, gone}
	f.accounts(account)
	expect("first run", []string{"Found 6 repositories", "me/skipped: skipping, excluded", "me/forked: skipping, forks", "me/old: skipping, archived", "me/a: cloning", "me/empty: repository is empty",
		"ERROR me/gone: not found, it was deleted", "fatal:", "2 ok, 1 failed"}, []string{"warning:"})
	f.repos["/user/repos"] = []map[string]any{f.repo("me", "a"), empty}
	expect("no changes", []string{"Found 2 repositories", "me/a: no changes", "me/gone: no longer on GitHub and never backed up"}, []string{"skipping", "keeping", "fatal:"})
	if _, ok := f.store.Get().Repos["me/gone"]; ok {
		t.Error("repository without a backup still listed")
	}
	f.git(f.upstream, "branch", "new")
	expect("changes", []string{"me/a: updated", "[new branch]"}, []string{"From ", "ERROR"})
	account.Refs = RefsDefault
	f.accounts(account)
	expect("fewer branches", []string{"not backed up anymore: 1"}, []string{"fatal:", "ERROR"})
	account.Token = "wrong"
	f.accounts(account)
	expect("bad token", []string{"ERROR me: GitHub rejected the token"}, nil)
	f.accounts(Account{ID: "2", Name: "nobody"})
	expect("unknown account", []string{"ERROR nobody: not found on GitHub", "404 Not Found"}, nil)
}

func TestLastRunInHeader(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	get := func(path string) string { return f.request("GET", path, nil).Body.String() }
	if body := get("/logs"); strings.Contains(body, "lastrun") {
		t.Error("shown before the first run")
	}
	for status, want := range map[string]string{RunOK: "Last run 2 hours ago", RunFailed: "Last run failed 2 hours ago", RunRunning: "Backup running"} {
		f.store.Update(func(d *Data) error {
			d.Accounts = []Account{{ID: "1", Name: "me"}}
			d.Runs = []Run{{ID: "old", Status: RunOK}, {ID: "new", Status: status, Start: time.Now().Add(-2 * time.Hour)}}
			return nil
		})
		body := get("/settings")
		if !strings.Contains(body, want) || !strings.Contains(body, `href="/run/new"`) {
			t.Errorf("%s: last run missing", status)
		}
		running := status == RunRunning
		if strings.Contains(body, "Stop backup") != running || strings.Contains(body, "Back up now") == running {
			t.Errorf("%s: wrong backup button", status)
		}
		// Reloading would discard what is being typed
		if strings.Contains(body, `http-equiv="refresh"`) {
			t.Errorf("%s: settings page reloads itself", status)
		}
	}
}

func TestMarkdown(t *testing.T) {
	t.Parallel()
	for text, want := range map[string]string{
		"one\ntwo **bold** ~~gone~~ `<b>`": "<p>one<br>\ntwo <strong>bold</strong> <del>gone</del> <code>&lt;b&gt;</code></p>",
		"- [x] done":                       "<ul>\n<li><input checked=\"\" disabled=\"\" type=\"checkbox\"> done</li>\n</ul>",
		"|a|\n|-:|\n|1|":                   "<table>\n<thead>\n<tr>\n<th align=\"right\">a</th>\n</tr>\n</thead>\n<tbody>\n<tr>\n<td align=\"right\">1</td>\n</tr>\n</tbody>\n</table>",
		"https://example.com/?a=1&b":       `<p><a href="https://example.com/?a=1&amp;b">https://example.com/?a=1&amp;b</a></p>`,
		"[a](javascript:alert(1))":         `<p><a href="">a</a></p>`,
		// Images are not loaded
		"![my shot](https://x.com/a.png)":                       `<p><a href="https://x.com/a.png">my shot</a></p>`,
		"[![ci](https://x.com/i)](https://x.com)":               `<p><a href="https://x.com">ci</a></p>`,
		`<img width="9" alt="Image" src="https://x.com/a?b&c">`: `<p><a href="https://x.com/a?b&amp;c">Image</a></p>`,
		"![](https://x.com/a)":                                  `<p><a href="https://x.com/a">Image</a></p>`,
		"![a](javascript:x) <img src=\"javascript:x\">b":        "<p>a b</p>",
		"`List<String>` <T>":                                    "<p><code>List&lt;String&gt;</code> </p>",
		// HTML loses its tags, but no text
		"<details><summary>More &amp; more</summary>\n\n*text*\n\n</details>": "<p>More &amp; more</p>\n<p><em>text</em></p>",
		"<ul>\n<li>one</li>\n<li>two</li>\n</ul>":                             "<p>one<br>\ntwo</p>",
		"a<br>b <kbd onclick=x>c</kbd> <!-- note -->":                         "<p>a<br>b c </p>",
		"<script>alert(1)</script>":                                           "<p>alert(1)</p>",
		"<!-- a\n\n<b> -->":                                                   "",
		"<p>&lt;script&gt;":                                                   "<p>&lt;script&gt;</p>",
	} {
		if got := strings.TrimSpace(string(renderMarkdown(text))); got != want {
			t.Errorf("%q:\n got %s\nwant %s", text, got, want)
		}
	}
}
