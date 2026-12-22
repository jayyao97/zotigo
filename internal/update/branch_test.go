package update

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBranchSourceValidation(t *testing.T) {
	daemon := fixtureManager(t)
	for _, name := range []string{"", "../main", "--help", "refs/*", "feature@{2}", "a:b", "a b", "a\nb", "foo/.git", "a.lock", "name/", "x;id", "HEAD", "a//b"} {
		if _, err := daemon.SetChannel("branch:" + name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	if (&Manager{Component: "web"}).validSource("paired:main") {
		t.Error("client cannot follow itself")
	}
}

func TestBranchUpdatePairAndReturn(t *testing.T) {
	ctx := context.Background()
	daemon := fixtureManager(t)
	client := fixtureManager(t)
	if err := os.Rename(filepath.Join(client.Prefix, "daemon"), filepath.Join(client.Prefix, "desktop")); err != nil {
		t.Fatal(err)
	}
	client.Component = "desktop"
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v %s %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	write := func(dir, name, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	create := func(branch string) string {
		dir := t.TempDir()
		git(dir, "init", "-q", "-b", branch)
		git(dir, "config", "uploadpack.allowFilter", "true")
		git(dir, "config", "uploadpack.allowAnySHA1InWant", "true")
		write(dir, "update.json", `{"version":"1.2.0-dev.10","update_protocol":1,"api_epoch":1,"data_epoch":1,"branch_updates":true}`)
		return dir
	}
	commit := func(dir string) string {
		git(dir, "add", ".")
		git(dir, "commit", "-qm", "fixture")
		return git(dir, "rev-parse", "HEAD")
	}
	backend := create("test/daemon")
	ui := create("test/desktop")
	write(backend, "install.sh", `set -eu
test "$ZOTIGO_PREPARE_BRANCH" = 1
cd "$2"
mkdir "$6/daemon/prepared"
cp update.json "$6/daemon/prepared/UPDATE.json"
printf 'version=1.2.0-dev.10\ncommit=%s\ndirty=false\n' "$(git rev-parse HEAD)" > "$6/daemon/prepared/INSTALLATION"
`)
	pin := commit(backend)
	git(backend, "tag", "v1.2.0-dev.10")
	write(ui, "daemon-version", pin)
	head := commit(ui)
	write(backend, "next", "advanced")
	newer := commit(backend)
	t.Setenv("GIT_CONFIG_COUNT", "2")
	for i, pair := range [][2]string{{backend, daemonRepo}, {ui, clientRepo}} {
		t.Setenv(fmt.Sprintf("GIT_CONFIG_KEY_%d", i), "url."+pair[0]+".insteadOf")
		t.Setenv(fmt.Sprintf("GIT_CONFIG_VALUE_%d", i), pair[1])
	}
	list, err := daemon.Branches(ctx)
	if err != nil || strings.Join(list.Branches, ",") != "test/daemon" {
		t.Fatalf("branches %+v %v", list, err)
	}
	check := func(m *Manager, channel, want string) Status {
		t.Helper()
		if _, err := m.SetChannel(channel); err != nil {
			t.Fatal(err)
		}
		s, err := m.Check(ctx)
		if err != nil || s.Target == nil || s.Target.Commit != want {
			t.Fatalf("check %+v %v", s, err)
		}
		return s
	}
	c := check(client, "branch:test/desktop", head)
	d := check(daemon, "paired:test/desktop", pin)
	if c.DaemonCommit != pin || c.CheckedRef != d.CheckedRef {
		t.Fatalf("pair %+v %+v", c, d)
	}
	s := check(daemon, "branch:test/daemon", newer)
	if _, err = daemon.StartExpected("prepare", pin); err == nil || !strings.Contains(err.Error(), "target changed") {
		t.Fatalf("stale request %v", err)
	}
	write(backend, "third", "different")
	commit(backend)
	write(daemon.current(""), "UPDATE.json", `{"version":"1.2.0-dev.10","update_protocol":1,"api_epoch":1,"data_epoch":1}`)
	if err = daemon.prepare(ctx, &s, io.Discard); err != nil {
		t.Fatal(err)
	}
	built := filepath.Join(daemon.Prefix, "daemon", "prepared")
	if err = verifyBranchBuild(built, &Release{Version: s.Version, Commit: pin}); err == nil {
		t.Fatal("accepted another same-version build")
	}
	if _, err = daemon.StartExpected("apply", pin); err == nil || !strings.Contains(err.Error(), "target changed") {
		t.Fatalf("stale apply %v", err)
	}
	// Simulate activation in the fixture prefix, without contacting a service manager.
	support := daemon.current("update-support")
	if err = os.MkdirAll(support, 0700); err != nil {
		t.Fatal(err)
	}
	write(support, "install-common.sh", "")
	write(support, "apply-update.sh", `set -eu
mv "$1/$2/current" "$1/$2/old"
mv "$1/$2/prepared" "$1/$2/current"
`)
	if err = daemon.apply(ctx, &s, io.Discard); err != nil {
		t.Fatal(err)
	}
	if s, err = daemon.Status(); err != nil || s.Phase != "completed" || !s.BranchBuild || s.Commit != newer || s.Target != nil {
		t.Fatalf("activation %+v %v", s, err)
	}
	check(daemon, "development", pin)
	git(backend, "tag", "-f", "v1.2.0-dev.10", newer)
	if s, err = daemon.Check(ctx); err != nil || s.Target != nil {
		t.Fatalf("same SHA should be reused %+v %v", s, err)
	}
	s = check(daemon, "branch:test/daemon", git(backend, "rev-parse", "HEAD"))
	s.Phase = "ready"
	if err = daemon.save(s); err != nil {
		t.Fatal(err)
	}
	ready := s.Target.Commit
	if s, err = daemon.CheckExpected(ctx, ready); err != nil || s.Phase != "ready" {
		t.Fatalf("unchanged build: %+v %v", s, err)
	}
	write(backend, "fourth", "newer")
	latest := commit(backend)
	if s, err = daemon.Check(ctx); err != nil || s.Phase != "ready" || s.Target.Commit != ready {
		t.Fatalf("automatic check replaced ready build: %+v %v", s, err)
	}
	if _, err = daemon.CheckExpected(ctx, pin); err == nil {
		t.Fatal("stale recheck accepted")
	}
	if s, err = daemon.CheckExpected(ctx, ready); err != nil || s.Phase != "idle" || s.Target == nil || s.Target.Commit != latest {
		t.Fatalf("explicit recheck: %+v %v", s, err)
	}
	git(backend, "branch", "-m", "deleted")
	if _, err = daemon.Check(ctx); err == nil {
		t.Fatal("deleted branch accepted")
	}
	if s, err = daemon.Status(); err != nil || s.Phase != "failed" || s.Target != nil || s.Commit != newer {
		t.Fatalf("stale candidate %+v %v", s, err)
	}
}
