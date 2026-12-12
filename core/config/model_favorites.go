package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gofrs/flock"
)

type ModelFavorite struct {
	Agent           string `json:"agent"`
	Profile         string `json:"profile,omitempty"`
	Model           string `json:"model,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
}

func (f ModelFavorite) valid() bool {
	switch f.Agent {
	case "codex":
		return strings.TrimSpace(f.Model) != "" && f.Profile == ""
	case "zotigo":
		return strings.TrimSpace(f.Profile) != "" && f.Model == "" && f.ReasoningEffort == ""
	}
	return false
}

type ModelFavoritesChange struct {
	Action string          `json:"action"`
	Items  []ModelFavorite `json:"items"`
}

func (c ModelFavoritesChange) Valid() bool {
	return (c.Action == "add" || c.Action == "remove") && len(c.Items) == 1 && c.Items[0].valid()
}

type favoriteList struct {
	Items []ModelFavorite `json:"items"`
}

func (list *favoriteList) apply(change ModelFavoritesChange) {
	item := change.Items[0]
	if change.Action == "remove" {
		list.Items = slices.DeleteFunc(list.Items, func(f ModelFavorite) bool { return f == item })
	} else if !slices.Contains(list.Items, item) {
		list.Items = append(list.Items, item)
	}
}

// ModelFavorites reads the daemon's list or applies one atomic change. Keep
// this independent of config.yaml and its model editor revision.
func ModelFavorites(change *ModelFavoritesChange) ([]ModelFavorite, error) {
	dir, err := StateDir()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "model-favorites.json")
	if change != nil {
		if !change.Valid() {
			return nil, errors.New("invalid model favorites change")
		}
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		lock := flock.New(path + ".lock")
		if err = lock.Lock(); err != nil {
			return nil, err
		}
		defer func() { _ = lock.Unlock() }()
	}
	var list favoriteList
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &list); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	if change != nil {
		list.apply(*change)
		updated, err := json.Marshal(list)
		if err != nil {
			return nil, err
		}
		if err = publishModelConfig(path, updated); err != nil {
			return nil, err
		}
	}
	if list.Items == nil {
		return []ModelFavorite{}, nil
	}
	return list.Items, nil
}
