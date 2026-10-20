package setup

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openabstractions/abstraction-provider-kit/go/abstraction/provider/engine"
)

// TestInstalledBackendsFoundFromInstallerRecord places backend packages as
// the engine installer lays them out, <name>/<version>/oa-engine.json and a
// build folder, and checks that the installed build is found with its
// program path and the tree each launch proves, while a package with
// another manifest and an absent package are left out with a reason.
func TestInstalledBackendsFoundFromInstallerRecord(t *testing.T) {
	packages, state := t.TempDir(), t.TempDir()
	program := []byte("server program")
	sum := sha256.Sum256(program)
	pin := engine.PackageFile{Path: "server.exe", Size: int64(len(program)), SHA256: hex.EncodeToString(sum[:])}
	manifest := func(name string) engine.EngineManifest {
		return engine.EngineManifest{Name: name, Version: "1", Publisher: "OpenAbstractions", Serves: []string{"abstraction.inference/chat@1"},
			Binding: backendBinding, Arguments: []engine.ArgumentGroup{}, Parts: []engine.PartShape{},
			Builds: []engine.EngineBuild{{OS: "windows", Arch: "x64", Backend: engine.EngineBackendVulkan, Targets: []string{},
				Program: "server.exe", Files: []engine.PackageFile{pin}}}}
	}
	place := func(m engine.EngineManifest, manifestText, programText []byte) {
		dir := filepath.Join(packages, m.Name, m.Version)
		build := filepath.Join(dir, buildFolder(m.Builds[0]))
		if err := os.MkdirAll(build, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "oa-engine.json"), manifestText, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(build, "server.exe"), programText, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	good, other, absent := manifest(llamaPackage), manifest(whisperPackage), manifest(kokorosPackage)
	for _, m := range []engine.EngineManifest{good} {
		text, err := enginePackageJSON(&m)
		if err != nil {
			t.Fatal(err)
		}
		place(m, text, program)
	}
	place(other, []byte("{}\n"), program)

	found, problems := findInstalledBackends(packages, state, "windows", "amd64", []engine.EngineManifest{good, other, absent})
	if len(found) != 1 || found[0].Package != llamaPackage || found[0].Program != filepath.Join(packages, llamaPackage, "1", "windows-x64-vulkan", "server.exe") || found[0].bin.Tree.Root != filepath.Dir(found[0].Program) {
		t.Fatalf("found %+v", found)
	}
	reasons := make([]string, 0, len(problems))
	for _, p := range problems {
		reasons = append(reasons, p.Error())
	}
	joined := strings.Join(reasons, "\n")
	for _, want := range []string{whisperPackage + " 1: the installed oa-engine.json", kokorosPackage + " 1 is not installed"} {
		if !strings.Contains(joined, want) {
			t.Errorf("no reason %q in:\n%s", want, joined)
		}
	}
	if err := writeBackends(state, found); err != nil {
		t.Fatal(err)
	}
	var written backendsRecord
	data, err := os.ReadFile(backendsPath(state))
	if err != nil || json.Unmarshal(data, &written) != nil || written.Version != backendsVersion || len(written.Backends) != 1 || written.Backends[0].Program != found[0].Program {
		t.Fatalf("backends.json %s: %v", data, err)
	}
}
