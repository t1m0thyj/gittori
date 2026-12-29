package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"io"
	"log"
	"math"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

//go:embed templates static
var assets embed.FS

const (
	viewLimit      = 1 << 20   // Larger files and diffs are cut off
	highlightLimit = 256 << 10 // Coloring larger files would stall the browser
	commitsPerPage = 50
	issuesPerPage  = 50
	maxDeleteDays  = 36500
	defaultAccent  = "#6d4bc3" // Also in style.css
)

type Web struct {
	store  *Store
	backup *Backup
	pages  map[string]*template.Template
}

func NewWeb(store *Store, backup *Backup, password string) http.Handler {
	w := &Web{store: store, backup: backup, pages: map[string]*template.Template{}}
	for _, page := range []string{"repos", "logs", "settings", "run", "tree", "blob", "commits", "commit", "issues", "issue", "error"} {
		w.pages[page] = template.Must(template.New("layout.html").Funcs(funcs).
			ParseFS(assets, "templates/layout.html", "templates/"+page+".html"))
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", w.repos)
	mux.HandleFunc("GET /issues", w.issues)
	mux.HandleFunc("GET /logs", w.logs)
	mux.HandleFunc("GET /settings", w.settings)
	mux.HandleFunc("POST /settings/schedule", w.saveSchedule)
	mux.HandleFunc("POST /settings/appearance", w.saveAppearance)
	mux.HandleFunc("GET /accent.css", w.accentCSS)
	mux.HandleFunc("POST /settings/account", w.saveAccount)
	mux.HandleFunc("POST /settings/account/delete", w.deleteAccount)
	mux.HandleFunc("POST /run", w.startRun)
	mux.HandleFunc("POST /stop", w.stopRun)
	mux.HandleFunc("GET /run/{id}", w.showRun)
	mux.HandleFunc("GET /r/{owner}/{name}", w.browse)
	mux.HandleFunc("GET /r/{owner}/{name}/commits", w.commits)
	mux.HandleFunc("GET /r/{owner}/{name}/commit/{sha}", w.commit)
	mux.HandleFunc("GET /r/{owner}/{name}/issues", w.issues)
	mux.HandleFunc("GET /r/{owner}/{name}/issues/{number}", w.issue)
	mux.HandleFunc("GET /r/{owner}/{name}/pull/{number}", w.issue) // For relative links in issues
	mux.HandleFunc("GET /r/{owner}/{name}/raw", w.raw)
	mux.HandleFunc("GET /r/{owner}/{name}/zip", w.zip)
	mux.Handle("GET /static/", http.FileServerFS(assets))
	mux.HandleFunc("GET /static/highlight-11.13.0/", func(rw http.ResponseWriter, r *http.Request) {
		// The version is in the path, so browsers only need to load it once
		rw.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
		http.FileServerFS(assets).ServeHTTP(rw, r)
	})

	// Rejects POSTs coming from other sites, which would carry the login too
	protected := requirePassword(password, http.NewCrossOriginProtection().Handler(mux))
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz": // The server is up
			io.WriteString(rw, "ok\n")
			return
		case "/healthz/backup": // The last completed backup succeeded, too
			if lastBackupFailed(store.Get().Runs) {
				http.Error(rw, "last backup failed", http.StatusServiceUnavailable)
				return
			}
			io.WriteString(rw, "ok\n")
			return
		}
		h := rw.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		protected.ServeHTTP(rw, r)
	})
}

// lastBackupFailed ignores runs that are in progress or were stopped.
func lastBackupFailed(runs []Run) bool {
	for _, run := range slices.Backward(runs) {
		if run.Status == RunOK || run.Status == RunFailed {
			return run.Status == RunFailed
		}
	}
	return false
}

// requirePassword lets everyone in if the password is empty.
func requirePassword(password string, next http.Handler) http.Handler {
	if password == "" {
		return next
	}
	want := sha256.Sum256([]byte(password))
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		_, given, _ := r.BasicAuth()
		got := sha256.Sum256([]byte(given))
		if subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			rw.Header().Set("WWW-Authenticate", `Basic realm="Gittori"`)
			http.Error(rw, "password required (any username)", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(rw, r)
	})
}

var funcs = template.FuncMap{
	"ago": func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		d := time.Since(t)
		for _, unit := range []struct {
			size time.Duration
			name string
		}{{365 * 24 * time.Hour, "year"}, {30 * 24 * time.Hour, "month"}, {24 * time.Hour, "day"}, {time.Hour, "hour"}, {time.Minute, "minute"}} {
			if n := int(d / unit.size); n == 1 {
				return "1 " + unit.name + " ago"
			} else if n > 1 {
				return fmt.Sprintf("%d %ss ago", n, unit.name)
			}
		}
		return "just now"
	},
	"date": func(t time.Time) string {
		if t.IsZero() {
			return ""
		}
		return t.Local().Format("Mon, Jan 2 2006, 15:04")
	},
	"bytes": func(n int64) string {
		if n < 1000 {
			return fmt.Sprintf("%d B", n)
		}
		f := float64(n)
		for _, unit := range []string{"kB", "MB", "GB", "TB"} {
			f /= 1000
			if f < 1000 {
				return fmt.Sprintf("%.1f %s", f, unit)
			}
		}
		return fmt.Sprintf("%.1f PB", f/1000)
	},
	"short":    func(sha string) string { return sha[:min(len(sha), 8)] },
	"join":     strings.Join,
	"markdown": renderMarkdown,
}

func (w *Web) render(rw http.ResponseWriter, status int, page string, data map[string]any) {
	switch page { // Highlighted in the navigation
	case "settings", "error":
		data["Nav"] = page
	case "issues", "issue":
		data["Nav"] = "issues"
	case "logs", "run":
		data["Nav"] = "logs"
	default:
		data["Nav"] = "repos"
	}
	settings := w.store.Get()
	data["Accent"], data["Theme"] = settings.Accent, settings.Theme
	data["ShowIssues"] = settings.hasIssues()
	if n := len(settings.Runs); n > 0 {
		data["LastRun"] = &settings.Runs[n-1]
	}
	data["NextRun"], _ = NextRun(settings.Schedule, time.Now())
	var buf bytes.Buffer
	if err := w.pages[page].Execute(&buf, data); err != nil {
		log.Printf("render %s: %v", page, err)
		http.Error(rw, "could not render page", http.StatusInternalServerError)
		return
	}
	rw.Header().Set("Content-Type", "text/html; charset=utf-8")
	rw.WriteHeader(status)
	buf.WriteTo(rw)
}

func (w *Web) fail(rw http.ResponseWriter, err error) {
	if errors.Is(err, errNotFound) {
		w.render(rw, http.StatusNotFound, "error", map[string]any{"Title": "Not found", "Error": "That doesn't exist in this backup."})
		return
	}
	log.Print(err)
	w.render(rw, http.StatusInternalServerError, "error", map[string]any{"Title": "Error", "Error": err.Error()})
}

// Repositories and logs

// pickedOwner returns whose repositories to list, or "" for everyone's.
func pickedOwner(r *http.Request, owners []string) string {
	if owner := r.FormValue("owner"); slices.Contains(owners, owner) {
		return owner
	}
	return ""
}

// include is a checkbox that hides a kind of repository when unticked.
type include struct {
	Name, Label string
	On          bool
}

func (w *Web) repos(rw http.ResponseWriter, r *http.Request) {
	data := w.store.Get()
	query := strings.TrimSpace(r.FormValue("q"))
	includes := []include{{"private", "Private", true}, {"forks", "Forks", true}, {"archived", "Archived", false}}
	defaults := slices.Clone(includes)
	// Unticked checkboxes aren't sent, so this tells them apart from a plain visit
	if r.FormValue("filter") != "" {
		for i := range includes {
			includes[i].On = r.FormValue(includes[i].Name) != ""
		}
	}
	owners := data.owners()
	owner := pickedOwner(r, owners)
	hidden := func(repo Repo) bool {
		// Archived is off by default, which shouldn't hide problems
		return owner != "" && repo.Owner != owner || repo.Private && !includes[0].On || repo.Fork && !includes[1].On || repo.Archived && !includes[2].On && repo.Error == ""
	}
	var repos []Repo
	var size int64
	problems := 0
	for _, repo := range data.Repos {
		if repo.Error != "" {
			problems++
		}
		if !hidden(repo) && strings.Contains(strings.ToLower(repo.Key()+" "+repo.Description), strings.ToLower(query)) {
			repos = append(repos, repo)
			size += repo.Size
		}
	}
	slices.SortFunc(repos, func(a, b Repo) int {
		// Failing backups first
		if (a.Error != "") != (b.Error != "") {
			if a.Error != "" {
				return -1
			}
			return 1
		}
		return cmp.Compare(strings.ToLower(a.Key()), strings.ToLower(b.Key()))
	})
	n := len(data.Runs)
	w.render(rw, http.StatusOK, "repos", map[string]any{
		"Title": "Repos", "Repos": repos, "Total": len(data.Repos), "Owners": owners, "Owner": owner, "Size": size, "Problems": problems, "Query": query,
		"Includes": includes, "Filtered": query != "" || owner != "" || !slices.Equal(includes, defaults),
		"Accounts": len(data.Accounts), "Refresh": n > 0 && data.Runs[n-1].Status == RunRunning,
	})
}

func (w *Web) logs(rw http.ResponseWriter, r *http.Request) {
	data := w.store.Get()
	slices.Reverse(data.Runs)
	w.render(rw, http.StatusOK, "logs", map[string]any{"Title": "Logs", "Runs": data.Runs,
		"Refresh": len(data.Runs) > 0 && data.Runs[0].Status == RunRunning})
}

func (w *Web) startRun(rw http.ResponseWriter, r *http.Request) {
	if err := w.backup.Start("manual"); err != nil && !errors.Is(err, errRunning) {
		w.fail(rw, err)
		return
	}
	runs := w.store.Get().Runs
	http.Redirect(rw, r, "/run/"+runs[len(runs)-1].ID, http.StatusSeeOther)
}

func (w *Web) stopRun(rw http.ResponseWriter, r *http.Request) {
	w.backup.Stop()
	http.Redirect(rw, r, "/logs", http.StatusSeeOther)
}

type logLine struct {
	Text  string
	Error bool
}

func (w *Web) showRun(rw http.ResponseWriter, r *http.Request) {
	runs := w.store.Get().Runs
	i := slices.IndexFunc(runs, func(run Run) bool { return run.ID == r.PathValue("id") })
	if i < 0 {
		w.fail(rw, errNotFound)
		return
	}
	raw, err := os.ReadFile(w.backup.LogPath(runs[i].ID))
	if err != nil {
		w.fail(rw, err)
		return
	}
	truncated := len(raw) > viewLimit
	if truncated {
		raw = raw[len(raw)-viewLimit:]
	}
	onlyErrors := r.FormValue("errors") != ""
	var lines []logLine
	for text := range strings.Lines(string(raw)) {
		isError := len(text) > 25 && text[20:25] == "ERROR"
		if isError || !onlyErrors {
			lines = append(lines, logLine{strings.TrimRight(text, "\n"), isError})
		}
	}
	w.render(rw, http.StatusOK, "run", map[string]any{
		"Title": "Backup log", "Run": runs[i], "Lines": lines, "Truncated": truncated, "OnlyErrors": onlyErrors,
		"Refresh": runs[i].Status == RunRunning,
	})
}

// Settings

func (w *Web) settings(rw http.ResponseWriter, r *http.Request) {
	w.renderSettings(rw, nil, "", nil)
}

// renderSettings keeps the submitted values when showing an error. open is the
// ID of the account to expand, or "new".
func (w *Web) renderSettings(rw http.ResponseWriter, err error, open string, change func(*Data)) {
	data := w.store.Get()
	next, _ := NextRun(data.Schedule, time.Now())
	draft := Account{Archived: true, Wikis: true, Forks: true}
	page := map[string]any{"Title": "Settings", "Next": next, "Open": open}
	status := http.StatusOK
	if err != nil {
		status = http.StatusBadRequest
		page["Error"] = err.Error()
	}
	if change != nil {
		change(&data)
		if n := len(data.Accounts); n > 0 && data.Accounts[n-1].ID == "" {
			draft = data.Accounts[n-1]
			data.Accounts = data.Accounts[:n-1]
		}
	}
	draft.HasDefaultToken = w.backup.defaultToken != ""
	for i := range data.Accounts {
		data.Accounts[i].HasDefaultToken = draft.HasDefaultToken
	}
	page["Schedule"], page["Accounts"], page["New"] = data.Schedule, data.Accounts, draft
	page["DefaultAccent"], page["Accents"], page["Themes"] = defaultAccent, accents, themes
	w.render(rw, status, "settings", page)
}

func (w *Web) saveSchedule(rw http.ResponseWriter, r *http.Request) {
	schedule := strings.TrimSpace(r.FormValue("schedule"))
	if _, err := NextRun(schedule, time.Now()); err != nil {
		w.renderSettings(rw, fmt.Errorf("invalid schedule: %w", err), "", func(d *Data) { d.Schedule = schedule })
		return
	}
	if err := w.store.Update(func(d *Data) error { d.Schedule = schedule; return nil }); err != nil {
		w.fail(rw, err)
		return
	}
	w.backup.ScheduleChanged()
	http.Redirect(rw, r, "/settings", http.StatusSeeOther)
}

var hexColor = regexp.MustCompile(`^#[0-9a-f]{6}$`)

type choice struct{ Name, Value string }

var themes = []choice{{"System", ""}, {"Light", "light"}, {"Dark", "dark"}}

// No red, which stands for problems
var accents = []choice{{"Purple", defaultAccent}, {"Blue", "#2563eb"}, {"Teal", "#0f766e"}, {"Green", "#3f8f2f"}, {"Amber", "#d99a00"}, {"Pink", "#c2408f"}}

// saveAppearance changes the theme or the accent, whichever was clicked.
func (w *Web) saveAppearance(rw http.ResponseWriter, r *http.Request) {
	r.ParseForm()
	theme, accent := r.PostForm["theme"], r.PostForm["accent"]
	known := func(choices []choice, given []string) bool {
		return len(given) == 0 || slices.ContainsFunc(choices, func(c choice) bool { return c.Value == given[0] })
	}
	if !known(themes, theme) || !known(accents, accent) {
		w.renderSettings(rw, errors.New("unknown theme or color"), "", nil)
		return
	}
	err := w.store.Update(func(d *Data) error {
		if len(theme) > 0 {
			d.Theme = theme[0]
		}
		if len(accent) > 0 {
			d.Accent = accent[0]
			if d.Accent == defaultAccent {
				d.Accent = ""
			}
		}
		return nil
	})
	if err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/settings", http.StatusSeeOther)
}

// accentCSS overrides the default accent. Buttons get the exact color, while
// text and lines get a shade of it that is readable on the page background.
func (w *Web) accentCSS(rw http.ResponseWriter, r *http.Request) {
	rw.Header().Set("Content-Type", "text/css; charset=utf-8")
	rw.Header().Set("Cache-Control", "no-store")
	accent := w.store.Get().Accent
	if !hexColor.MatchString(accent) {
		return
	}
	fmt.Fprintf(rw, `:root {
  --fill: %[1]s; --on-accent: %[2]s;
  --accent: light-dark(oklch(from %[1]s min(l, 0.52) c h), oklch(from %[1]s max(l, 0.75) c h));
}
`, accent, textOn(accent))
}

// textOn returns black or white, whichever has more contrast (WCAG) on color.
func textOn(color string) string {
	n, _ := strconv.ParseUint(color[1:], 16, 32)
	channel := func(shift int) float64 {
		c := float64(n>>shift&0xff) / 255
		if c <= 0.04045 {
			return c / 12.92
		}
		return math.Pow((c+0.055)/1.055, 2.4)
	}
	if 0.2126*channel(16)+0.7152*channel(8)+0.0722*channel(0) > 0.179 {
		return "#000"
	}
	return "#fff"
}

var accountName = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9._-]+)?$`)

func (w *Web) saveAccount(rw http.ResponseWriter, r *http.Request) {
	a := Account{
		ID:           r.FormValue("id"),
		Name:         strings.TrimSpace(r.FormValue("name")),
		Token:        strings.TrimSpace(r.FormValue("token")),
		Forks:        r.FormValue("forks") != "",
		Archived:     r.FormValue("archived") != "",
		Wikis:        r.FormValue("wikis") != "",
		Issues:       r.FormValue("issues") != "",
		PullRequests: r.FormValue("pulls") != "",
		Exclude:      strings.FieldsFunc(r.FormValue("exclude"), func(c rune) bool { return c == ',' || c == ' ' || c == '\n' || c == '\r' }),
	}
	switch refs := r.FormValue("refs"); refs {
	case RefsBranches, RefsDefault:
		a.Refs = refs
	}
	put := func(d *Data) error {
		i := slices.IndexFunc(d.Accounts, func(other Account) bool { return other.ID == a.ID && a.ID != "" })
		if i < 0 {
			d.Accounts = append(d.Accounts, a)
			return nil
		}
		saved := a
		if saved.Token == "" { // The form never shows the saved token
			saved.Token = d.Accounts[i].Token
		}
		d.Accounts[i] = saved
		return nil
	}
	reject := func(err error) { w.renderSettings(rw, err, cmp.Or(a.ID, "new"), func(d *Data) { put(d) }) }

	if !accountName.MatchString(a.Name) {
		reject(errors.New("enter a GitHub user or organization, or a team as organization/team"))
		return
	}
	for _, other := range w.store.Get().Accounts {
		if other.ID != a.ID && strings.EqualFold(other.Name, a.Name) {
			reject(fmt.Errorf("%s is already configured", a.Name))
			return
		}
	}
	if r.FormValue("delete") != "" {
		days, err := strconv.Atoi(strings.TrimSpace(r.FormValue("days")))
		if err != nil || days < 1 || days > maxDeleteDays {
			reject(fmt.Errorf("enter a number of days from 1 to %d", maxDeleteDays))
			return
		}
		a.DeleteAfterDays = days
	}
	if a.ID == "" {
		a.ID = rand.Text()
	}
	if err := w.store.Update(put); err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/settings", http.StatusSeeOther)
}

func (w *Web) deleteAccount(rw http.ResponseWriter, r *http.Request) {
	err := w.store.Update(func(d *Data) error {
		d.Accounts = slices.DeleteFunc(d.Accounts, func(a Account) bool { return a.ID == r.FormValue("id") })
		return nil
	})
	if err != nil {
		w.fail(rw, err)
		return
	}
	http.Redirect(rw, r, "/settings", http.StatusSeeOther)
}

// Browsing

// view is a repository at the ref and path that were asked for.
type view struct {
	Repo
	Dir      string
	Refs     []Ref
	Ref, SHA string
	Path     string
}

type crumb struct{ Name, Path string }

func (v view) Crumbs() []crumb {
	var crumbs []crumb
	if v.Path == "" {
		return nil
	}
	parts := strings.Split(v.Path, "/")
	for i, part := range parts {
		crumbs = append(crumbs, crumb{part, strings.Join(parts[:i+1], "/")})
	}
	return crumbs
}

// Link builds a URL in this repository, keeping the current ref.
func (v view) Link(action, path string) string {
	link := "/r/" + url.PathEscape(v.Owner) + "/" + url.PathEscape(v.Name)
	if action != "" {
		link += "/" + action
	}
	query := url.Values{"ref": {v.Ref}}
	if path != "" {
		query.Set("path", path)
	}
	return link + "?" + query.Encode()
}

func (w *Web) open(r *http.Request) (view, error) {
	// Only known repositories, so the request can't point outside the data directory
	repo, ok := w.store.Get().Repos[r.PathValue("owner")+"/"+r.PathValue("name")]
	if !ok {
		return view{}, errNotFound
	}
	v := view{Repo: repo, Dir: w.backup.RepoDir(repo), Path: strings.Trim(r.FormValue("path"), "/")}
	if _, err := os.Stat(v.Dir); err != nil {
		return v, errNotFound
	}
	var err error
	if v.Refs, err = listRefs(r.Context(), v.Dir); err != nil {
		return v, err
	}
	v.Ref, v.SHA, err = resolveRef(r.Context(), v.Dir, v.Refs, r.FormValue("ref"))
	return v, err
}

func (v view) objectType(r *http.Request) string {
	out, _, err := gitOutput(r.Context(), v.Dir, listLimit, "cat-file", "-t", v.SHA+":"+v.Path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (w *Web) browse(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if errors.Is(err, errNotFound) && v.Dir != "" && len(v.Refs) == 0 {
		w.render(rw, http.StatusOK, "tree", map[string]any{"Title": v.Key(), "V": v, "Empty": true})
		return
	}
	if err != nil {
		w.fail(rw, err)
		return
	}
	page := map[string]any{"Title": v.Key(), "V": v}
	switch v.objectType(r) {
	case "tree":
		entries, err := listTree(r.Context(), v.Dir, v.SHA, v.Path)
		if err != nil {
			w.fail(rw, err)
			return
		}
		page["Entries"] = entries
		if commits, err := listCommits(r.Context(), v.Dir, v.SHA, v.Path, 0, 1); err == nil && len(commits) > 0 {
			page["Latest"] = commits[0]
		}
		w.render(rw, http.StatusOK, "tree", page)
	case "blob":
		content, truncated, err := gitOutput(r.Context(), v.Dir, viewLimit, "cat-file", "blob", v.SHA+":"+v.Path)
		if err != nil {
			w.fail(rw, err)
			return
		}
		page["Truncated"] = truncated
		if imageType(v.Path) != "" {
			page["Image"] = true
		} else if bytes.IndexByte(content[:min(len(content), 8000)], 0) >= 0 {
			page["Binary"] = true
		} else {
			code := string(content)
			page["Code"], page["Numbers"] = code, lineNumbers(code)
			if len(code) <= highlightLimit {
				page["Lang"] = language(v.Path)
			}
		}
		w.render(rw, http.StatusOK, "blob", page)
	default:
		w.fail(rw, errNotFound)
	}
}

func (w *Web) commits(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if err != nil {
		w.fail(rw, err)
		return
	}
	pageNumber, _ := strconv.Atoi(r.FormValue("page"))
	pageNumber = min(max(pageNumber, 1), 1_000_000)
	commits, err := listCommits(r.Context(), v.Dir, v.SHA, v.Path, (pageNumber-1)*commitsPerPage, commitsPerPage+1)
	if err != nil {
		w.fail(rw, err)
		return
	}
	page := map[string]any{"Title": "Commits · " + v.Key(), "V": v, "Page": pageNumber, "Commits": commits[:min(len(commits), commitsPerPage)]}
	if pageNumber > 1 {
		page["Newer"] = pageNumber - 1
	}
	if len(commits) > commitsPerPage {
		page["Older"] = pageNumber + 1
	}
	w.render(rw, http.StatusOK, "commits", page)
}

var fullSHA = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)

func (w *Web) commit(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if err != nil {
		w.fail(rw, err)
		return
	}
	sha := r.PathValue("sha")
	if !fullSHA.MatchString(sha) {
		w.fail(rw, errNotFound)
		return
	}
	diff, truncated, err := gitOutput(r.Context(), v.Dir, viewLimit, "show", "--no-ext-diff", "--no-textconv", "--no-color",
		"--format=fuller", "--stat", "--patch", sha+"^{commit}", "--")
	if err != nil {
		w.fail(rw, errNotFound)
		return
	}
	w.render(rw, http.StatusOK, "commit", map[string]any{"Title": "Commit " + sha[:8], "V": v, "SHA": sha,
		"Truncated": truncated, "Lines": diffLines(string(diff))})
}

type issueRow struct {
	Repo Repo
	Issue
}

// issues lists those of one repository, or of all that are not archived.
func (w *Web) issues(rw http.ResponseWriter, r *http.Request) {
	page := map[string]any{"Title": "Issues"}
	var repos []Repo
	if r.PathValue("name") != "" {
		v, err := w.open(r)
		if v.Dir == "" { // Fine without any branches
			w.fail(rw, err)
			return
		}
		page["Title"], page["V"] = "Issues · "+v.Key(), v
		repos = []Repo{v.Repo}
	} else {
		for _, repo := range w.store.Get().Repos {
			if repo.Issues > 0 && !repo.Archived {
				repos = append(repos, repo)
			}
		}
	}
	var all []issueRow
	for _, repo := range repos {
		issues, err := w.backup.ListIssues(repo)
		if err != nil && (len(repos) == 1 || !errors.Is(err, errNotFound)) {
			w.fail(rw, err)
			return
		}
		for _, issue := range issues {
			all = append(all, issueRow{repo, issue})
		}
	}
	slices.SortFunc(all, func(a, b issueRow) int {
		return cmp.Or(b.Created.Compare(a.Created), b.Number-a.Number, cmp.Compare(a.Repo.Key(), b.Repo.Key()))
	})
	query := strings.TrimSpace(r.FormValue("q"))
	includes := []include{{"issues", "Issues", true}, {"pulls", "Pull requests", true}, {"open", "Open", true}, {"closed", "Closed", false}}
	defaults := slices.Clone(includes)
	if r.FormValue("filter") != "" {
		for i := range includes {
			includes[i].On = r.FormValue(includes[i].Name) != ""
		}
	}
	owners := ownersOf(repos)
	owner := pickedOwner(r, owners)
	var issues []issueRow
	for _, issue := range all {
		kind, state := includes[0], includes[3]
		if issue.PR {
			kind = includes[1]
		}
		if issue.State == "open" {
			state = includes[2]
		}
		text := issue.Title
		if page["V"] == nil {
			text += " " + issue.Repo.Key()
		}
		if kind.On && state.On && (owner == "" || issue.Repo.Owner == owner) && strings.Contains(strings.ToLower(text), strings.ToLower(query)) {
			issues = append(issues, issue)
		}
	}
	count := len(issues)
	last := max(count-1, 0)/issuesPerPage + 1
	pageNumber, _ := strconv.Atoi(r.FormValue("page"))
	pageNumber = min(max(pageNumber, 1), last)
	link := func(page int) string {
		q := r.URL.Query()
		q.Set("page", strconv.Itoa(page))
		return "?" + q.Encode()
	}
	page["Query"], page["Includes"], page["Count"], page["Total"] = query, includes, count, len(all)
	page["Issues"] = issues[(pageNumber-1)*issuesPerPage : min(pageNumber*issuesPerPage, count)]
	page["Owners"], page["Owner"] = owners, owner
	page["Filtered"] = query != "" || owner != "" || !slices.Equal(includes, defaults)
	if pageNumber > 1 {
		page["Newer"] = link(pageNumber - 1)
	}
	if pageNumber < last {
		page["Older"] = link(pageNumber + 1)
	}
	w.render(rw, http.StatusOK, "issues", page)
}

func (w *Web) issue(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if v.Dir == "" {
		w.fail(rw, err)
		return
	}
	number, err := strconv.Atoi(r.PathValue("number"))
	if err != nil {
		w.fail(rw, errNotFound)
		return
	}
	issue, link, posts, err := w.backup.ReadIssue(v.Repo, number)
	if err != nil {
		w.fail(rw, err)
		return
	}
	w.render(rw, http.StatusOK, "issue", map[string]any{"Title": issue.Title, "V": v, "Issue": issue, "Link": link, "Posts": posts})
}

// imageType returns "" for anything that isn't safe to show inline.
func imageType(name string) string {
	switch strings.ToLower(path.Ext(name)) {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".ico":
		return "image/x-icon"
	}
	return ""
}

func (w *Web) raw(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if err != nil || v.objectType(r) != "blob" {
		w.fail(rw, cmp.Or(err, errNotFound))
		return
	}
	if kind := imageType(v.Path); kind != "" {
		rw.Header().Set("Content-Type", kind)
	} else {
		attachment(rw, "application/octet-stream", path.Base(v.Path))
	}
	stream(rw, r, v.Dir, "cat-file", "blob", v.SHA+":"+v.Path)
}

func (w *Web) zip(rw http.ResponseWriter, r *http.Request) {
	v, err := w.open(r)
	if err != nil {
		w.fail(rw, err)
		return
	}
	attachment(rw, "application/zip", v.Name+".zip")
	stream(rw, r, v.Dir, "archive", "--format=zip", "--prefix="+v.Name+"/", v.SHA)
}

func attachment(rw http.ResponseWriter, kind, name string) {
	rw.Header().Set("Content-Type", kind)
	rw.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
}

func stream(rw http.ResponseWriter, r *http.Request, dir string, args ...string) {
	cmd := gitCmd(r.Context(), dir, args...)
	cmd.Stdout = rw
	if err := cmd.Run(); err != nil {
		log.Printf("git %s: %v", args[0], err)
		panic(http.ErrAbortHandler) // Makes the browser report a failed download
	}
}

type codeLine struct{ Text, Class string }

// language guesses the highlight.js name, which accepts most file extensions.
func language(name string) string {
	base := strings.ToLower(path.Base(name))
	if ext := strings.TrimPrefix(path.Ext(base), "."); ext != "" {
		return ext
	}
	return base // Dockerfile, Makefile
}

func lineNumbers(code string) string {
	var numbers strings.Builder
	count := strings.Count(strings.TrimSuffix(code, "\n"), "\n") + 1
	for i := range count {
		fmt.Fprintln(&numbers, i+1)
	}
	return numbers.String()
}

// diffLines marks added and removed lines in the output of git show.
func diffLines(diff string) []codeLine {
	var lines []codeLine
	for text := range strings.Lines(diff) {
		lines = append(lines, codeLine{Text: text}) // With the line ending, for copying
	}
	inHunk := false
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line.Text, "diff "):
			inHunk = false
			lines[i].Class = "file"
		case strings.HasPrefix(line.Text, "@@"):
			inHunk = true
			lines[i].Class = "hunk"
		case inHunk && line.Text[0] == '+':
			lines[i].Class = "add"
		case inHunk && line.Text[0] == '-':
			lines[i].Class = "del"
		}
	}
	return lines
}
