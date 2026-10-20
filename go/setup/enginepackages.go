package setup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"sort"

	"github.com/openabstractions/abstraction-provider-kit/go/abstraction/provider/engine"
	"github.com/openabstractions/abstraction-provider-kit/go/enginebuild"
)

// Engine package names of the backends Lemonade's server runs. They differ
// from OA's own builds, which pin other versions.
const (
	sdcppPackage   = "lemonade-stable-diffusion.cpp"
	llamaPackage   = "lemonade-llama.cpp"
	whisperPackage = "lemonade-whisper.cpp"
	kokorosPackage = "lemonade-kokoros"
)

// backendBinding is how each backend package is reached: Lemonade's server
// starts it and serves its HTTP.
var backendBinding = engine.EngineBinding{Kind: engine.EngineBindingKindHTTPInherited,
	Reason: "Lemonade's server starts this backend and serves it over HTTP"}

type backendBuild struct {
	archive backendArchive
	backend engine.EngineBackend
	program string
	url     string
	review  string
}

type backendPackage struct {
	name   string
	serves []string
	// engines are the EngineFact ids the package provides.
	engines []string
	builds  []backendBuild
}

var backendPackages = []backendPackage{
	{name: sdcppPackage, serves: []string{"abstraction.inference/image@1"}, engines: []string{"sdcpp"}, builds: []backendBuild{
		{vulkanArchive, engine.EngineBackendVulkan, "sd-server.exe", VulkanBackendURL, "research/security-reviews/stable-diffusion.cpp-master-843-462d675.md"}}},
	{name: llamaPackage, serves: []string{"abstraction.inference/chat@1"}, builds: []backendBuild{
		{llamaArchive, engine.EngineBackendVulkan, "llama-server.exe", LlamaBackendURL, "research/security-reviews/llama.cpp-b10825-win-vulkan-x64.md"}}},
	{name: whisperPackage, serves: []string{"abstraction.inference/transcription@1"}, engines: []string{"whispercpp"}, builds: []backendBuild{
		{whisperVulkanArchive, engine.EngineBackendVulkan, "whisper-server.exe", WhisperVulkanBackendURL, "research/security-reviews/whisper.cpp-v1.8.4-win.md"},
		{whisperCPUArchive, engine.EngineBackendCPU, "whisper-server.exe", WhisperCPUBackendURL, "research/security-reviews/whisper.cpp-v1.8.4-win.md"}}},
	{name: kokorosPackage, serves: []string{"abstraction.inference/speech@1"}, engines: []string{"kokoros"}, builds: []backendBuild{
		{kokoroArchive, engine.EngineBackendCPU, "koko.exe", KokoroBackendURL, "research/security-reviews/kokoros-b17-win.md"}}},
}

// buildFilesLimit is the most files a build lists; a larger tree lists its
// program and its tree manifest, which lists the rest.
const buildFilesLimit = 128

// engineTrees are the tree manifests of the backend packages whose trees are
// larger than a build lists, by package name, in the bytes
// installer/engines/build_engine.py writes for a tree.
func engineTrees() map[string][]byte {
	out := map[string][]byte{}
	for _, p := range backendPackages {
		for _, b := range p.builds {
			if _, tree := treeFiles(b); tree != nil {
				out[p.name] = tree
			}
		}
	}
	return out
}

// treeFiles splits a build's files as build_engine.py does: a tree of at
// most buildFilesLimit files is listed whole; a larger one lists its program
// and the tree manifest, whose bytes are returned.
func treeFiles(b backendBuild) ([]engine.PackageFile, []byte) {
	runtime := map[string]bool{}
	if b.archive.runtime != nil {
		for _, f := range b.archive.runtime.Files {
			runtime[f.Name] = true
		}
	}
	var files []engine.PackageFile
	for _, f := range b.archive.manifest.Required() {
		if !runtime[f.Name] {
			files = append(files, engine.PackageFile{Path: f.Name, Size: f.Size, SHA256: f.SHA256})
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	if len(files) <= buildFilesLimit {
		return files, nil
	}
	var program []engine.PackageFile
	var tree bytes.Buffer
	tree.WriteString("{\n \"files\": [")
	first := true
	for _, f := range files {
		if f.Path == b.program {
			program = append(program, f)
			continue
		}
		if !first {
			tree.WriteByte(',')
		}
		first = false
		path, _ := json.Marshal(f.Path)
		fmt.Fprintf(&tree, "\n  {\n   \"path\": %s,\n   \"sha256\": \"%s\",\n   \"size\": %d\n  }", path, f.SHA256, f.Size)
	}
	tree.WriteString("\n ]\n}\n")
	sum := sha256.Sum256(tree.Bytes())
	return append(program, engine.PackageFile{Path: enginebuild.TreeManifestName, Size: int64(tree.Len()), SHA256: hex.EncodeToString(sum[:])}), tree.Bytes()
}

// enginePackages are the oa-engine.json manifests of Lemonade's backends,
// one package per engine and one build per backend, built from the reviewed
// backend manifests and archive pins.
func enginePackages() []engine.EngineManifest {
	out := make([]engine.EngineManifest, 0, len(backendPackages))
	for _, p := range backendPackages {
		m := engine.EngineManifest{Name: p.name, Version: p.builds[0].archive.manifest.Version, Publisher: "OpenAbstractions",
			Serves: p.serves, EngineIDs: p.engines, Binding: backendBinding, Arguments: []engine.ArgumentGroup{}, Parts: []engine.PartShape{}}
		for _, b := range p.builds {
			m.Builds = append(m.Builds, packageBuild(b))
		}
		out = append(out, m)
	}
	return out
}

func packageBuild(b backendBuild) engine.EngineBuild {
	build := engine.EngineBuild{OS: "windows", Arch: "x64", Backend: b.backend, Targets: []string{}, Program: b.program,
		Excluded: append([]string{}, b.archive.manifest.Excluded...), Review: b.review,
		Archive: &engine.PackageArchive{Name: path.Base(b.url), Size: b.archive.size, SHA256: b.archive.sha256, URL: b.url}}
	if r := b.archive.runtime; r != nil {
		redist := &engine.Redistributable{Name: "Microsoft Visual C++ 2015-2026 Redistributable (x64)",
			Version: "14.51.36231", Folder: "Microsoft.VC145.CRT"}
		for _, f := range r.Files {
			redist.Files = append(redist.Files, engine.PackageFile{Path: f.Name, Size: f.Size, SHA256: f.SHA256})
		}
		build.Runtime = redist
	}
	build.Files, _ = treeFiles(b)
	return build
}

// enginePackageJSON is m as its committed oa-engine.json text.
func enginePackageJSON(m *engine.EngineManifest) ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, engine.Encode(m), "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}
