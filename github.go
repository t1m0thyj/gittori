package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

type GitHub struct {
	base   string
	client *http.Client
}

type apiRepo struct {
	Name          string `json:"name"`
	Description   string `json:"description"`
	Private       bool   `json:"private"`
	Fork          bool   `json:"fork"`
	Archived      bool   `json:"archived"`
	HasWiki       bool   `json:"has_wiki"`
	CloneURL      string `json:"clone_url"`
	DefaultBranch string `json:"default_branch"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

func NewGitHub(base string) *GitHub {
	return &GitHub{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 30 * time.Second}}
}

// apiError is an unsuccessful response. retry is set if a request limit was hit.
type apiError struct {
	path, status, message string
	code                  int
	retry                 time.Time
}

func (e *apiError) Error() string {
	detail := e.path + ": " + e.status
	if e.message != "" && !strings.HasSuffix(e.status, e.message) {
		detail += ", " + e.message
	}
	switch {
	case !e.retry.IsZero():
		return "GitHub's request limit is used up until " + e.retry.Local().Format("15:04") + " (" + detail + ")"
	case e.code == http.StatusUnauthorized:
		return "GitHub rejected the token, it may be wrong or expired (" + detail + ")"
	case e.code == http.StatusForbidden:
		return "GitHub refused access, check the token's permissions (" + detail + ")"
	case e.code == http.StatusNotFound:
		return "not found on GitHub, or the token has no access to it (" + detail + ")"
	}
	return "GitHub API " + detail
}

// retryTime returns the zero time if the request wasn't refused by a limit.
func retryTime(resp *http.Response) time.Time {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return time.Time{}
	}
	if seconds, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil {
		return time.Now().Add(time.Duration(seconds) * time.Second)
	}
	if reset, err := strconv.ParseInt(resp.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil && resp.Header.Get("X-RateLimit-Remaining") == "0" {
		return time.Unix(reset+1, 0)
	}
	return time.Time{}
}

var nextLink = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func (g *GitHub) get(ctx context.Context, target, token string, out any) (next string, err error) {
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var body struct {
			Message string `json:"message"`
		}
		json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&body)
		return "", &apiError{req.URL.Path, resp.Status, body.Message, resp.StatusCode, retryTime(resp)}
	}
	if m := nextLink.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
		next = m[1]
	}
	return next, json.NewDecoder(resp.Body).Decode(out)
}

// ListRepos returns every repository of a user, organization or team.
func (g *GitHub) ListRepos(ctx context.Context, a Account) ([]apiRepo, error) {
	target, err := g.reposURL(ctx, a)
	if err != nil {
		return nil, err
	}
	var all []apiRepo
	for target != "" {
		var page []apiRepo
		if target, err = g.get(ctx, target, a.Token, &page); err != nil {
			return nil, err
		}
		all = append(all, page...)
	}
	return all, nil
}

func (g *GitHub) reposURL(ctx context.Context, a Account) (string, error) {
	if org, team, ok := strings.Cut(a.Name, "/"); ok {
		return g.base + "/orgs/" + url.PathEscape(org) + "/teams/" + url.PathEscape(team) + "/repos?per_page=100", nil
	}
	name := url.PathEscape(a.Name)
	var owner struct{ Login, Type string }
	if _, err := g.get(ctx, g.base+"/users/"+name, a.Token, &owner); err != nil {
		return "", err
	}
	if owner.Type == "Organization" {
		return g.base + "/orgs/" + name + "/repos?per_page=100", nil
	}
	if a.Token != "" {
		var me struct{ Login string }
		if _, err := g.get(ctx, g.base+"/user", a.Token, &me); err != nil {
			return "", err
		}
		// Private repositories are only listed for the token's own user
		if strings.EqualFold(me.Login, owner.Login) {
			return g.base + "/user/repos?affiliation=owner&per_page=100", nil
		}
	}
	return g.base + "/users/" + name + "/repos?per_page=100", nil
}
