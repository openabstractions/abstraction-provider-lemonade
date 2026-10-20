package server

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
)

// installPin is one row of Setup's install_pins.json, as far as this check
// reads it.
type installPin struct {
	ComponentID string `json:"component_id"`
	Artifact    struct {
		Version             string `json:"version"`
		Platform            string `json:"platform"`
		SHA256              string `json:"sha256"`
		TestedBackendSHA256 string `json:"tested_backend_sha256"`
		TestedModelRevision string `json:"tested_model_revision"`
	} `json:"artifact"`
}

// lemonadeInstallPins are the windows/amd64 lemonade-engine pins of the
// install_pins.json Setup ships in the same installer as this provider.
func lemonadeInstallPins(t *testing.T) []installPin {
	t.Helper()
	raw, err := os.ReadFile(privateInput(t, "..", "..", "..", "..", "..", "mcp-gateway", "product", "setup_install_pins.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record struct {
		Pins []installPin `json:"pins"`
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	var pins []installPin
	for _, pin := range record.Pins {
		if pin.ComponentID == "lemonade-engine" && pin.Artifact.Platform == "windows/amd64" {
			pins = append(pins, pin)
		}
	}
	if len(pins) == 0 {
		t.Fatal("install_pins.json records no windows/amd64 Lemonade pin")
	}
	return pins
}

// pinsMatchTable is the release gate for one installer carrying the provider
// and Setup: every Lemonade pin has a table entry with the same archive and,
// where the pin records them, the same tested backend archive and model
// revision, and every table entry has a pin.
func pinsMatchTable(pins []installPin, table []Package) error {
	known := map[string]Package{}
	for _, p := range table {
		known[p.Version] = p
	}
	pinned := map[string]bool{}
	for _, pin := range pins {
		a := pin.Artifact
		p, ok := known[a.Version]
		switch {
		case !ok:
			return fmt.Errorf("the Lemonade provider has no entry for pin %s", a.Version)
		case !strings.EqualFold(p.ArchiveSHA256, a.SHA256):
			return fmt.Errorf("the provider's %s entry names another archive than the pin", a.Version)
		case a.TestedBackendSHA256 != "" && !strings.EqualFold(p.BackendArchiveSHA256, a.TestedBackendSHA256):
			return fmt.Errorf("the provider pairs %s with another backend archive than the pin", a.Version)
		case a.TestedModelRevision != "" && p.ModelRevision != a.TestedModelRevision:
			return fmt.Errorf("the provider pairs %s with another model revision than the pin", a.Version)
		}
		pinned[a.Version] = true
	}
	for _, p := range table {
		if !pinned[p.Version] {
			return fmt.Errorf("the provider's %s entry has no windows/amd64 install pin", p.Version)
		}
	}
	return nil
}

func TestEveryLemonadeInstallPinHasAProviderEntry(t *testing.T) {
	if err := ValidTable(Packages); err != nil {
		t.Fatal(err)
	}
	if err := pinsMatchTable(lemonadeInstallPins(t), Packages); err != nil {
		t.Fatal(err)
	}
}

// The gate refuses a table entry whose pairing differs from a pin, a pin the
// table lacks, and a table entry no pin records.
func TestLemonadeInstallPinGateRefusesAMismatchedTable(t *testing.T) {
	pins := lemonadeInstallPins(t)
	current := pins[0].Artifact.Version
	for name, mutate := range map[string]func(*Package){
		"another model revision":  func(p *Package) { p.ModelRevision = strings.Repeat("1", 40) },
		"another backend archive": func(p *Package) { p.BackendArchiveSHA256 = strings.Repeat("2", 64) },
		"another archive":         func(p *Package) { p.ArchiveSHA256 = strings.Repeat("3", 64) },
		"no entry for pin":        func(p *Package) { p.Version = "v1999.1.1" },
	} {
		table := append([]Package(nil), Packages...)
		for i := range table {
			if table[i].Version == current {
				mutate(&table[i])
			}
		}
		if err := pinsMatchTable(pins, table); err == nil {
			t.Fatalf("%s passed the gate", name)
		}
	}
	extra := Packages[0]
	extra.ID, extra.Version = "lemonade-embeddable-v2026.40.0-windows-amd64", "v2026.40.0"
	if err := pinsMatchTable(pins, append(append([]Package(nil), Packages...), extra)); err == nil {
		t.Fatal("a table entry no install pin records passed the gate")
	}
}
