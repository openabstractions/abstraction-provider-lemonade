package setup

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/openabstractions/abstraction-facade/go/programfiles"
)

// A held read handle changes neither the refusal nor the kept files.
func TestPackageRetireKeepsFilesWithOrWithoutAnOpenHandle(t *testing.T) {
	skipElevatedInstall(t)
	f := newActivationFixture(t)
	ctx := context.Background()
	if err := activatePackage(ctx, f.root, "vB", "", "", false, f.steps); err != nil {
		t.Fatal(err)
	}
	tree, err := f.a.SDBackend.StagedTree(CacheDirFor(f.root, "vA"), StateDirFor(f.root, "vA"))
	if err != nil {
		t.Fatal(err)
	}
	hold, err := programfiles.NewVerifier(programfiles.Options{ACL: openFolders{}}).Launch(ctx, tree)
	if err != nil {
		t.Fatal(err)
	}
	err = RetirePackage(ctx, f.root, "vA")
	if !errors.Is(err, ErrPackageRefused) {
		hold.Release()
		t.Fatalf("a held version was retired: %v", err)
	}
	for _, kept := range []string{CacheDirFor(f.root, "vA"), ConfigDirFor(f.root, "vA")} {
		if _, err := os.Lstat(kept); err != nil {
			hold.Release()
			t.Fatalf("a refused retire removed %s: %v", kept, err)
		}
	}
	if err := hold.Release(); err != nil {
		t.Fatal(err)
	}
	if err := RetirePackage(ctx, f.root, "vA"); !errors.Is(err, ErrPackageRefused) {
		t.Fatalf("retire after the handle closed did not refuse: %v", err)
	}
	if _, err := os.Lstat(CacheDirFor(f.root, "vA")); err != nil {
		t.Fatalf("vA's cache was lost: %v", err)
	}
}
