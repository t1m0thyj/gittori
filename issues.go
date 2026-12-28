package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Issues are kept next to the mirror in <name>.issues: one <number>.json with
// GitHub's own data per issue, and an index.json for listing and resuming.
// Pull requests are issues too, like in GitHub's API.

type issueFile struct {
	Issue          json.RawMessage   `json:"issue,omitempty"`
	Comments       []json.RawMessage `json:"comments,omitempty"`
	Reviews        []json.RawMessage `json:"reviews,omitempty"`
	ReviewComments []json.RawMessage `json:"review_comments,omitempty"`
}

type issueIndex struct {
	// Everything up to these times is saved already
	Issues         time.Time     `json:"issues_until,omitzero"`
	Comments       time.Time     `json:"comments_until,omitzero"`
	ReviewComments time.Time     `json:"review_comments_until,omitzero"`
	WithIssues     bool          `json:"with_issues"`
	WithPRs        bool          `json:"with_prs"`
	List           map[int]Issue `json:"list"`
}

type Issue struct {
	Number   int       `json:"number"`
	Title    string    `json:"title"`
	State    string    `json:"state"` // "open", "closed" or "merged"
	PR       bool      `json:"pr,omitempty"`
	Author   string    `json:"author,omitempty"`
	Labels   []string  `json:"labels,omitempty"`
	Comments int       `json:"comments,omitempty"`
	Created  time.Time `json:"created"`
	Updated  time.Time `json:"updated"`
}

// apiPost has the used fields of issues, comments, reviews and review comments.
type apiPost struct {
	ID     int64
	Number int
	Title  string
	State  string
	Body   string
	User   struct{ Login string }
	Labels []struct{ Name string }

	Comments       int
	HTMLURL        string    `json:"html_url"`
	IssueURL       string    `json:"issue_url"`
	PullRequestURL string    `json:"pull_request_url"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
	SubmittedAt    time.Time `json:"submitted_at"`
	Path           string
	DiffHunk       string `json:"diff_hunk"`
	PullRequest    *struct {
		MergedAt time.Time `json:"merged_at"`
	} `json:"pull_request"`
}

func (b *Backup) IssuesDir(r Repo) string { return filepath.Join(b.dataDir, r.Owner, r.Name+".issues") }

func (b *Backup) diskSize(r Repo) int64 { return dirSize(b.RepoDir(r)) + dirSize(b.IssuesDir(r)) }

func readJSON(path string, v any) error {
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return errNotFound
	} else if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeJSON(path string, v any) error {
	raw, err := json.MarshalIndent(v, "", " ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(path+".tmp", raw, 0o644); err != nil {
		return err
	}
	return os.Rename(path+".tmp", path)
}

func issuePath(dir string, number int) string {
	return filepath.Join(dir, strconv.Itoa(number)+".json")
}

// editIssue saves the file if edit returns true.
func editIssue(dir string, number int, edit func(*issueFile) bool) error {
	var file issueFile
	if err := readJSON(issuePath(dir, number), &file); err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if !edit(&file) {
		return nil
	}
	return writeJSON(issuePath(dir, number), file)
}

// backupIssues saves what changed since the last time. Progress is saved after
// every page, so an interrupted first run continues where it stopped.
func (b *Backup) backupIssues(ctx context.Context, a Account, r Repo, out *runLog) error {
	dir := b.IssuesDir(r)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	indexPath := filepath.Join(dir, "index.json")
	var index issueIndex
	if err := readJSON(indexPath, &index); err != nil && !errors.Is(err, errNotFound) {
		return err
	}
	if index.List == nil {
		index.List = map[int]Issue{}
	}
	if a.Issues && !index.WithIssues || a.PullRequests && !index.WithPRs {
		// Newly turned on, so older ones are needed too
		index.Issues, index.Comments, index.ReviewComments = time.Time{}, time.Time{}, time.Time{}
	}
	index.WithIssues, index.WithPRs = a.Issues, a.PullRequests
	base := b.github.base + "/repos/" + url.PathEscape(r.Owner) + "/" + url.PathEscape(r.Name)
	changed := map[int]bool{}

	err := b.syncPosts(ctx, a.Token, base+"/issues?state=all", &index.Issues, out, func(raws []json.RawMessage, posts []apiPost) error {
		for i, post := range posts {
			if pr := post.PullRequest != nil; pr && !a.PullRequests || !pr && !a.Issues {
				continue
			}
			if known, ok := index.List[post.Number]; ok && known.Updated.Equal(post.UpdatedAt) {
				continue
			}
			var reviews []json.RawMessage
			for next := ""; post.PullRequest != nil; {
				if next == "" {
					next = fmt.Sprintf("%s/pulls/%d/reviews?per_page=100", base, post.Number)
				}
				var page []json.RawMessage
				var err error
				if next, err = b.getPatiently(ctx, next, a.Token, &page, out); err != nil {
					return err
				}
				reviews = append(reviews, page...)
				if next == "" {
					break
				}
			}
			if err := editIssue(dir, post.Number, func(f *issueFile) bool {
				f.Issue, f.Reviews = raws[i], reviews
				return true
			}); err != nil {
				return err
			}
			index.List[post.Number] = summarize(post)
			changed[post.Number] = true
		}
		return writeJSON(indexPath, index)
	})
	if err != nil {
		return err
	}

	for _, kind := range []struct {
		target string
		until  *time.Time
		list   func(*issueFile) *[]json.RawMessage
	}{
		{"/issues/comments", &index.Comments, func(f *issueFile) *[]json.RawMessage { return &f.Comments }},
		{"/pulls/comments", &index.ReviewComments, func(f *issueFile) *[]json.RawMessage { return &f.ReviewComments }},
	} {
		if kind.target == "/pulls/comments" && !a.PullRequests {
			continue
		}
		err := b.syncPosts(ctx, a.Token, base+kind.target+"?", kind.until, out, func(raws []json.RawMessage, posts []apiPost) error {
			byIssue := map[int][]int{}
			for i, post := range posts {
				// Comments on both come from the same list, only their links differ
				if pr := post.PullRequestURL != "" || strings.Contains(post.HTMLURL, "/pull/"); pr && !a.PullRequests || !pr && !a.Issues {
					continue
				}
				number, err := strconv.Atoi(path.Base(cmp.Or(post.IssueURL, post.PullRequestURL)))
				if err != nil {
					return fmt.Errorf("comment %d belongs to no issue", post.ID)
				}
				byIssue[number] = append(byIssue[number], i)
			}
			for number, added := range byIssue {
				err := editIssue(dir, number, func(f *issueFile) bool {
					list := kind.list(f)
					edited := false
					for _, i := range added {
						edited = upsert(list, posts[i], raws[i]) || edited
					}
					changed[number] = changed[number] || edited
					return edited
				})
				if err != nil {
					return err
				}
			}
			return writeJSON(indexPath, index)
		})
		var status *apiError
		if errors.As(err, &status) && (status.code == http.StatusNotFound || status.code == http.StatusGone) {
			// Some repositories with issues turned off
			out.Info("%s: GitHub offers no %s", r.Key(), kind.target[1:])
		} else if err != nil {
			return err
		}
	}
	saved := 0
	for _, edited := range changed {
		if edited {
			saved++
		}
	}
	if saved > 0 {
		out.Info("%s: saved %s", r.Key(), count(saved, "new or changed issue or pull request", "new or changed issues and pull requests"))
	}
	return nil
}

// upsert adds a comment or replaces its older version, and returns whether
// anything changed.
func upsert(list *[]json.RawMessage, post apiPost, raw json.RawMessage) bool {
	for i, old := range *list {
		var saved apiPost
		if json.Unmarshal(old, &saved) == nil && saved.ID == post.ID {
			if saved.UpdatedAt.Equal(post.UpdatedAt) {
				return false
			}
			(*list)[i] = raw
			return true
		}
	}
	*list = append(*list, raw)
	return true
}

func summarize(post apiPost) Issue {
	issue := Issue{Number: post.Number, Title: post.Title, State: post.State, PR: post.PullRequest != nil, Author: post.User.Login,
		Comments: post.Comments, Created: post.CreatedAt, Updated: post.UpdatedAt}
	if issue.PR && !post.PullRequest.MergedAt.IsZero() {
		issue.State = "merged"
	}
	for _, label := range post.Labels {
		issue.Labels = append(issue.Labels, label.Name)
	}
	return issue
}

// syncPosts passes on everything updated since until, oldest first, and moves
// until forward. It asks for "since the last one seen" instead of page 2, as
// pages shift and hide entries when something is updated in the meantime.
func (b *Backup) syncPosts(ctx context.Context, token, target string, until *time.Time, out *runLog, save func([]json.RawMessage, []apiPost) error) error {
	for page := 1; ; {
		query := url.Values{"sort": {"updated"}, "direction": {"asc"}, "per_page": {"100"}, "page": {strconv.Itoa(page)}}
		if !until.IsZero() {
			query.Set("since", until.UTC().Format(time.RFC3339))
		}
		var raws []json.RawMessage
		next, err := b.getPatiently(ctx, target+"&"+query.Encode(), token, &raws, out)
		if err != nil {
			return err
		}
		if len(raws) == 0 {
			return nil
		}
		posts := make([]apiPost, len(raws))
		for i, raw := range raws {
			if err := json.Unmarshal(raw, &posts[i]); err != nil {
				return err
			}
		}
		before := *until
		if last := posts[len(posts)-1].UpdatedAt; last.After(before) {
			*until = last
			page = 1
		} else {
			page++ // A whole page was updated in the same second
		}
		if err := save(raws, posts); err != nil {
			*until = before
			return err
		}
		if next == "" {
			return nil
		}
	}
}

// getPatiently waits when GitHub's hourly request limit is used up.
func (b *Backup) getPatiently(ctx context.Context, target, token string, result any, out *runLog) (next string, err error) {
	for {
		next, err = b.github.get(ctx, target, token, result)
		var status *apiError
		if !errors.As(err, &status) || status.retry.IsZero() || time.Until(status.retry) > 2*time.Hour {
			return next, err
		}
		out.Info("Waiting until %s for GitHub's request limit", status.retry.Local().Format("15:04:05"))
		select {
		case <-time.After(time.Until(status.retry)):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
}

func (b *Backup) countIssues(r Repo) int {
	issues, _ := b.ListIssues(r)
	return len(issues)
}

// ListIssues returns the issues in no particular order.
func (b *Backup) ListIssues(r Repo) ([]Issue, error) {
	var index issueIndex
	if err := readJSON(filepath.Join(b.IssuesDir(r), "index.json"), &index); err != nil {
		return nil, err
	}
	issues := make([]Issue, 0, len(index.List))
	for _, issue := range index.List {
		issues = append(issues, issue)
	}
	return issues, nil
}

type Post struct {
	Author, Action, Body string
	Time                 time.Time
	Path                 string
	Hunk                 []codeLine
}

// ReadIssue returns an issue with its whole discussion, oldest first.
func (b *Backup) ReadIssue(r Repo, number int) (issue Issue, link string, posts []Post, err error) {
	var file issueFile
	if err := readJSON(issuePath(b.IssuesDir(r), number), &file); err != nil {
		return Issue{}, "", nil, err
	}
	if file.Issue == nil {
		return Issue{}, "", nil, errNotFound
	}
	add := func(raws []json.RawMessage, action string) {
		for _, raw := range raws {
			var p apiPost
			if err = cmp.Or(err, json.Unmarshal(raw, &p)); err != nil {
				return
			}
			post := Post{Author: p.User.Login, Action: action, Body: p.Body, Time: p.CreatedAt, Path: p.Path}
			if p.DiffHunk != "" {
				post.Hunk = diffLines(p.DiffHunk)
			}
			if action == "reviewed" {
				post.Time = p.SubmittedAt
				switch p.State {
				case "APPROVED":
					post.Action = "approved"
				case "CHANGES_REQUESTED":
					post.Action = "requested changes"
				default:
					if p.Body == "" { // Only holds review comments, which are listed anyway
						continue
					}
				}
			}
			posts = append(posts, post)
		}
	}
	var p apiPost
	if err := json.Unmarshal(file.Issue, &p); err != nil {
		return Issue{}, "", nil, err
	}
	add([]json.RawMessage{file.Issue}, "opened")
	add(file.Comments, "commented")
	add(file.Reviews, "reviewed")
	add(file.ReviewComments, "commented on")
	slices.SortStableFunc(posts, func(a, b Post) int { return a.Time.Compare(b.Time) })
	return summarize(p), p.HTMLURL, posts, err
}
