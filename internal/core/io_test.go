package core

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestConfigAndLock(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "config.toml")
	data, err := os.ReadFile("../../config.example.toml")
	if err != nil {
		t.Fatal(err)
	}
	if err = WriteFile(path, data); err != nil {
		t.Fatal(err)
	}
	c, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if c.LocalStorageLimitBytes < 1<<30 || c.DataDir == "" {
		t.Fatal("invalid example config")
	}
	c.SourceToken = "x"
	if fmt.Sprint(c) != "Config{redacted}" {
		t.Fatal("credential exposure")
	}
	if err = os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err = Load(path); err == nil {
		t.Fatal("permissive config accepted")
	}
	path = filepath.Join(root, ".controller.lock")
	lock, err := Lock(t.Context(), path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if _, err = Lock(t.Context(), path, false); !errors.Is(err, syscall.EWOULDBLOCK) {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err = Lock(ctx, path, true); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}
func TestStrictState(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := WriteFile(path, []byte("{}{}")); err != nil {
		t.Fatal(err)
	}
	if ReadJSON(path, new(any)) == nil {
		t.Fatal("accepted trailing content")
	}
	if err := WriteJSON(path, map[string]int64{"id": 9007199254740993}); err != nil {
		t.Fatal(err)
	}
	var v map[string]any
	if err := ReadJSON(path, &v); err != nil || fmt.Sprint(v["id"]) != "9007199254740993" {
		t.Fatalf("lost integer precision: %v", err)
	}
}
