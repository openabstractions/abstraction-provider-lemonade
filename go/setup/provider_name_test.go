package setup

import (
	"encoding/json"
	"os"
	"regexp"
	"slices"
	"testing"

	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
)

// The Panel and the core name this provider by product.Lemonade. That name
// equals the ProviderID the provider declares and answers in setup-info.
func TestCoreNamesThisProviderByItsProviderID(t *testing.T) {
	raw, err := os.ReadFile(privateInput(t, "..", "..", "..", "..", "mcp-gateway", "product", "engines.go"))
	if err != nil {
		t.Fatal(err)
	}
	found := regexp.MustCompile(`(?m)^\s*Lemonade\s*=\s*"([^"]*)"`).FindSubmatch(raw)
	if found == nil {
		t.Fatal("mcp-gateway/product/engines.go names no Lemonade provider")
	}
	if string(found[1]) != ProviderID {
		t.Fatalf("the core names this provider %q; its ProviderID is %q", found[1], ProviderID)
	}
}

// The core's component table names the program inside this provider's engine
// package; every reviewed package runs that same program.
func TestCoreNamesThisProvidersPackageProgram(t *testing.T) {
	raw, err := os.ReadFile(privateInput(t, "..", "..", "..", "..", "mcp-gateway", "product", "component_providers.json"))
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
