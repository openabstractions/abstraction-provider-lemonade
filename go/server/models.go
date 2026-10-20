package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"path/filepath"
	"slices"
	"strings"

	registration "github.com/openabstractions/abstraction-facade/go/abstraction/facade/registration"
	"github.com/openabstractions/abstraction-provider-kit/go/sdcpp"
)

// DeclareEngineFacts selects exact entries from the reviewed recipe table.
// Unknown models retain unknown engine/object associations.
func DeclareEngineFacts(facet *registration.ProviderFacet) {
	declareImageFacts(facet)
	// The reviewed speech models are installed by hash too: each file of the
	// pinned revision is one recipe object, named by its file stem.
	for _, speech := range []struct {
		modality string
		model    SpeechModel
		engine   registration.EngineFact
	}{
		{"transcription", WhisperLargeV3TurboModel, registration.EngineFact{ID: "whispercpp", Name: "whisper.cpp"}},
		{"speech", KokoroV1Model, registration.EngineFact{ID: "kokoros", Name: "Kokoros"}},
	} {
		if !slices.Contains(facet.Models, registration.ScopedModel{Modality: speech.modality, Model: speech.model.Name}) {
			continue
		}
		recipe := registration.ModelRecipe{Model: speech.model.Name, Engine: speech.engine.ID, Modalities: []string{speech.modality}}
		for _, file := range speech.model.Files {
			recipe.Objects = append(recipe.Objects, registration.RecipeObject{Role: speechRole(file.Name), Digest: "sha256:" + file.SHA256})
		}
		facet.Engines = append(facet.Engines, speech.engine)
		facet.Recipes = append(facet.Recipes, recipe)
	}
}

// speechRole names a speech file's recipe role: the model's weights are
// main, every other file its stem (index, voices).
func speechRole(name string) string {
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	switch {
	case strings.HasPrefix(stem, "ggml-") || strings.HasPrefix(stem, "kokoro-"):
		return "main"
	case strings.HasPrefix(stem, "voices"):
		return "voices"
	}
	return stem
}

func declareImageFacts(facet *registration.ProviderFacet) {
	for _, scoped := range facet.Models {
		if scoped.Modality != "image" {
			continue
		}
		for _, model := range ImageModels {
			if model.ID != scoped.Model {
				continue
			}
			recipe := registration.ModelRecipe{Model: model.ID, Engine: "sdcpp", Modalities: []string{"image"}}
			for _, file := range model.Files {
				recipe.Objects = append(recipe.Objects, registration.RecipeObject{Role: file.Role, Digest: "sha256:" + file.SHA256})
			}
			if len(recipe.Objects) == 0 {
				continue
			}
			if len(facet.Recipes) == 0 {
				facet.Engines = append(facet.Engines, registration.EngineFact{ID: "sdcpp", Name: "Lemonade sd.cpp"})
			}
			facet.Recipes = append(facet.Recipes, recipe)
		}
	}
}

// ErrImageModel reports a picture model declaration that is incomplete or
// outside the reviewed bounds. A weight file that is no safetensors or GGUF
// file also wraps ErrWeightFormat.
var ErrImageModel = errors.New("lemonade: invalid picture model declaration")

// ModelFile is one weight file of a picture model, pinned to an exact Hugging
// Face repository revision by the hub's LFS oid (its SHA-256) and size.
// Role is the Lemonade checkpoint role: main, text_encoder or vae.
type ModelFile struct {
	Role       string
	Repository string
	Revision   string
	Path       string
	Bytes      int64
	SHA256     string
}

// CacheFolder is the file's repository folder under Lemonade's models
// folder, in the Hugging Face cache layout Lemonade reads.
func (f ModelFile) CacheFolder() string {
	return "models--" + strings.ReplaceAll(f.Repository, "/", "--")
}

// CachePath is the file's path under Lemonade's models folder.
func (f ModelFile) CachePath() string {
	return filepath.Join(f.CacheFolder(), "snapshots", f.Revision, filepath.FromSlash(f.Path))
}

// ImagePreset is a model's generation defaults, written as the image_defaults
// of its Lemonade registry entry. Lemonade applies each value a request leaves
// out (sdcpp_server.cpp build_extra_args and resolve_size). Sampler and
// FlowShift are omitted from the entry when empty or zero.
//
// EngineFlags are sd-server options for this model alone, written as the
// entry's recipe_options.sdcpp_args, which Lemonade appends to the sd-server
// command line when it loads the model (sdcpp_server.cpp load). Only flags in
// reviewedEngineFlags are admitted, each once, separated by single spaces.
type ImagePreset struct {
	Steps         int
	CFGScale      float64
	Width, Height int
	Sampler       string
	FlowShift     float64
	EngineFlags   string
}

// reviewedEngineFlags are the per-model sd-server options the coordinator
// reviewed on 2026-10-01 (Lemonade's catalogue sets both for Qwen-Image):
// --diffusion-fa selects flash attention in the diffusion model, which
// Lemonade already passes on Vulkan, and --offload-to-cpu keeps weights in
// system memory until use. Both take no value and change only the attention
// kernel and memory placement; neither names a path, address or port, and
// neither is among the listener and model options the stable-diffusion.cpp
// and Lemonade reviews constrain.
var reviewedEngineFlags = map[string]bool{"--diffusion-fa": true, "--offload-to-cpu": true}

func validEngineFlags(flags string) bool {
	if flags == "" {
		return true
	}
	words := strings.Split(flags, " ")
	seen := map[string]bool{}
	for _, word := range words {
		if !reviewedEngineFlags[word] || seen[word] {
			return false
		}
		seen[word] = true
	}
	return true
}

// samplers are stable-diffusion.cpp's sample methods.
var samplers = map[string]bool{
	"euler": true, "euler_a": true, "heun": true, "dpm2": true, "dpm++2s_a": true, "dpm++2m": true, "dpm++2mv2": true,
	"ipndm": true, "ipndm_v": true, "lcm": true, "ddim_trailing": true, "tcd": true,
}

func (p ImagePreset) valid() bool {
	return p.Steps >= 1 && p.Steps <= 150 && p.CFGScale >= 0 && p.CFGScale <= 30 && sdcpp.CheckSize(p.Width, p.Height) == nil &&
		(p.Sampler == "" || samplers[p.Sampler]) && p.FlowShift >= 0 && p.FlowShift <= 20 && validEngineFlags(p.EngineFlags)
}

// ModelLicense is what Setup shows before a model download: the licence's
// SPDX name, its text's address and one sentence on its terms.
type ModelLicense struct {
	Name string
	URL  string
	Text string
}

// ImageModel is one picture model the provider declares for Lemonade's
// sd.cpp recipe: the OA model ID apps name, its pinned weight files, its
// preset, its licence and the model card Setup links. Edit is true for a
// model whose card offers reference-image editing.
type ImageModel struct {
	ID      string
	Title   string
	Source  string
	Files   []ModelFile
	Preset  ImagePreset
	License ModelLicense
	Edit    bool
}

const apacheLicenseURL = "https://www.apache.org/licenses/LICENSE-2.0"

// imageModelRuntime holds the model cards and runtime presets for the
// picture rows in models.json. The first entry is Setup's starter. Preserve
// Lemonade 2026.39.1's defaults and the reviewed Qwen-Image engine flags.
var imageModelRuntime = []ImageModel{
	{
		ID: "user.LocalApprovedKlein", Source: "https://huggingface.co/black-forest-labs/FLUX.2-klein-4B",
		Preset: ImagePreset{Steps: 4, CFGScale: 1, Width: 512, Height: 512},
		License: ModelLicense{URL: apacheLicenseURL,
			Text: "Black Forest Labs publishes FLUX.2 [klein] 4B and the FLUX.2 autoencoder, and Qwen the Qwen3-4B text encoder, each under the Apache License 2.0; Comfy-Org repackages the three files. The licence permits commercial use, changes and redistribution with the licence and notices kept."},
		Edit: true,
	},
	{
		ID: "user.Z-Image-Turbo", Source: "https://huggingface.co/Tongyi-MAI/Z-Image-Turbo",
		Preset: ImagePreset{Steps: 9, CFGScale: 1, Width: 1024, Height: 1024},
		License: ModelLicense{URL: apacheLicenseURL,
			Text: "Tongyi-MAI publishes Z-Image-Turbo, Black Forest Labs the FLUX.1 autoencoder and Qwen the Qwen3-4B text encoder, each under the Apache License 2.0; Comfy-Org repackages the three files. The licence permits commercial use, changes and redistribution with the licence and notices kept."},
	},
	{
		ID: "user.Qwen-Image-2512", Source: "https://huggingface.co/Qwen/Qwen-Image-2512",
		Preset: ImagePreset{Steps: 20, CFGScale: 2.5, Width: 512, Height: 512, Sampler: "euler", FlowShift: 3, EngineFlags: "--diffusion-fa --offload-to-cpu"},
		License: ModelLicense{URL: apacheLicenseURL,
			Text: "Qwen publishes Qwen-Image-2512, its autoencoder and the Qwen2.5-VL-7B-Instruct text encoder under the Apache License 2.0; Unsloth quantises the model and the encoder to GGUF, and Comfy-Org repackages the autoencoder. The licence permits commercial use, changes and redistribution with the licence and notices kept."},
	},
}

// FindImageModel returns the declared model whose ID is id.
func FindImageModel(id string) (ImageModel, bool) {
	for _, m := range ImageModels {
		if m.ID == id {
			return m, true
		}
	}
	return ImageModel{}, false
}

// RegistryName is the model's key in Lemonade's user_models.json; Lemonade
// lists it as the model ID.
func (m ImageModel) RegistryName() string { return strings.TrimPrefix(m.ID, "user.") }

// Bytes is the total size of the model's files.
func (m ImageModel) Bytes() int64 {
	var total int64
	for _, f := range m.Files {
		total += f.Bytes
	}
	return total
}

// RegistryEntry is the model's Lemonade user_models.json entry: the sd.cpp
// recipe, each checkpoint as `<repository>:<path>`, the size in gigabytes to
// one decimal, and the preset as image_defaults.
func (m ImageModel) RegistryEntry() map[string]any {
	checkpoints := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		checkpoints[f.Role] = f.Repository + ":" + f.Path
	}
	defaults := map[string]any{"steps": m.Preset.Steps, "cfg_scale": m.Preset.CFGScale, "width": m.Preset.Width, "height": m.Preset.Height}
	if m.Preset.Sampler != "" {
		defaults["sampling_method"] = m.Preset.Sampler
	}
	if m.Preset.FlowShift != 0 {
		defaults["flow_shift"] = m.Preset.FlowShift
	}
	entry := map[string]any{
		"source": "huggingface", "recipe": "sd-cpp", "size": math.Round(float64(m.Bytes())/1e8) / 10,
		"checkpoints": checkpoints, "image_defaults": defaults,
	}
	if m.Preset.EngineFlags != "" {
		entry["recipe_options"] = map[string]any{"sdcpp_args": m.Preset.EngineFlags}
	}
	return entry
}

// checkRecipeOptions admits a registry entry's recipe_options only as exactly
// {"sdcpp_args": <flags>} for a declared model whose preset names those
// reviewed engine flags.
func checkRecipeOptions(name string, raw json.RawMessage) error {
	var declared ImageModel
	for _, m := range ImageModels {
		if m.RegistryName() == name {
			declared = m
		}
	}
	var options map[string]json.RawMessage
	var flags string
	if declared.Preset.EngineFlags == "" || json.Unmarshal(raw, &options) != nil || len(options) != 1 ||
		json.Unmarshal(options["sdcpp_args"], &flags) != nil || flags != declared.Preset.EngineFlags || !validEngineFlags(flags) {
		return fmt.Errorf("%w: model %s recipe_options", ErrWeightFormat, name)
	}
	return nil
}

var modelRoles = map[string]bool{"main": true, "text_encoder": true, "vae": true}

// Valid refuses a declaration with an ID outside "user.<name>", a weight
// file that is no safetensors or GGUF file, a file without an exact revision,
// SHA-256 and size, a role other than one each of main, text_encoder and vae,
// a preset outside the reviewed bounds, or a licence without its terms.
func (m ImageModel) Valid() error {
	name := m.RegistryName()
	if !strings.HasPrefix(m.ID, "user.") || name == "" || len(m.ID) > 128 || !safeName(name) || m.Title == "" || !strings.HasPrefix(m.Source, "https://") {
		return fmt.Errorf("%w: model ID %q", ErrImageModel, m.ID)
	}
	roles := map[string]bool{}
	for _, f := range m.Files {
		if !WeightFileAllowed(f.Path) {
			return fmt.Errorf("%w: %w: %s", ErrImageModel, ErrWeightFormat, f.Path)
		}
		owner, repo, ok := strings.Cut(f.Repository, "/")
		if !modelRoles[f.Role] || roles[f.Role] || !ok || !safeName(owner) || !safeName(repo) || len(f.Revision) != 40 || !lowerHex(f.Revision) ||
			!hex64(f.SHA256) || f.Bytes < 1 || !fs.ValidPath(f.Path) || strings.ContainsAny(f.Path, `\:`) {
			return fmt.Errorf("%w: %s file %q", ErrImageModel, m.ID, f.Path)
		}
		roles[f.Role] = true
	}
	if !roles["main"] {
		return fmt.Errorf("%w: %s has no main weights", ErrImageModel, m.ID)
	}
	if !m.Preset.valid() {
		return fmt.Errorf("%w: %s preset", ErrImageModel, m.ID)
	}
	if m.License.Name == "" || m.License.Text == "" || !strings.HasPrefix(m.License.URL, "https://") {
		return fmt.Errorf("%w: %s licence", ErrImageModel, m.ID)
	}
	return nil
}

// ValidImageModels refuses an invalid entry or two entries with one ID.
func ValidImageModels(models []ImageModel) error {
	seen := map[string]bool{}
	for _, m := range models {
		if err := m.Valid(); err != nil {
			return err
		}
		if seen[strings.ToLower(m.ID)] {
			return fmt.Errorf("%w: %s declared twice", ErrImageModel, m.ID)
		}
		seen[strings.ToLower(m.ID)] = true
	}
	return nil
}

// safeName admits letters, digits, '.', '_' and '-', starting with a letter
// or digit.
func safeName(s string) bool {
	if s == "" || len(s) > 96 {
		return false
	}
	for i, r := range s {
		alnum := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
		if !alnum && (i == 0 || !strings.ContainsRune("._-", r)) {
			return false
		}
	}
	return true
}

func lowerHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
