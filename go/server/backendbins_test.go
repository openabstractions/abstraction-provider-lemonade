package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-facade/go/programfiles"
)

func mustLock(t *testing.T, locked func(string) ([]byte, error), models string) []byte {
	t.Helper()
	data, err := locked(models)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestPrivateConfigAcceptsOnlyRecordedBackendPaths checks the launch's
// config comparison: the config with the recorded program is accepted, a
// lock differing only in backend programs is replaced by the current one,
// and any other change is refused.
func TestPrivateConfigAcceptsOnlyRecordedBackendPaths(t *testing.T) {
	base := t.TempDir()
	models := filepath.Join(base, "models")
	program := filepath.Join(base, "llama-server.exe")
	locked := LockedConfigWithBackends(LockedConfig, []BackendBin{{Section: "llamacpp", Key: "vulkan_bin", Program: program}})
	dir := filepath.Join(base, "config")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateConfigWith(dir, models, locked); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateConfigWith(dir, models, locked); err != nil {
		t.Fatalf("the recorded path was refused: %v", err)
	}
	plain, err := LockedConfig(models)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), plain, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateConfigWith(dir, models, locked); err != nil {
		t.Fatalf("a lock from before the backend was installed was not replaced: %v", err)
	}
	other := LockedConfigWithBackends(LockedConfig, []BackendBin{{Section: "llamacpp", Key: "vulkan_bin", Program: filepath.Join(base, "other.exe")}})
	if err := checkPrivateConfigWith(dir, models, other); err != nil {
		t.Fatalf("another recorded path: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "config.json")); string(got) != string(mustLock(t, other, models)) {
		t.Fatal("the config is not the current recorded lock")
	}
	tampered := []byte(strings.Replace(string(mustLock(t, other, models)), `"offline":true`, `"offline":false`, 1))
	if err := os.WriteFile(filepath.Join(dir, "config.json"), tampered, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkPrivateConfigWith(dir, models, other); !errors.Is(err, ErrLockedConfig) {
		t.Fatalf("a changed lock: %v", err)
	}
	if _, err := LockedConfigWithBackends(LockedConfig, []BackendBin{{Section: "llamacpp", Key: "args", Program: program}})(models); !errors.Is(err, ErrLockedConfig) {
		t.Fatalf("a non-bin key: %v", err)
	}
}

// TestLaunchProvesAndHoldsInstalledBackends holds an installed backend
// build through the shared verifier, and the launch's locked config names
// its program. After a file changes, the launch goes on: the key stays
// "builtin", the changed build is not held, and one log line names the
// package and the reason.
func TestLaunchProvesAndHoldsInstalledBackends(t *testing.T) {
	base := t.TempDir()
	build := filepath.Join(base, "build")
	if err := os.Mkdir(build, 0o700); err != nil {
		t.Fatal(err)
	}
	body := []byte("server program")
	program := filepath.Join(build, "llama-server.exe")
	if err := os.WriteFile(program, body, 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	tree := programfiles.Tree{Name: "lemonade-llama.cpp", Root: build, Record: filepath.Join(base, "llama.files"),
		Manifest: programfiles.Manifest{Files: []programfiles.File{{Path: "llama-server.exe", Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}}}}
	bins := []BackendBin{{Section: "llamacpp", Key: "vulkan_bin", Program: program, Tree: tree}}
	cfg := Config{CacheDir: filepath.Join(base, "cache"), StateDir: filepath.Join(base, "state"), BackendBins: bins}
	models := filepath.Join(base, "models")
	escaped := strings.ReplaceAll(program, `\`, `\\`)
	s := &Server{files: programfiles.NewVerifier(programfiles.Options{})}
	release, held, err := s.holdFiles(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if lock := mustLock(t, LockedConfigWithBackends(LockedConfig, held.bins), models); len(held.bins) != 1 || !strings.Contains(string(lock), escaped) {
		t.Fatalf("the held backend is not named: %d %s", len(held.bins), lock)
	}
	if err := release(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { programfiles.Unlock(build) })
	if err := programfiles.Unlock(build); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(program, []byte("server progran"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	release, held, err = s.holdFiles(t.Context(), cfg)
	if err != nil {
		t.Fatalf("a changed backend refused the launch: %v", err)
	}
	defer release()
	lock := mustLock(t, LockedConfigWithBackends(LockedConfig, held.bins), models)
	if len(held.bins) != 0 || strings.Contains(string(lock), escaped) || string(lock) != string(mustLock(t, LockedConfig, models)) {
		t.Fatalf("a changed backend is named: %s", lock)
	}
	if n := strings.Count(logged.String(), "installed backend lemonade-llama.cpp left out of this launch"); n != 1 {
		t.Fatalf("log lines %d:\n%s", n, logged.String())
	}
}
