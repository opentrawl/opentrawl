package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWrittenTOMLIsPrivateAndReadBack(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	type configuration struct {
		Source string `toml:"source"`
	}
	cfg := configuration{Source: "desktop"}
	if err := WriteTOML(path, cfg, 0); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		got := info.Mode().Perm()
		t.Fatalf("mode = %o", got)
	}
	var loaded configuration
	if err := LoadTOMLFileIfPresent(path, &loaded); err != nil {
		t.Fatal(err)
	}
	if loaded != cfg {
		t.Fatalf("loaded = %+v, want %+v", loaded, cfg)
	}
}
