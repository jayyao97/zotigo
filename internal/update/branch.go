package update

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const clientRepo = "https://github.com/jayyao97/zotigo-ui.git"
const daemonRepo = "https://github.com/jayyao97/zotigo.git"

// Accept a portable subset of refs/heads, never a refspec, URL, glob or revision expression.
var branchName = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9_./-]{0,199}$")

func validBranch(name string) bool {
	if !branchName.MatchString(name) || name == "HEAD" || strings.Contains(name, "..") || strings.HasSuffix(name, ".") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return false
		}
	}
	return true
}

func (m *Manager) validSource(channel string) bool {
	kind, name, _ := strings.Cut(channel, ":")
	return validChannel(channel) || ((kind == "branch" || kind == "paired" && m.Component == "daemon") && validBranch(name))
}

func (m *Manager) Branches(ctx context.Context) (Status, error) {
	status, err := m.Status()
	if err != nil {
		return status, err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", m.repository()).Output()
	if err != nil {
		return status, fmt.Errorf("list Git branches: %w", err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		sha, ref, _ := strings.Cut(line, "\t")
		if name, ok := strings.CutPrefix(ref, "refs/heads/"); ok && commitHash.MatchString(sha) && validBranch(name) {
			status.Branches = append(status.Branches, name)
		}
	}
	return status, nil
}

// Only inspect blobs during checks. Do not check out or execute branch code until prepare.
func (m *Manager) metadata(ctx context.Context, repo, commit string) (Manifest, string, error) {
	dir, err := os.MkdirTemp(m.directory(), "metadata-")
	if err != nil {
		return Manifest{}, "", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		return cmd.Output()
	}
	if _, err = git("init", "--bare", "-q"); err != nil {
		return Manifest{}, "", err
	}
	if _, err = git("remote", "add", "origin", repo); err != nil {
		return Manifest{}, "", err
	}
	if _, err = git("fetch", "--no-tags", "--depth=1", "--filter=blob:none", "origin", commit); err != nil {
		return Manifest{}, "", fmt.Errorf("fetch branch metadata: %w", err)
	}
	raw, err := git("show", commit+":update.json")
	if err != nil {
		return Manifest{}, "", fmt.Errorf("missing update.json: %w", err)
	}
	manifest, err := parseManifest(raw)
	if err != nil {
		return Manifest{}, "", err
	}
	if !manifest.BranchUpdates {
		return Manifest{}, "", fmt.Errorf("this revision predates Git branch updates")
	}
	if repo == daemonRepo {
		return manifest, "", nil
	}
	pin, err := git("show", commit+":daemon-version")
	if err != nil {
		return Manifest{}, "", fmt.Errorf("missing daemon-version: %w", err)
	}
	daemon := strings.TrimSpace(string(pin))
	if !commitHash.MatchString(daemon) {
		return Manifest{}, "", fmt.Errorf("branch updates require a full daemon commit in daemon-version")
	}
	return manifest, daemon, nil
}

func (m *Manager) checkBranch(ctx context.Context, s *Status) error {
	mode, name, _ := strings.Cut(s.Channel, ":")
	repo := m.repository()
	if mode == "paired" {
		repo = clientRepo
	}
	ref := "refs/heads/" + name
	out, err := exec.CommandContext(ctx, "git", "ls-remote", "--heads", repo, ref).Output()
	if err != nil {
		return fmt.Errorf("check Git branch: %w", err)
	}
	commit := ""
	for _, line := range strings.Split(string(out), "\n") {
		sha, key, _ := strings.Cut(line, "\t")
		if key == ref && commitHash.MatchString(sha) {
			commit = sha
		}
	}
	if commit == "" {
		return fmt.Errorf("branch %q not found; choose another branch or release channel", name)
	}
	// A background check of the same immutable tree only needs ls-remote.
	if s.CheckedRef == commit && s.Phase != "failed" && !s.Custom {
		resolved := commit
		if mode == "paired" {
			resolved = s.DaemonCommit
		}
		if s.Commit == resolved {
			s.Target = nil
			return nil
		}
		if s.Target != nil && s.Target.Commit == resolved {
			return nil
		}
	}
	s.CheckedRef = commit
	manifest, pin, err := m.metadata(ctx, repo, commit)
	if err != nil {
		return err
	}
	s.DaemonCommit = pin
	if mode == "paired" {
		commit = pin
		manifest, _, err = m.metadata(ctx, daemonRepo, pin)
		if err != nil {
			return fmt.Errorf("check paired daemon: %w", err)
		}
	}
	s.Target = nil
	if s.Custom || commit != s.Commit {
		s.Target = &Release{Version: manifest.Version, Commit: commit}
	}
	return nil
}

func verifyBranchBuild(prepared string, target *Release) error {
	data, err := os.ReadFile(filepath.Join(prepared, "INSTALLATION"))
	if err != nil {
		return err
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		key, value, _ := strings.Cut(line, "=")
		fields[key] = value
	}
	if fields["commit"] != target.Commit || fields["version"] != target.Version || fields["dirty"] != "false" {
		return fmt.Errorf("prepared build does not match the selected branch commit")
	}
	return nil
}
