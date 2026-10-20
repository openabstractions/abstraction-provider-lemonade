package setup

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/openabstractions/abstraction-provider-kit/go/abstraction/provider/engine"
)

// TestBackendEnginePackagesMatchCommitted checks each committed backend
// oa-engine.json against the reviewed backend pins and that the engine
// package reader accepts it. OA_WRITE_ENGINE_PACKAGES=1 writes them.
func TestBackendEnginePackagesMatchCommitted(t *testing.T) {
	root := filepath.Join("..", "..", "packages")
	for _, m := range enginePackages() {
		want, err := enginePackageJSON(&m)
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(root, m.Name, "oa-engine.json")
		if os.Getenv("OA_WRITE_ENGINE_PACKAGES") == "1" {
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, want, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), want) {
			t.Fatalf("%s differs from the reviewed pins; run with OA_WRITE_ENGINE_PACKAGES=1", file)
		}
		if _, err := engine.Decode(got); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	for name, tree := range engineTrees() {
		file := filepath.Join(root, name, "oa-tree.json")
		if os.Getenv("OA_WRITE_ENGINE_PACKAGES") == "1" {
			if err := os.WriteFile(file, tree, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got, err := os.ReadFile(file)
		if err != nil || !bytes.Equal(bytes.ReplaceAll(got, []byte("\r\n"), []byte("\n")), tree) {
			t.Fatalf("%s differs from the reviewed pins: %v", file, err)
		}
	}
}
