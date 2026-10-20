//go:build windows

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity"
)

// engineRequest sends a diagnostic request with this launch's API key over
// the bound client. Only these opt-in live tests use it; OA callers reach
// Lemonade through HTTP(), which forwards the image routes alone.
func (s *Server) engineRequest(req *http.Request) (*http.Response, error) {
	s.mu.Lock()
	client, key := s.client, s.keys.api
	s.mu.Unlock()
	if client == nil || key == "" {
		return nil, ErrUnavailable
	}
	req.Header.Set("Authorization", "Bearer "+key)
	return client.Do(req)
}

// This opt-in check gives the process a scratch package, private state and a
// fresh port. It then reads inventory through the provider's bound client.
func TestLiveApprovedBinary(t *testing.T) {
	program := os.Getenv("OA_LEMONADE_TEST_BINARY")
	if program == "" {
		t.Skip("set OA_LEMONADE_TEST_BINARY to a reviewed checkout binary")
	}
	program, err := filepath.Abs(program)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if deadline, ok := t.Deadline(); ok {
		// stopLocked can spend the shutdown request, grace, process handle
		// capture and exit wait before confirming a ready tree's exit.
		// After failed Start, Close can wait for the already-terminating
		// tree a second time without repeating handle capture.
		const request, forceCapture, forceJoin = 20 * time.Second, 20 * time.Second, 25 * time.Second
		const readyClose = request + defaultShutdownGrace + forceCapture + forceJoin
		const failedStartAndClose = forceCapture + 2*forceJoin
		const cleanupReserve = max(readyClose, failedStartAndClose) + time.Second
		workDeadline := deadline.Add(-cleanupReserve)
		if !time.Now().Before(workDeadline) {
			t.Fatalf("test deadline does not leave %v for contained Lemonade shutdown", cleanupReserve)
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, workDeadline)
		defer cancel()
	}
	state := t.TempDir()
	staged := filepath.Join(state, "package")
	cfg := Config{
		RuntimeEndpoint: os.Getenv("OA_LEMONADE_TEST_RUNTIME_ENDPOINT"),
		CacheDir:        filepath.Join(state, "cache"), ConfigDir: filepath.Join(state, "config"),
		ModelsDir: filepath.Join(state, "models"), StateDir: filepath.Join(state, "engine-files"),
		TempDir: filepath.Join(state, "temp"), Port: freePort(t), Models: []string{"Flux-2-Klein-4B"},
	}
	if os.Getenv("OA_LEMONADE_TEST_REQUIRE_PINNED") == "1" {
		var failures error
		for _, pkg := range Packages {
			if !identity.SamePathName(filepath.Base(program), pkg.Program) {
				continue
			}
			if err := programfiles.Verify(ctx, pkg.Manifest.Name, filepath.Dir(program), pkg.Manifest.files()); err != nil {
				failures = errors.Join(failures, err)
				continue
			}
			if err := stageLivePackage(ctx, filepath.Dir(program), staged, pkg.Manifest); err != nil {
				t.Fatal(err)
			}
			cfg.Program = filepath.Join(staged, pkg.Program)
			cfg.ProgramSHA256, cfg.Package = pkg.ProgramSHA256, pkg.Manifest
			cfg.SDBackend, cfg.LlamaBackend, cfg.LockedConfig = pkg.SDBackend, pkg.LlamaBackend, pkg.Config
			t.Logf("Lemonade launch and health for catalog package %s", pkg.ID)
			break
		}
		if cfg.ProgramSHA256 == "" {
			t.Fatalf("no catalog pin matched the selected Lemonade package: %v", failures)
		}
	} else {
		if err := programfiles.CheckPlainPath(program); err != nil {
			t.Fatal(err)
		}
		if err := stageLiveCustomPackage(ctx, filepath.Dir(program), staged); err != nil {
			t.Fatal(err)
		}
		cfg.Program = filepath.Join(staged, filepath.Base(program))
		t.Log("Lemonade launch and health for a custom binary")
	}
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("contained Lemonade shutdown: %v", err)
		}
		s.mu.Lock()
		ownsTree := s.proc != nil
		s.mu.Unlock()
		if cfg.Package.Name != "" && !ownsTree {
			if err := restoreLivePackageACL(staged); err != nil {
				t.Errorf("restore scratch package permissions: %v", err)
			}
		}
	})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.Base()+"/api/v1/models?show_all=true", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := s.engineRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("model inventory status %d", resp.StatusCode)
	}
	var inventory struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&inventory); err != nil {
		t.Fatal(err)
	}
	for _, model := range inventory.Data {
		if model.ID == "Flux-2-Klein-4B" {
			return
		}
	}
	ids := make([]string, 0, len(inventory.Data))
	for _, model := range inventory.Data {
		ids = append(ids, model.ID)
	}
	t.Fatalf("pinned build did not advertise built-in Flux-2-Klein-4B; ids=%v", ids)
}

// stageLivePackage copies only catalog-pinned bytes from ordinary held paths.
// The provider later proves the private copy and applies its normal package ACL.
func stageLivePackage(ctx context.Context, source, target string, manifest PackageManifest) (err error) {
	placed := make([]programfiles.Placed, 0, len(manifest.Files))
	for _, member := range manifest.Files {
		placed = append(placed, programfiles.Placed{
			Path: filepath.Join(source, filepath.FromSlash(member.Name)), Size: member.Size, SHA256: member.SHA256,
		})
	}
	verifier := programfiles.NewVerifier(programfiles.Options{})
	held, err := verifier.LaunchPlaced(ctx, manifest.Name, placed, filepath.Join(filepath.Dir(target), "source.files"))
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, held.Release()) }()
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	heldPaths := held.Paths()
	for index, member := range manifest.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(target, filepath.FromSlash(member.Name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			return err
		}
		if err := copyLivePackageFile(ctx, heldPaths[index], path); err != nil {
			return err
		}
	}
	return programfiles.Verify(ctx, manifest.Name, target, manifest.files())
}

func stageLiveCustomPackage(ctx context.Context, source, target string) error {
	if identity.PathNameWithin(target, source) {
		return fmt.Errorf("custom Lemonade package contains the scratch destination: %s", source)
	}
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		destination := filepath.Join(target, relative)
		if entry.IsDir() {
			return os.MkdirAll(destination, 0700)
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("custom Lemonade package member is not a regular file: %s", relative)
		}
		return copyLivePackageFile(ctx, path, destination)
	})
}

func copyLivePackageFile(ctx context.Context, source, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	output, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.Join(err, input.Close())
	}
	// Keep both file fast paths out of the copy so it checks the caller
	// between bounded reads instead of delegating the whole file to the OS.
	reader := livePackageReader{ctx: ctx, source: input}
	_, err = io.CopyBuffer(struct{ io.Writer }{output}, reader, make([]byte, 32<<10))
	return errors.Join(err, ctx.Err(), output.Close(), input.Close())
}

type livePackageReader struct {
	ctx    context.Context
	source io.Reader
}

func (r livePackageReader) Read(buffer []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.source.Read(buffer)
}

func restoreLivePackageACL(root string) error {
	sid, err := programfiles.AccountSID()
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return programfiles.SetFolderACL(path, sid, programfiles.FullControl)
		}
		return nil
	})
}
