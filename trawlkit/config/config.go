package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

func LoadTOMLFileIfPresent[Configuration any](path string, destination *Configuration) error {
	data, err := os.ReadFile(ExpandHome(path))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if err := toml.Unmarshal(data, destination); err != nil {
		return fmt.Errorf("parse toml %s: %w", path, err)
	}
	return nil
}

func WriteTOML(path string, src any, perm os.FileMode) error {
	resolved := ExpandHome(path)
	if err := os.MkdirAll(filepath.Dir(resolved), 0o755); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := toml.Marshal(src)
	if err != nil {
		return fmt.Errorf("marshal toml: %w", err)
	}
	if perm == 0 {
		perm = 0o600
	}
	return os.WriteFile(resolved, data, perm)
}

func ExpandHome(path string) string {
	path = strings.TrimSpace(path)
	if path == "" || path == "~" {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		if path == "~" {
			return home
		}
		return path
	}
	if strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		return filepath.Join(home, path[2:])
	}
	return path
}
