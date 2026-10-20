package setup

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/openabstractions/abstraction-provider-kit/go/abstraction/provider/engine"
	"github.com/openabstractions/abstraction-provider-kit/go/enginebuild"
	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
	"github.com/openabstractions/abstraction-storage/go/layout"
)

// installedBackend is one backend build the engine installer placed that
// lemonaded found at its start. Each launch proves and holds tree before
// the locked config names program.
type installedBackend struct {
	Package string `json:"package"`
	Version string `json:"version"`
	Backend string `json:"backend"`
	// Program is the absolute path of the backend's server program.
	Program string `json:"program"`
	// bin is the locked config key the build fills, with its tree.
	bin server.BackendBin
}

// InstalledBackends are the backend builds lemonaded found at its start,
// kept in memory for each launch's binding.
type InstalledBackends struct{ list []installedBackend }

// bins are the locked config keys the builds fill, each with the tree a
// launch proves and holds first.
func (b InstalledBackends) bins() []server.BackendBin {
	var out []server.BackendBin
	for _, found := range b.list {
		out = append(out, found.bin)
	}
	return out
}

// backendsVersion is the version of backends.json this provider writes.
const backendsVersion = 1

// backendsRecord is backends.json, a display record of the backends
// lemonaded found at its start. No launch reads it.
type backendsRecord struct {
	Version  int                `json:"version"`
	Backends []installedBackend `json:"backends"`
}

// backendsPath is the state folder's record of the installed backends.
func backendsPath(root string) string { return filepath.Join(root, "backends.json") }

// enginePackagesRoot is the folder the engine installer places engine
// packages in, one <name>/<version> folder each.
func enginePackagesRoot() (string, error) {
	roots, err := layout.Resolve(layout.Current())
	if err != nil {
		return "", err
	}
	return filepath.Dir(roots.Engines("packages", "x")), nil
}

// backendBinKeys is the locked config key each backend package's build
// fills, by package and backend.
var backendBinKeys = map[[2]string][2]string{
	{sdcppPackage, "vulkan"}:   {"sdcpp", "vulkan_bin"},
	{llamaPackage, "vulkan"}:   {"llamacpp", "vulkan_bin"},
	{whisperPackage, "vulkan"}: {"whispercpp", "vulkan_bin"},
	{whisperPackage, "cpu"}:    {"whispercpp", "cpu_bin"},
	{kokorosPackage, "cpu"}:    {"kokoro", "cpu_bin"},
}

// findInstalledBackends reads the installer's record of each backend
// package under packages: the folder <name>/<version> of this provider's
// version, whose oa-engine.json is this provider's manifest byte for byte,
// and each build folder for goos/goarch there. The build's files are proved
// at each launch; its record of proof is kept under root. A package that is
// absent or does not match adds an error naming why.
func findInstalledBackends(packages, root, goos, goarch string, manifests []engine.EngineManifest) ([]installedBackend, []error) {
	system, arch := goos, goarch
	if arch == "amd64" {
		arch = "x64"
	}
	records := filepath.Join(root, "backend-packages")
	var found []installedBackend
	var problems []error
	for _, m := range manifests {
		want, err := enginePackageJSON(&m)
		if err != nil {
			problems = append(problems, err)
			continue
		}
		dir := filepath.Join(packages, m.Name, m.Version)
		got, err := os.ReadFile(filepath.Join(dir, "oa-engine.json"))
		if err != nil {
			problems = append(problems, fmt.Errorf("backend %s %s is not installed: %w", m.Name, m.Version, err))
			continue
		}
		if !bytes.Equal(got, want) {
			problems = append(problems, fmt.Errorf("backend %s %s: the installed oa-engine.json is not this provider's", m.Name, m.Version))
			continue
		}
		before := len(found)
		for _, b := range m.Builds {
			if b.OS != system || b.Arch != arch {
				continue
			}
			key, ok := backendBinKeys[[2]string{m.Name, b.Backend.String()}]
			build := filepath.Join(dir, buildFolder(b))
			if _, err := os.Stat(build); err != nil || !ok {
				continue
			}
			name := m.Name + "-" + m.Version + "-" + b.Backend.String()
			tree, err := enginebuild.Tree(name, build, filepath.Join(records, name+".files"), b)
			if err != nil {
				problems = append(problems, fmt.Errorf("backend %s %s %s: %w", m.Name, m.Version, b.Backend, err))
				continue
			}
			program := filepath.Join(build, filepath.FromSlash(b.Program))
			found = append(found, installedBackend{Package: m.Name, Version: m.Version, Backend: b.Backend.String(), Program: program,
				bin: server.BackendBin{Section: key[0], Key: key[1], Program: program, Tree: tree}})
		}
		if len(found) == before {
			problems = append(problems, fmt.Errorf("backend %s %s has no installed build for %s/%s", m.Name, m.Version, goos, goarch))
		}
	}
	if len(found) != 0 {
		if err := os.MkdirAll(records, 0o700); err != nil {
			return nil, append(problems, err)
		}
	}
	return found, problems
}

// buildFolder is a build's folder in its package, as the installer names it.
func buildFolder(b engine.EngineBuild) string { return b.OS + "-" + b.Arch + "-" + b.Backend.String() }

// RecordInstalledBackends finds each backend package the engine installer
// placed for goos/goarch, writes root's backends.json as a display record
// of them, and returns them for the launches' bindings with why any other
// is left out. Each launch proves and holds a build before using it.
func RecordInstalledBackends(ctx context.Context, root, goos, goarch string) (InstalledBackends, []error) {
	packages, err := enginePackagesRoot()
	if err != nil {
		return InstalledBackends{}, []error{err}
	}
	found, problems := findInstalledBackends(packages, root, goos, goarch, enginePackages())
	if err := writeBackends(root, found); err != nil {
		problems = append(problems, err)
	}
	return InstalledBackends{list: found}, problems
}

// writeBackends replaces backends.json in one rename with found.
func writeBackends(root string, found []installedBackend) error {
	if found == nil {
		found = []installedBackend{}
	}
	data, err := json.MarshalIndent(backendsRecord{Version: backendsVersion, Backends: found}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	return writeAtomic(backendsPath(root), append(data, '\n'))
}
