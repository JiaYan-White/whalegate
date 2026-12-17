package main

import (
	"path/filepath"
	"testing"
)

func TestListenedPort(t *testing.T) {
	cases := map[string]int{
		"127.0.0.1:8787": 8787,
		"127.0.0.1:0":    0,
		":18932":         18932,
		"garbage":        0,
	}
	for in, want := range cases {
		if got := listenedPort(in); got != want {
			t.Errorf("listenedPort(%q) = %d, want %d", in, got, want)
		}
	}
}

func TestConfigDir(t *testing.T) {
	dir := t.TempDir()
	got := configDir(filepath.Join(dir, "config.yaml"))
	abs, _ := filepath.Abs(dir)
	if got != abs {
		t.Fatalf("configDir = %q, want %q", got, abs)
	}
}
