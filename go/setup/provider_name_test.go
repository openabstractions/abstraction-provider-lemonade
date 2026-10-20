package setup

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
)

// The Panel and the core name this provider by the name its engine
// package's manifest declares in the catalog's copy,
// mcp-gateway/product/engine_packages_catalog.json. That name equals the
// ProviderID the provider declares and answers in setup-info.
func TestCoreNamesThisProviderByItsProviderID(t *testing.T) {
	raw, err := os.ReadFile(privateInput(t, "..", "..", "..", "..", "..", "mcp-gateway", "product", "engine_packages_catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	var catalog map[string]struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(raw, &catalog); err != nil {
		t.Fatal(err)
	}
	for _, manifest := range catalog {
		if manifest.Name == ProviderID {
			return
		}
	}
	t.Fatalf("engine_packages_catalog.json has no package manifest named this provider's ProviderID %q", ProviderID)
}

// The core's component table names the program inside this provider's engine
// package; every reviewed package runs that same program.
func TestCoreNamesThisProvidersPackageProgram(t *testing.T) {
	raw, err := os.ReadFile(privateInput(t, "..", "..", "..", "..", "..", "mcp-gateway", "product", "component_providers.json"))
	if err != nil {
		t.Fatal(err)
	}
	var table struct {
		Components []struct {
			Names          []string `json:"names"`
			PackageProgram string   `json:"package_program"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &table); err != nil {
		t.Fatal(err)
	}
	named := ""
	for _, c := range table.Components {
		if slices.Contains(c.Names, ProviderID) {
			named = c.PackageProgram
		}
	}
	if named == "" {
		t.Fatalf("component_providers.json names no package program for %s", ProviderID)
	}
	for _, p := range server.Packages {
		if p.Program != named {
			t.Errorf("package %s runs %q; the core's component table names %q", p.Version, p.Program, named)
		}
	}
}
