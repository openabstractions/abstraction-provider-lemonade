package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	engine "github.com/openabstractions/abstraction-provider-kit/go/abstraction/provider/engine"
)

// TestPackageManifestPinsTheCurrentPackage decodes the package's oa-engine.json
// with the provider kit's reader and checks its build against the newest
// reviewed package this provider runs: archive digest, program and every file.
func TestPackageManifestPinsTheCurrentPackage(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "package", "oa-engine.json"))
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := engine.Decode(raw)
	if err != nil {
		t.Fatal(err)
	}
	current := Packages[len(Packages)-1]
	if manifest.Version != strings.ReplaceAll(current.Version, "+", "-") || len(manifest.Builds) != 1 {
		t.Fatalf("manifest %s with %d builds; current package %s", manifest.Version, len(manifest.Builds), current.Version)
	}
	build := manifest.Builds[0]
	if build.Archive == nil || build.Archive.SHA256 != current.ArchiveSHA256 || build.Program != current.Program {
		t.Fatalf("build %+v does not pin package %s", build, current.ID)
	}
	if len(build.Files) != len(current.Manifest.Files) {
		t.Fatalf("%d files, package has %d", len(build.Files), len(current.Manifest.Files))
	}
	for i, f := range current.Manifest.Files {
		got := build.Files[i]
		if got.Path != f.Name || got.Size != f.Size || got.SHA256 != f.SHA256 {
			t.Fatalf("file %d is %+v, package has %+v", i, got, f)
		}
	}
}
