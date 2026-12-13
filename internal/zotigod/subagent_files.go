package zotigod

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/jayyao97/zotigo/core/subagent"
	"github.com/jayyao97/zotigo/core/tools"
	"github.com/jayyao97/zotigo/internal/zotigod/sessionlog"
)

// Resolve symlinks before comparing the requested directory with the parent's
// scope. Keep profile lookup anchored to the parent, even for another checkout.
func childDirectory(parent, requested string) (string, os.FileInfo, bool, error) {
	root, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return "", nil, false, err
	}
	if !filepath.IsAbs(requested) {
		requested = filepath.Join(root, requested)
	}
	path, err := filepath.EvalSymlinks(requested)
	if err != nil {
		return "", nil, false, fmt.Errorf("invalid subagent workdir: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil || !info.IsDir() {
		return "", nil, false, errors.New("subagent workdir must be an existing directory")
	}
	raw, _ := json.Marshal(map[string]string{"workdir": path})
	call := tools.SafetyCall{WorkDir: root, Arguments: string(raw)}
	keys := []string{"workdir"}
	expanded := path != root && (!tools.IsInWorkDir(call, keys) || tools.IsSensitivePath(call, keys))
	return path, info, expanded, nil
}

// Only write below the owning workspace. Publish an entire report atomically
// without following a pre-existing file symlink or truncating a hard link.
func saveChildReport(ctx context.Context, workspace, report string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	root, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()
	dir := subagent.ReportDirectory(".")
	if err = root.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	out, err := root.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = out.Close() }()
	name := fmt.Sprintf("%x.md", sha256.Sum256([]byte(report)))
	tmp := sessionlog.NewID(".report")
	f, err := out.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	_, err = f.WriteString(report)
	if err = errors.Join(err, f.Close(), ctx.Err()); err == nil {
		err = out.Rename(tmp, name)
	}
	if err != nil {
		return "", errors.Join(err, out.Remove(tmp))
	}
	return filepath.Join(workspace, dir, name), nil
}
