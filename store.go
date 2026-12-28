package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// Account is a GitHub user ("name"), organization ("name") or team ("org/team").
type Account struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	Token           string   `json:"token,omitempty"`
	HasDefaultToken bool     `json:"-"` // For the settings page
	Forks           bool     `json:"forks"`
	Archived        bool     `json:"archived"`
	Wikis           bool     `json:"wikis"`
	Issues          bool     `json:"issues,omitempty"`
	PullRequests    bool     `json:"pull_requests,omitempty"`
	Exclude         []string `json:"exclude,omitempty"`
	Refs            string   `json:"refs,omitempty"`
	// Days until backups of repositories missing from GitHub are deleted, 0 to keep them
	DeleteAfterDays int `json:"delete_after_days,omitempty"`
}

// Summary describes the settings in one line.
func (a Account) Summary() string {
	var with []string
	for _, option := range []struct {
		on   bool
		name string
	}{{a.Forks, "forks"}, {a.Archived, "archived"}, {a.Wikis, "wikis"}, {a.Issues, "issues"}, {a.PullRequests, "pull requests"}} {
		if option.on {
			with = append(with, option.name)
		}
	}
	var parts []string
	if len(with) > 0 {
		parts = append(parts, "includes "+strings.Join(with, ", "))
	}
	if a.Refs == RefsDefault {
		parts = append(parts, "only the default branch")
	}
	if n := len(a.Exclude); n > 0 {
		parts = append(parts, fmt.Sprintf("%d skipped", n))
	}
	if a.DeleteAfterDays > 0 {
		parts = append(parts, fmt.Sprintf("deletes after %d days", a.DeleteAfterDays))
	}
	return strings.Join(parts, " · ")
}

// Values of Account.Refs
const (
	RefsAll      = "" // Also GitHub's hidden pull request refs
	RefsBranches = "branches"
	RefsDefault  = "default"
)

// Repo is a backed up repository. Wikis are tracked as "<name>.wiki".
type Repo struct {
	Owner        string    `json:"owner"`
	Name         string    `json:"name"`
	Account      string    `json:"account"`
	Description  string    `json:"description,omitempty"`
	Private      bool      `json:"private,omitempty"`
	Fork         bool      `json:"fork,omitempty"`
	Archived     bool      `json:"archived,omitempty"`
	Missing      bool      `json:"missing,omitempty"` // No longer listed by GitHub
	MissingSince time.Time `json:"missing_since,omitzero"`
	LastSuccess  time.Time `json:"last_success,omitzero"`
	LastCheck    time.Time `json:"last_check,omitzero"` // Last successful integrity check
	Error        string    `json:"error,omitempty"`
	Size         int64     `json:"size,omitempty"`
	Issues       int       `json:"issues,omitempty"` // Number of saved issues and pull requests
}

func (r Repo) Key() string { return r.Owner + "/" + r.Name }

const (
	RunRunning = "running"
	RunOK      = "ok"
	RunFailed  = "failed"
	RunStopped = "stopped"
)

type Run struct {
	ID      string    `json:"id"`
	Trigger string    `json:"trigger"`
	Status  string    `json:"status"`
	Start   time.Time `json:"start"`
	End     time.Time `json:"end,omitzero"`
	OK      int       `json:"ok"`
	Failed  int       `json:"failed"`
}

type Data struct {
	Theme              string          `json:"theme,omitempty"`  // "light", "dark" or empty to follow the system
	Accent             string          `json:"accent,omitempty"` // Like "#6d4bc3", empty for the default
	Schedule           string          `json:"schedule"`
	OldDeleteAfterDays int             `json:"delete_after_days,omitempty"` // Now set per account
	Accounts           []Account       `json:"accounts"`
	Repos              map[string]Repo `json:"repos"`
	Runs               []Run           `json:"runs"` // Oldest first
}

// Store keeps all settings and state in a single JSON file.
type Store struct {
	mu   sync.Mutex
	path string
	data Data
}

func OpenStore(path string) (*Store, error) {
	s := &Store{path: path, data: Data{Schedule: "0 2 * * *"}}
	raw, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(raw, &s.data)
	} else if errors.Is(err, os.ErrNotExist) {
		err = os.MkdirAll(filepath.Dir(path), 0o755)
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if s.data.Repos == nil {
		s.data.Repos = map[string]Repo{}
	}
	if days := s.data.OldDeleteAfterDays; days > 0 {
		for i := range s.data.Accounts {
			s.data.Accounts[i].DeleteAfterDays = days
		}
		s.data.OldDeleteAfterDays = 0
	}
	// Nothing can be running yet, so these were cut off by a crash or restart
	for i := range s.data.Runs {
		if s.data.Runs[i].Status == RunRunning {
			s.data.Runs[i].Status = RunStopped
		}
	}
	return s, s.Update(func(*Data) error { return nil })
}

// hasIssues reports whether issues are backed up, or were before.
func (d Data) hasIssues() bool {
	if slices.ContainsFunc(d.Accounts, func(a Account) bool { return a.Issues || a.PullRequests }) {
		return true
	}
	for _, repo := range d.Repos {
		if repo.Issues > 0 {
			return true
		}
	}
	return false
}

func (d Data) owners() []string { return ownersOf(slices.Collect(maps.Values(d.Repos))) }

// ownersOf returns the GitHub users and organizations the repositories are from.
func ownersOf(repos []Repo) []string {
	set := map[string]bool{}
	for _, repo := range repos {
		set[repo.Owner] = true
	}
	return slices.Sorted(maps.Keys(set))
}

func (d Data) clone() Data {
	d.Accounts = slices.Clone(d.Accounts)
	d.Repos = maps.Clone(d.Repos)
	d.Runs = slices.Clone(d.Runs)
	return d
}

// Get returns a snapshot that is safe to read without locking.
func (s *Store) Get() Data {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.data.clone()
}

// Update applies fn and saves. Nothing changes if fn or saving fails.
func (s *Store) Update(fn func(*Data) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.data.clone()
	if err := fn(&next); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	// Contains tokens, so only the owner may read it
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		return err
	}
	s.data = next
	return nil
}
