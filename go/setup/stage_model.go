package setup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-identity/go/recordfile"
	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
)

// stageModelPrefix is the legacy temporary name beside a model. A new
// Add of the same model can keep ordinary files under those exact parents.
const stageModelPrefix = ".stage-model-"

// linkFile makes a hard link; tests replace it.
var linkFile = os.Link

// StageModel adds one declared picture model other than the starter model
// (server.ImageModels) to a configured provider: the starter setup has
// selected a package and staged the engine. Each weight file goes to its
// repository's Hugging Face cache path under the private models folder. A
// file already staged there that verifies is kept. A file whose SHA-256 a
// staged file of another declared model already has is a hard link to that
// staged file, so a shared file is stored once and needs no source; a link
// that fails is refused, never replaced by a copy. Any other file is moved
// by rename from sources (role to absolute path, a download in DownloadDir
// on the models folder's volume) and verified before it is published; a
// refusal moves each download back. The model's registry entry and the
// selection follow last, so a refusal publishes no model the engine could
// serve.
func StageModel(ctx context.Context, root, id string, sources map[string]string, progress func(done, total int64) error) error {
	m, ok := server.FindImageModel(id)
	if !ok {
		return fmt.Errorf("%w: model %q is not declared", ErrSelection, id)
	}
	return withSetupLock(ctx, root, func() error {
		return stageModel(ctx, root, m, server.ImageModels, sources, progress)
	})
}

// stageModel is StageModel under the setup lock, with the catalogue whose
// staged files may be shared.
func stageModel(ctx context.Context, root string, m server.ImageModel, catalogue []server.ImageModel, sources map[string]string, progress func(done, total int64) error) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !filepath.IsAbs(root) || m.ID == ApprovedModel {
		return fmt.Errorf("%w: only a declared model other than the starter model is added", ErrSelection)
	}
	if err := m.Valid(); err != nil {
		return fmt.Errorf("%w: %w", ErrSelection, err)
	}
	if err := checkModelFolders(root); err != nil {
		return err
	}
	selected, err := Read(SelectionPath(root))
	if err != nil {
		return fmt.Errorf("%w: the picture engine needs its starter setup before another model: %v", ErrSelection, err)
	}
	modelsDir := filepath.Join(root, "engine-models")
	for _, f := range m.Files {
		if path := filepath.Join(modelsDir, f.CachePath()); len(path) >= 260 {
			return fmt.Errorf("%w: model path exceeds Lemonade's Windows path limit (%d characters)", ErrSelection, len(path))
		}
	}
	// Recover recorded downloads first. An Add of this exact model can
	// also keep its unrecorded legacy temporary files out of the scan.
	if err := recoverPlacements(root); err != nil {
		return err
	}
	if err := keepModelStaging(ctx, root, m); err != nil {
		return err
	}
	var total, done int64
	for _, f := range m.Files {
		total += f.Bytes
	}
	account := func(n int64) error {
		done += n
		if progress != nil {
			return progress(done, total)
		}
		return nil
	}
	// Verify every download and link before publishing any new model file.
	type placed struct{ temp, target string }
	var ready []placed
	var moved *placements
	var stage string
	published := false
	defer func() {
		if moved == nil {
			return
		}
		if published {
			err = errors.Join(err, moved.done())
		} else {
			err = errors.Join(err, moved.restore())
		}
	}()
	for i, f := range m.Files {
		target := filepath.Join(modelsDir, f.CachePath())
		if err := makeModelDirectory(ctx, root, filepath.Dir(target)); err != nil {
			return err
		}
		if info, err := os.Lstat(target); err == nil {
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%w: the existing %s file is not an ordinary file", ErrSelection, f.Role)
			}
			if err := checkDigestCtx(ctx, target, f.SHA256, account); err != nil {
				return fmt.Errorf("%w: a staged %s file does not verify: %w", ErrSelection, f.Role, err)
			}
			continue
		} else if !os.IsNotExist(err) {
			return err
		}
		if moved == nil {
			stage, err = newModelStage(root)
			if err != nil {
				return err
			}
			moved, err = newPlacements(root, stage)
			if err != nil {
				return err
			}
		}
		tempName := filepath.Join(moved.journal.Stage, fmt.Sprint(i))
		ready = append(ready, placed{tempName, target})
		if shared := stagedCopy(ctx, modelsDir, f, catalogue); shared != "" {
			// OA never makes a copy of a model for an engine (VISION
			// 2026-10-01): a shared file is the same file, reached by a
			// hard link, or the step refuses.
			if err := linkFile(shared, tempName); err != nil {
				return fmt.Errorf("%w: the %s file of %s is already staged for another model and needs a hard link to it (%v); keep the provider's models folder on one volume that supports hard links, such as NTFS, and add the model again", ErrSelection, f.Role, m.ID, err)
			}
			if err := checkDigestCtx(ctx, tempName, f.SHA256, account); err != nil {
				return err
			}
			continue
		}
		source := sources[f.Role]
		if !filepath.IsAbs(source) {
			return fmt.Errorf("%w: the %s file of %s needs its verified download", ErrSelection, f.Role, m.ID)
		}
		if info, err := os.Lstat(source); err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("%w: the %s download of %s is missing", ErrSelection, f.Role, m.ID)
		}
		if err := moved.place(ctx, weightPin{source: source, rel: f.Path, digest: f.SHA256}, tempName, account); err != nil {
			return err
		}
	}
	for _, p := range ready {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := renameModel(p.temp, p.target); err != nil {
			return fmt.Errorf("%w: the staged model can only be moved to a free name on the same volume: %w", ErrSelection, modelPathCause(err))
		}
	}
	published = true
	for _, f := range m.Files {
		target := filepath.Join(modelsDir, f.CachePath())
		if info, err := os.Lstat(target); err != nil {
			return err
		} else if !info.Mode().IsRegular() {
			return fmt.Errorf("%w: the staged %s file is not an ordinary file", ErrSelection, f.Role)
		}
		if err := checkDigestCtx(ctx, target, f.SHA256, nil); err != nil {
			return err
		}
	}
	for _, f := range m.Files {
		refs := filepath.Join(modelsDir, f.CacheFolder(), "refs", "main")
		if err := writeModelRef(ctx, root, &stage, refs, []byte(f.Revision)); err != nil {
			return fmt.Errorf("the %s model reference: %w", f.Repository, err)
		}
	}
	if slices.Contains(selected.Models, m.ID) {
		return nil
	}
	next := selectionFor(selectedPackage(selected), append(selected.Models, m.ID))
	if err := next.Validate(); err != nil {
		return err
	}
	registry, err := registryBytes(next.Models)
	if err != nil {
		return err
	}
	configDir := ConfigDirFor(root, selectedPackage(selected).Version)
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return err
	}
	if err := writeAtomicWithRetry(filepath.Join(configDir, "user_models.json"), registry, func(publish func() error) error {
		return recordfile.RetryHeld(ctx, "user_models.json", publish)
	}); err != nil {
		return err
	}
	return Save(SelectionPath(root), next)
}

// verifyAddedModels hashes every file of each selected model after the
// starter model against catalogue; a missing or changed file is an error,
// since the selection already serves it.
func verifyAddedModels(ctx context.Context, root string, models []string, catalogue []server.ImageModel) error {
	for _, id := range models {
		if id == ApprovedModel {
			continue
		}
		i := slices.IndexFunc(catalogue, func(m server.ImageModel) bool { return m.ID == id })
		if i < 0 {
			return fmt.Errorf("%w: selected model %q is not declared", ErrSelection, id)
		}
		for _, f := range catalogue[i].Files {
			if err := checkDigestCtx(ctx, filepath.Join(root, "engine-models", f.CachePath()), f.SHA256, nil); err != nil {
				return err
			}
		}
	}
	return nil
}

// stagedCopy is a staged file of another declared model with f's SHA-256
// that verifies, or "".
func stagedCopy(ctx context.Context, modelsDir string, f server.ModelFile, catalogue []server.ImageModel) string {
	for _, other := range catalogue {
		for _, candidate := range other.Files {
			if candidate.SHA256 != f.SHA256 || candidate.CachePath() == f.CachePath() {
				continue
			}
			path := filepath.Join(modelsDir, candidate.CachePath())
			if info, err := os.Lstat(path); err != nil || !info.Mode().IsRegular() {
				continue
			}
			if checkDigestCtx(ctx, path, f.SHA256, nil) == nil {
				return path
			}
		}
	}
	return ""
}

// keepModelStaging keeps the unrecorded legacy temporary files beside this
// model's exact targets. The prefix permits a move out of the scan, and
// grants no authority to remove a file.
func keepModelStaging(ctx context.Context, root string, m server.ImageModel) error {
	provider, err := fileid.Open(ctx, fileid.Self, root, fileid.Options{})
	if err != nil {
		return err
	}
	defer provider.Close()
	seen := map[string]bool{}
	var files []string
	for _, f := range m.Files {
		parent := filepath.Join(filepath.Base(modelsDirFor(root)), filepath.Dir(f.CachePath()))
		if seen[parent] {
			continue
		}
		seen[parent] = true
		names, err := legacyStagingNames(provider, parent)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		files = append(files, names...)
	}
	if len(files) == 0 {
		return nil
	}
	kept, err := modelDownloadName(root, "kept-")
	if err != nil {
		return err
	}
	if err := os.Mkdir(kept, 0700); err != nil {
		return err
	}
	for i, name := range files {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := openStagedDownload(provider, root, filepath.Join(root, name))
		if err != nil {
			return err
		}
		err = renameModel(f.FileID().Path(), filepath.Join(kept, fmt.Sprint(i)))
		f.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func legacyStagingNames(provider fileid.Handle, parent string) ([]string, error) {
	dir, err := provider.Beneath(parent, fileid.Options{Read: true})
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	entries, err := dir.File().ReadDir(-1)
	if err != nil {
		return nil, err
	}
	var files []string
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), stageModelPrefix) {
			continue
		}
		if !entry.Type().IsRegular() {
			return nil, fmt.Errorf("%w: the earlier model staging name %s is not an ordinary file", ErrSelection, entry.Name())
		}
		files = append(files, filepath.Join(parent, entry.Name()))
	}
	return files, nil
}
