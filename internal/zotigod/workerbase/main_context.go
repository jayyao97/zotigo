package workerbase

import (
	"encoding/json"
	"errors"
	"html"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/jayyao97/zotigo/core/agent/prompt"
	"github.com/jayyao97/zotigo/internal/zotigod/wire"
)

// The worker freezes the selected sections at admission. Steering and automatic
// compaction in this turn must see the same values as the original input.
type MainUserContext struct {
	builder *prompt.UserContextBuilder
	base    []prompt.ContextSection
	dir     string
	handoff string
}

func NewMainUserContext(b *prompt.UserContextBuilder, dir, handoff string) *MainUserContext {
	return &MainUserContext{builder: b, base: b.ContextSections, dir: dir, handoff: handoff}
}

func (m *MainUserContext) Reset() {
	m.builder.ContextSections = m.base
	m.builder.DeferRemoval = func(key string) bool { return strings.HasPrefix(key, mainKeyPrefix) }
}

const mainKeyPrefix = "main:"

func (m *MainUserContext) Prepare(request wire.InputRequest, previous *prompt.UserContextState, manualCompact bool) (string, int) {
	refs := request.MainContext
	// The handoff is fixed for this worker generation. Read it from the session
	// so replay after a crash also works without a fresh daemon activity query.
	if m.handoff != "" {
		refs = append([]wire.MainReference{{Key: "handoff", Status: m.handoff}}, refs...)
	}
	gaps := request.MainContextGaps
	noteErrors := make(map[string]bool)
	var extra prompt.UserContextBuilder
	extra.DeferRemoval = func(key string) bool {
		name, ok := strings.CutPrefix(key, mainKeyPrefix)
		group, _, _ := strings.Cut(name, ":")
		return ok && (gaps[group] || gaps[name] || noteErrors[name])
	}
	add := func(key, text string) {
		key = mainKeyPrefix + key
		extra.ContextSections = append(extra.ContextSections, prompt.ContextSection{
			Key: key, Tag: "main_reference", Attributes: `key="` + html.EscapeString(key) + `"`,
			Provider: func(prompt.PromptContext) string { return text },
		})
	}
	for _, ref := range refs {
		add(ref.Key, ref.Status)
	}
	notes := []string{"memory/USER.md", "memory/MEMORY.md", "working/CURRENT.md"}
	if m.dir != "" {
		if root, err := os.OpenRoot(m.dir); err == nil {
			defer func() { _ = root.Close() }()
			for _, name := range notes {
				if value, err := readMainNote(root, name); err != nil && !errors.Is(err, os.ErrNotExist) {
					noteErrors[name] = true
				} else if value != "" {
					add(name, value)
				}
			}
		} else {
			for _, name := range notes {
				noteErrors[name] = true
			}
		}
	}
	// Use the builder's own digest rules to scope transient excerpts and meter
	// just this turn's Main Agent delta, excluding ordinary workspace metadata.
	prior := previous.Clone()
	if prior != nil {
		for k := range prior.Sections {
			if !strings.HasPrefix(k, mainKeyPrefix) {
				delete(prior.Sections, k)
			}
		}
	}
	delta, next, err := extra.BuildUpdate(prompt.PromptContext{}, prior)
	if err != nil {
		return "", 0
	}
	m.builder.DeferRemoval = extra.DeferRemoval
	if manualCompact {
		// A manual compact rebuilds the index but delivers no excerpts. Keep
		// unseen references distinguishable until a normal turn delivers them.
		for i, ref := range refs {
			key := mainKeyPrefix + ref.Key
			if prior == nil || prior.Sections[key] != next.Sections[key] {
				extra.ContextSections[i].Attributes += ` excerpt="pending"`
			}
		}
	}
	m.builder.ContextSections = append(m.base[:len(m.base):len(m.base)], extra.ContextSections...)
	if manualCompact {
		return "", 0
	}
	var snapshot strings.Builder
	for _, ref := range refs {
		key := mainKeyPrefix + ref.Key
		if ref.Excerpt == "" {
			continue
		}
		if !ref.Requested && prior != nil && prior.Sections[key] == next.Sections[key] {
			continue
		}
		if snapshot.Len() == 0 {
			snapshot.WriteString(SnapshotHeader)
		} else {
			snapshot.WriteByte('\n')
		}
		snapshot.WriteString(ref.Excerpt)
	}
	return snapshot.String(), len(delta) + snapshot.Len()
}

// Memory is opt-in through three fixed files. Never follow links into another
// project or import an unbounded file into the model history.
func readMainNote(root *os.Root, name string) (string, error) {
	const maxBytes = 2048
	path := filepath.FromSlash(name)
	dir, err := root.Lstat(filepath.Dir(path))
	if err != nil || !dir.IsDir() {
		return "", err
	}
	info, err := root.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return "", err
	}
	f, err := root.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return "", err
	}
	if len(data) > maxBytes {
		data = data[:maxBytes]
		for len(data) > maxBytes-utf8.UTFMax && !utf8.Valid(data) {
			data = data[:len(data)-1]
		}
		data = append(data, []byte("\n[truncated]")...)
	}
	if !utf8.Valid(data) || strings.TrimSpace(string(data)) == "" {
		return "", nil
	}
	encoded, _ := json.Marshal(string(data))
	return string(encoded), nil
}
