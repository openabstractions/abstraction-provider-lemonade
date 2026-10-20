package setup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-facade/go/programfiles"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-identity/placetest"
	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
)

// failMoveBack makes every move back of a download fail until the test ends
// or the returned function restores it.
func failMoveBack(t *testing.T) func() {
	t.Helper()
	saved := moveBackFile
	moveBackFile = func(string, string) error { return errors.New("injected: the download is held open") }
	restore := func() { moveBackFile = saved }
	t.Cleanup(restore)
	return restore
}

// journals lists the move journals under root.
func journals(t *testing.T, root string) []string {
	t.Helper()
	entries, err := os.ReadDir(moveJournalDir(root))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, entry := range entries {
		// Native CAS keeps its lock sidecar; it is not a recovery record.
		if !strings.HasSuffix(entry.Name(), ".json.lock") {
			names = append(names, entry.Name())
		}
	}
	return names
}

// requireBytes fails unless path holds want.
func requireBytes(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil || string(got) != want {
		t.Fatalf("%s holds %q (%v), want %q", path, got, err, want)
	}
}

// findUnder is the one file named name under dir.
func findUnder(t *testing.T, dir, name string) string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && d.Name() == name {
			found = append(found, path)
		}
		return nil
	})
	if err != nil || len(found) != 1 {
		t.Fatalf("%s under %s: %v %v", name, dir, found, err)
	}
	return found[0]
}

// A refused private model stage whose downloads cannot move back keeps
// every download in the stage and its journal, and the caller gets the
// cause. The next run moves them back before it stages again.
func TestStageBF16KeepsDownloadsThatCannotMoveBack(t *testing.T) {
	root, err := modelFixtureRoot(t, "oa-klein-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(DownloadDir(root), 0700); err != nil {
		t.Fatal(err)
	}
	var pins []weightPin
	for _, rel := range []string{"diffusion_models/main.safetensors", "text_encoders/encoder.safetensors", "vae/vae.safetensors"} {
		pins = append(pins, weightPin{source: filepath.Join(DownloadDir(root), filepath.Base(rel)), rel: filepath.FromSlash(rel), digest: digestOf(rel)})
	}
	writeSources(t, pins)
	bad := append([]weightPin(nil), pins...)
	bad[2].digest = digestOf("other bytes")
	restore := failMoveBack(t)
	err = stageBF16(context.Background(), root, testPackage, bad, nil, false)
	if err == nil || !strings.Contains(err.Error(), "the recovery journal and the remaining staged files were kept") || !strings.Contains(err.Error(), "injected") {
		t.Fatalf("a stage whose downloads stayed answered %v", err)
	}
	snapshots := filepath.Join(root, "engine-models", modelRepositoryFolder, "snapshots")
	for _, pin := range pins {
		requireBytes(t, findUnder(t, DownloadDir(root), filepath.Base(pin.rel)), filepath.ToSlash(pin.rel))
	}
	if got := journals(t, root); len(got) != 1 {
		t.Fatalf("journals after the refusal: %v", got)
	}
	stages, err := filepath.Glob(filepath.Join(DownloadDir(root), "stage-*"))
	if err != nil || len(stages) != 1 {
		t.Fatalf("picture staging folders: %v, %v", stages, err)
	}
	keptStageFile := filepath.Join(stages[0], "extra")
	if err := os.WriteFile(keptStageFile, []byte("unrelated bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	restore()
	if err := stageBF16(context.Background(), root, testPackage, pins, nil, false); err != nil {
		t.Fatalf("the next run did not complete the moves and stage: %v", err)
	}
	requireMoved(t, pins)
	snapshot := filepath.Join(snapshots, approvedRevision, "split_files")
	for _, pin := range pins {
		requireBytes(t, filepath.Join(snapshot, pin.rel), filepath.ToSlash(pin.rel))
	}
	if got := journals(t, root); len(got) != 0 {
		t.Fatalf("journals after the next run: %v", got)
	}
	requireBytes(t, keptStageFile, "unrelated bytes")
}

// A competing live name prevents both publication and restoration. The
// replacement can retry using its downloads without adopting the old model.
func TestStageBF16KeepsThePreviousModelWhenItsRestoreFails(t *testing.T) {
	root, pins := shortPictureFixture(t)
	ctx := t.Context()
	stage := func(replace bool) error {
		return withSetupLock(ctx, root, func() error {
			return stageBF16(ctx, root, testPackage, pins, nil, replace)
		})
	}
	if err := stage(false); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(modelsDirFor(root), modelRepositoryFolder, "snapshots", approvedRevision, "split_files")
	first := filepath.Join(snapshot, pins[0].rel)
	before := identities(t, first)[0]
	writeSources(t, pins)
	contender := filepath.Join(snapshot, "unrelated")
	saved := renameModel
	renameModel = func(from, to string) error {
		if to == snapshot && modelStageName(filepath.Base(from)) {
			if err := os.Mkdir(to, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(contender, []byte("competing live bytes"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		return saved(from, to)
	}
	t.Cleanup(func() { renameModel = saved })
	err := stage(true)
	if !errors.Is(err, os.ErrExist) || !strings.Contains(err.Error(), "previous model stays in") {
		t.Fatalf("a failed restore answered %v", err)
	}
	requireBytes(t, contender, "competing live bytes")
	kept := keptModelFixtureFolder(t, root)
	oldFile := filepath.Join(kept, pins[0].rel)
	stat, statErr := os.Stat(oldFile)
	if statErr != nil || !os.SameFile(before, stat) {
		t.Fatalf("the previous model left its kept folder: %v", statErr)
	}
	for _, pin := range pins {
		requireBytes(t, pin.source, filepath.ToSlash(pin.rel))
	}
	renameModel = saved
	// Eliminate the competing live name by moving this test's known
	// fixture outside the model folder. Setup itself must not remove it.
	if err := os.Rename(snapshot, filepath.Join(root, "contender")); err != nil {
		t.Fatal(err)
	}
	if err := stage(true); err != nil {
		t.Fatalf("the next explicit replacement did not publish its downloads: %v", err)
	}
	if after := identities(t, first)[0]; os.SameFile(before, after) {
		t.Fatal("the next attempt adopted the previous model by name")
	}
	requireBytes(t, oldFile, filepath.ToSlash(pins[0].rel))
}

func TestStageBF16KeepsLegacyAndExplicitlyReplacedFolders(t *testing.T) {
	root, pins := shortPictureFixture(t)
	ctx := t.Context()
	stage := func(replace bool) error {
		return withSetupLock(ctx, root, func() error {
			return stageBF16(ctx, root, testPackage, pins, nil, replace)
		})
	}
	snapshot := filepath.Join(modelsDirFor(root), modelRepositoryFolder, "snapshots", approvedRevision, "split_files")
	backup := snapshot + ".previous"
	if err := os.MkdirAll(backup, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(backup, "old.safetensors"), []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	// The initial setup has no live folder. Neither it nor a normal retry
	// treats the legacy name as a publication or recovery input.
	if err := stage(false); err != nil {
		t.Fatal(err)
	}
	if err := stage(false); err != nil {
		t.Fatal(err)
	}
	requireBytes(t, filepath.Join(backup, "old.safetensors"), "old")
	extra := filepath.Join(snapshot, "added")
	if err := os.WriteFile(extra, []byte("owner fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	writeSources(t, pins)
	if err := stage(true); err != nil {
		t.Fatal(err)
	}
	requireBytes(t, filepath.Join(backup, "old.safetensors"), "old")
	kept := keptModelFixtureFolder(t, root)
	requireBytes(t, filepath.Join(kept, "added"), "owner fixture")
	for _, pin := range pins {
		requireBytes(t, filepath.Join(kept, pin.rel), filepath.ToSlash(pin.rel))
		requireBytes(t, filepath.Join(snapshot, pin.rel), filepath.ToSlash(pin.rel))
	}
}

func TestStageApprovedBF16ChecksTheLiveNameBeforeJournalRecovery(t *testing.T) {
	root, pins := shortPictureFixture(t)
	snapshot := filepath.Join(modelsDirFor(root), modelRepositoryFolder, "snapshots", approvedRevision, "split_files")
	stage := filepath.Join(filepath.Dir(snapshot), ".stage-interrupted")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snapshot, []byte("non-folder fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	moved, err := newPlacements(root, stage)
	if err != nil {
		t.Fatal(err)
	}
	pin := pins[0]
	dest := filepath.Join(stage, filepath.Base(pin.rel))
	if err := moved.place(t.Context(), pin, dest, nil); err != nil {
		t.Fatal(err)
	}
	if err := StageApprovedBF16(t.Context(), root, testPackage, BF16Files{}, nil, true); !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), "ordinary folder") {
		t.Fatalf("the non-folder live name was admitted: %v", err)
	}
	requireMoved(t, pins[:1])
	requireBytes(t, dest, filepath.ToSlash(pin.rel))
	requireBytes(t, snapshot, "non-folder fixture")
	if got := journals(t, root); len(got) != 1 {
		t.Fatalf("the blocked setup touched move journals: %v", got)
	}
}

func TestStageBF16LeavesAWeightNamedAsItsOwnDownload(t *testing.T) {
	root, pins := shortPictureFixture(t)
	if err := stageBF16(t.Context(), root, testPackage, pins, nil, false); err != nil {
		t.Fatal(err)
	}
	live := filepath.Join(modelsDirFor(root), modelRepositoryFolder, "snapshots", approvedRevision, "split_files")
	writeSources(t, pins[1:])
	pins[0].source = filepath.Join(live, pins[0].rel)
	if err := stageBF16(t.Context(), root, testPackage, pins, nil, true); !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), "outside the models folder") {
		t.Fatalf("a published weight was admitted as a replacement download: %v", err)
	}
	for _, pin := range pins {
		requireBytes(t, filepath.Join(live, pin.rel), filepath.ToSlash(pin.rel))
		requireBytes(t, pin.source, filepath.ToSlash(pin.rel))
	}
}

func TestPublishModelFolderRestoresOnlyItsOwnFolder(t *testing.T) {
	for _, failure := range []string{"publication", "canceled"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			root := t.TempDir()
			live, stage := filepath.Join(root, "live"), filepath.Join(root, "stage")
			for folder, body := range map[string]string{live: "previous", stage: "pending"} {
				if err := os.Mkdir(folder, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(folder, "file"), []byte(body), 0600); err != nil {
					t.Fatal(err)
				}
			}
			saved := renameModel
			t.Cleanup(func() { renameModel = saved })
			injected := errors.New("publication refused")
			if failure == "canceled" {
				injected = context.Canceled
			}
			renameModel = func(from, to string) error {
				if from == stage {
					return injected
				}
				if err := saved(from, to); err != nil {
					return err
				}
				if from == live && failure == "canceled" {
					cancel()
				}
				return nil
			}
			if err := publishModelFolder(ctx, root, stage, live, true, nil); !errors.Is(err, injected) {
				t.Fatalf("publication answered %v", err)
			}
			requireBytes(t, filepath.Join(live, "file"), "previous")
			requireBytes(t, filepath.Join(stage, "file"), "pending")
			if matches, err := filepath.Glob(filepath.Join(DownloadDir(root), "kept-*")); err != nil || len(matches) != 0 {
				t.Fatalf("restored folder still appears under a kept name: %v, %v", matches, err)
			}
		})
	}
}

func shortPictureFixture(t *testing.T) (string, []weightPin) {
	t.Helper()
	root, err := modelFixtureRoot(t, "oa-klein-")
	if err != nil {
		t.Fatal(err)
	}
	var pins []weightPin
	for _, rel := range []string{"diffusion_models/main.safetensors", "text_encoders/encoder.safetensors", "vae/vae.safetensors"} {
		pins = append(pins, weightPin{source: filepath.Join(root, filepath.Base(rel)), rel: filepath.FromSlash(rel), digest: digestOf(rel)})
	}
	writeSources(t, pins)
	return root, pins
}

func keptModelFixtureFolder(t *testing.T, root string) string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(DownloadDir(root), "kept-*"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("kept model folders: %v, %v", matches, err)
	}
	suffix := strings.TrimPrefix(filepath.Base(matches[0]), "kept-")
	if len(suffix) != 32 || strings.Trim(suffix, "0123456789abcdef") != "" {
		t.Fatalf("kept folder suffix is not 32 lowercase hex digits: %q", suffix)
	}
	return matches[0]
}

// An added model whose downloads cannot move back keeps them under their
// temporary names; the next run moves them back before it removes
// temporary names, and the caller of the first run gets the cause.
func TestStageModelKeepsDownloadsThatCannotMoveBack(t *testing.T) {
	skipElevatedInstall(t)
	f := newStageModelFixture(t)
	good, err := os.ReadFile(f.sources["vae"])
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.sources["vae"], []byte("other bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	restore := failMoveBack(t)
	err = stageModel(context.Background(), f.root, f.z, f.catalogue, f.sources, nil)
	if err == nil || !strings.Contains(err.Error(), "the recovery journal and the remaining staged files were kept") {
		t.Fatalf("a stage whose downloads stayed answered %v", err)
	}
	for _, role := range []string{"main", "vae"} {
		if _, err := os.Lstat(f.sources[role]); !os.IsNotExist(err) {
			t.Fatalf("the %s download is at its source: %v", role, err)
		}
	}
	names := journals(t, f.root)
	if len(names) != 1 {
		t.Fatalf("journals after the refused stage: %v", names)
	}
	p := filepath.Join(moveJournalDir(f.root), names[0])
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	var record moveJournal
	if err := json.Unmarshal(raw, &record); err != nil || len(record.Moves) != 2 || filepath.Dir(record.Stage) != DownloadDir(f.root) {
		t.Fatalf("the added-model stage did not stay outside the scan: %+v, %v", record, err)
	}
	requireBytes(t, record.Moves[0].Dest, "z-image main")
	restore()
	if err := recoverPlacements(f.root); err != nil {
		t.Fatal(err)
	}
	requireBytes(t, f.sources["main"], "z-image main")
	requireBytes(t, f.sources["vae"], "other bytes")
	if err := os.WriteFile(f.sources["vae"], good, 0600); err != nil {
		t.Fatal(err)
	}
	if err := stageModel(context.Background(), f.root, f.z, f.catalogue, f.sources, nil); err != nil {
		t.Fatalf("the next run: %v", err)
	}
	if got := journals(t, f.root); len(got) != 0 {
		t.Fatalf("journals after the next run: %v", got)
	}
}

// refusingFolders refuses the read-only folder ACL, so an install of a
// published tree fails after its rename.
type refusingFolders struct{}

func (refusingFolders) Restrict([]string) error {
	return errors.New("injected: the folder ACL is refused")
}
func (refusingFolders) Check(string, *programfiles.Handle) error { return nil }

// A speech tree whose install is refused after publication stays whole.
func TestStageSpeechModelKeepsARefusedTreeWithItsDownloads(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "engine-files", "v1")
	content := map[string]string{"index.json": `{"model":"m.onnx"}`, "m.onnx": "weights"}
	model := server.SpeechModel{Name: "kokoro-v1", Folder: "models--fixture--tts", Revision: "0123456789abcdef0123456789abcdef01234567"}
	var sources []string
	for _, name := range []string{"index.json", "m.onnx"} {
		model.Files = append(model.Files, server.ManifestFile{Name: name, Size: int64(len(content[name])), SHA256: digestOf(content[name])})
		source := filepath.Join(root, "download-"+name)
		if err := os.WriteFile(source, []byte(content[name]), 0600); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	pins, err := speechModelFiles(model, sources...)
	if err != nil {
		t.Fatal(err)
	}
	refusing := programfiles.NewVerifier(programfiles.Options{ACL: refusingFolders{}})
	err = stageSpeechModel(context.Background(), refusing, root, stateDir, model, pins, false)
	if !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), "its files stayed in place") || !strings.Contains(err.Error(), "ACL") {
		t.Fatalf("a refused tree whose downloads stayed answered %v", err)
	}
	dir := model.Dir(modelsDirFor(root))
	for _, name := range []string{"index.json", "m.onnx"} {
		requireBytes(t, filepath.Join(dir, "snapshots", model.Revision, name), content[name])
	}
	requireMoved(t, pins)
	if got := journals(t, root); len(got) != 0 {
		t.Fatalf("published tree left a download recovery journal: %v", got)
	}
}

// A speech stage refused before publication whose downloads cannot move
// back keeps the stage; the next run moves them back and stages.
func TestStageSpeechModelKeepsAStageThatCannotMoveBack(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "engine-files", "v1")
	content := map[string]string{"index.json": `{"model":"m.onnx"}`, "m.onnx": "weights"}
	model := server.SpeechModel{Name: "kokoro-v1", Folder: "models--fixture--tts", Revision: "0123456789abcdef0123456789abcdef01234567"}
	var sources []string
	for _, name := range []string{"index.json", "m.onnx"} {
		model.Files = append(model.Files, server.ManifestFile{Name: name, Size: int64(len(content[name])), SHA256: digestOf(content[name])})
		source := filepath.Join(root, "download-"+name)
		if err := os.WriteFile(source, []byte(content[name]), 0600); err != nil {
			t.Fatal(err)
		}
		sources = append(sources, source)
	}
	pins, err := speechModelFiles(model, sources...)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sources[1], []byte("WEIGHTS"), 0600); err != nil {
		t.Fatal(err)
	}
	restore := failMoveBack(t)
	err = stageSpeechModel(context.Background(), backendFiles, root, stateDir, model, pins, false)
	if err == nil || !strings.Contains(err.Error(), "the recovery journal and the remaining staged files were kept") {
		t.Fatalf("a stage whose downloads stayed answered %v", err)
	}
	requireBytes(t, findUnder(t, DownloadDir(root), "index.json"), content["index.json"])
	requireBytes(t, findUnder(t, DownloadDir(root), "m.onnx"), "WEIGHTS")
	stages, err := filepath.Glob(filepath.Join(DownloadDir(root), "stage-*"))
	if err != nil || len(stages) != 1 {
		t.Fatalf("speech stage folders: %v, %v", stages, err)
	}
	keptStageFile := filepath.Join(stages[0], "extra")
	if err := os.WriteFile(keptStageFile, []byte("unrelated bytes"), 0600); err != nil {
		t.Fatal(err)
	}
	restore()
	if err := recoverPlacements(root); err != nil {
		t.Fatal(err)
	}
	requireBytes(t, sources[0], content["index.json"])
	requireBytes(t, sources[1], "WEIGHTS")
	if err := os.WriteFile(sources[1], []byte(content["m.onnx"]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := stageSpeechModel(context.Background(), backendFiles, root, stateDir, model, pins, false); err != nil {
		t.Fatalf("the next run: %v", err)
	}
	requireBytes(t, keptStageFile, "unrelated bytes")
}

// Replacement requires its own downloads and never reclaims one from a
// published model. Both catalogue layouts use tiny throwaway pin bodies.
func TestStageSpeechModelReplaceKeepsTheWholeRefusedTree(t *testing.T) {
	for _, reviewed := range []server.SpeechModel{server.WhisperLargeV3TurboModel, server.KokoroV1Model} {
		t.Run(reviewed.Name, func(t *testing.T) {
			root := t.TempDir()
			stateDir := filepath.Join(root, "engine-files", "v1")
			model := reviewed
			model.Files = append([]server.ManifestFile(nil), reviewed.Files...)
			var sources []string
			for i, file := range model.Files {
				model.Files[i].Size = int64(len(file.Name))
				model.Files[i].SHA256 = digestOf(file.Name)
				sources = append(sources, filepath.Join(root, "download-"+file.Name))
			}
			pins, err := speechModelFiles(model, sources...)
			if err != nil {
				t.Fatal(err)
			}
			writeSources(t, pins)
			live := model.Dir(modelsDirFor(root))
			relative := filepath.Join("snapshots", model.Revision)
			extra := filepath.Join(live, "extra")
			saved := renameModel
			renameModel = func(from, to string) error {
				if err := saved(from, to); err != nil {
					return err
				}
				if err := os.WriteFile(extra, []byte("added after publication"), 0600); err != nil {
					t.Fatal(err)
				}
				return nil
			}
			t.Cleanup(func() { renameModel = saved })
			stage := func(replace bool) error {
				return withSetupLock(t.Context(), root, func() error {
					return stageSpeechModel(t.Context(), backendFiles, root, stateDir, model, pins, replace)
				})
			}
			if err := stage(false); !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), "its files stayed in place") {
				t.Fatalf("a refused publication answered %v", err)
			}
			renameModel = saved
			requireMoved(t, pins)
			requireBytes(t, extra, "added after publication")
			if err := stage(false); !errors.Is(err, ErrSelection) {
				t.Fatalf("a live speech tree with extra files proved: %v", err)
			}
			if err := stage(true); !errors.Is(err, ErrSelection) || !strings.Contains(err.Error(), "source is missing") {
				t.Fatalf("replacement without distinct downloads answered %v", err)
			}
			for _, file := range model.Files {
				requireBytes(t, filepath.Join(live, relative, file.Name), file.Name)
			}
			requireBytes(t, extra, "added after publication")
			writeSources(t, pins)
			if err := stage(true); err != nil {
				t.Fatalf("replacing a refused tree with new downloads: %v", err)
			}
			kept := keptModelFixtureFolder(t, root)
			requireBytes(t, filepath.Join(kept, "extra"), "added after publication")
			for _, file := range model.Files {
				requireBytes(t, filepath.Join(kept, relative, file.Name), file.Name)
				requireBytes(t, filepath.Join(live, relative, file.Name), file.Name)
			}
			for _, folder := range []string{kept, live} {
				requireBytes(t, filepath.Join(folder, "refs", "main"), model.Revision)
			}
		})
	}
}

// A move journal that names a stage outside the provider's models folder is
// refused: the folder it names and the journal stay.
func TestRecoverPlacementsRefusesAJournalOutsideTheModelsFolder(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), ".stage-kept")
	if err := os.MkdirAll(outside, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "kept.safetensors"), []byte("kept"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := newPlacements(root, outside)
	if err != nil {
		t.Fatal(err)
	}
	p.journal.Moves = []placement{{Source: filepath.Join(root, "download.safetensors"), Dest: filepath.Join(outside, "kept.safetensors")}}
	if err := p.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := recoverPlacements(root); err == nil || !strings.Contains(err.Error(), "outside the provider's staging folders") {
		t.Fatalf("a journal naming a folder outside the models folder answered %v", err)
	}
	requireBytes(t, filepath.Join(outside, "kept.safetensors"), "kept")
	if _, err := os.Lstat(p.path); err != nil {
		t.Fatalf("the refused journal did not stay: %v", err)
	}
}

func TestRecoverPlacementsKeepsUnclearJournals(t *testing.T) {
	root := t.TempDir()
	dir := moveJournalDir(root)
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	fixtures := map[string]string{
		"moves-empty.json": "",
		"moves-null.json":  "null",
		"moves-short.json": `{"stage":""}`,
	}
	for name, body := range fixtures {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := recoverPlacements(root); !errors.Is(err, ErrSelection) {
		t.Fatalf("unclear move journals answered %v", err)
	}
	for name, body := range fixtures {
		requireBytes(t, filepath.Join(dir, name), body)
	}
}

func TestRecoverPlacementsRefusesANonregularStagedDownload(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(modelsDirFor(root), ".stage-retained")
	bad := filepath.Join(stage, "directory.safetensors")
	if err := os.MkdirAll(bad, 0700); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(bad, "retained")
	if err := os.WriteFile(kept, []byte("folder contents"), 0600); err != nil {
		t.Fatal(err)
	}
	good := filepath.Join(stage, "other.safetensors")
	if err := os.WriteFile(good, []byte("download"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := newPlacements(root, stage)
	if err != nil {
		t.Fatal(err)
	}
	p.journal.Moves = []placement{
		{Source: filepath.Join(root, "bad.safetensors"), Dest: bad},
		{Source: filepath.Join(root, "good.safetensors"), Dest: good},
	}
	if err := p.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := recoverPlacements(root); !errors.Is(err, ErrSelection) {
		t.Fatalf("a nonregular staged download answered %v", err)
	}
	requireBytes(t, kept, "folder contents")
	requireBytes(t, good, "download")
	for _, m := range p.journal.Moves {
		if _, err := os.Lstat(m.Source); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("an uncertain journal moved a file: %v", err)
		}
	}
	if _, err := os.Stat(p.path); err != nil {
		t.Fatalf("the journal did not stay: %v", err)
	}
}

func TestRecoverPlacementsAllowsOnlyLinksAboveTheProviderRoot(t *testing.T) {
	for _, location := range []string{"parent", "models", "inside"} {
		t.Run(location, func(t *testing.T) {
			root, target := t.TempDir(), t.TempDir()
			models := modelsDirFor(root)
			link := models
			switch location {
			case "parent":
				link = filepath.Join(root, "linked")
			case "inside":
				if err := os.Mkdir(models, 0700); err != nil {
					t.Fatal(err)
				}
				link = filepath.Join(models, "cache")
			}
			makeLink := func() error { return os.Symlink(target, link) }
			if runtime.GOOS == "windows" {
				makeLink = func() error { return placetest.Junction(link, target) }
			}
			if err := makeLink(); err != nil {
				t.Fatal(err)
			}
			stage := filepath.Join(link, ".stage-retained")
			if location == "parent" {
				root = filepath.Join(link, "provider")
				stage = filepath.Join(modelsDirFor(root), ".stage-retained")
			}
			if err := os.MkdirAll(stage, 0700); err != nil {
				t.Fatal(err)
			}
			dest := filepath.Join(stage, "weight.safetensors")
			if err := os.WriteFile(dest, []byte("download"), 0600); err != nil {
				t.Fatal(err)
			}
			source := filepath.Join(root, "download.safetensors")
			p, err := newPlacements(root, stage)
			if err != nil {
				t.Fatal(err)
			}
			p.journal.Moves = []placement{{Source: source, Dest: dest}}
			if err := p.save(t.Context()); err != nil {
				t.Fatal(err)
			}
			err = recoverPlacements(root)
			if location != "parent" {
				if !errors.Is(err, ErrSelection) {
					t.Fatalf("a redirected model or stage was admitted: %v", err)
				}
				requireBytes(t, dest, "download")
				if _, err := os.Stat(p.path); err != nil {
					t.Fatalf("the refused journal did not stay: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("a linked parent above the provider refused recovery: %v", err)
			}
			requireBytes(t, source, "download")
			kept := keptModelFixtureFolder(t, root)
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("the recovered stage folder was not kept: %v", err)
			}
		})
	}
}

// The public move receives each entry only after the CAS save succeeds.
func TestStageBF16RecordsEachMoveBeforeMoving(t *testing.T) {
	root, err := modelFixtureRoot(t, "oa-klein-")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(DownloadDir(root), 0700); err != nil {
		t.Fatal(err)
	}
	var pins []weightPin
	for _, rel := range []string{"diffusion_models/main.safetensors", "text_encoders/encoder.safetensors", "vae/vae.safetensors"} {
		pins = append(pins, weightPin{source: filepath.Join(DownloadDir(root), filepath.Base(rel)), rel: filepath.FromSlash(rel), digest: digestOf(rel)})
	}
	writeSources(t, pins)
	saved := renameFile
	t.Cleanup(func() { renameFile = saved })
	moves := 0
	renameFile = func(source, dest string) error {
		moves++
		names := journals(t, root)
		if len(names) != 1 {
			t.Fatalf("moving %s with %d recovery records", source, len(names))
		}
		record, err := readPlacementRecord(filepath.Join(moveJournalDir(root), names[0]))
		if err != nil {
			return err
		}
		var plan moveJournal
		if err := json.Unmarshal(record.data, &plan); err != nil {
			return err
		}
		if len(plan.Moves) != moves || plan.Moves[moves-1] != (placement{Source: source, Dest: dest}) {
			t.Fatalf("the next move did not reach the record before moving %s", source)
		}
		return saved(source, dest)
	}
	if err := stageBF16(context.Background(), root, testPackage, pins, nil, false); err != nil {
		t.Fatal(err)
	}
	if moves != len(pins) {
		t.Fatalf("%d moves, want %d", moves, len(pins))
	}
}

// A journal entry that cannot be flushed stops the step before its move:
// every download stays at its source.
func TestStageBF16MovesNothingWhenTheJournalCannotFlush(t *testing.T) {
	for _, point := range []string{"file", "folder"} {
		t.Run(point, func(t *testing.T) {
			root, err := modelFixtureRoot(t, "oa-klein-")
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(DownloadDir(root), 0700); err != nil {
				t.Fatal(err)
			}
			pin := weightPin{source: filepath.Join(DownloadDir(root), "main.safetensors"), rel: filepath.FromSlash("diffusion_models/main.safetensors"), digest: digestOf("diffusion_models/main.safetensors")}
			writeSources(t, []weightPin{pin})
			injected := errors.New("injected flush failure")
			savedFile, savedFolder, savedRename := syncFile, syncFolder, renameFile
			t.Cleanup(func() { syncFile, syncFolder, renameFile = savedFile, savedFolder, savedRename })
			if point == "file" {
				syncFile = func(*os.File) error { return injected }
			} else {
				syncFolder = func(string) error { return injected }
			}
			renameFile = func(source, dest string) error {
				t.Errorf("moved %s although its journal entry did not flush", source)
				return savedRename(source, dest)
			}
			err = stageBF16(context.Background(), root, testPackage, []weightPin{pin}, nil, false)
			if err == nil || !strings.Contains(err.Error(), injected.Error()) {
				t.Fatalf("a step whose journal did not flush answered %v", err)
			}
			requireBytes(t, pin.source, "diffusion_models/main.safetensors")
		})
	}
}

func TestRecoverPlacementsKeepsTakenDownloadAndLegacyStage(t *testing.T) {
	root := t.TempDir()
	stage := filepath.Join(modelsDirFor(root), ".stage-interrupted")
	if err := os.MkdirAll(stage, 0700); err != nil {
		t.Fatal(err)
	}
	taken, free := filepath.Join(root, "taken.safetensors"), filepath.Join(root, "free.safetensors")
	plan := []placement{
		{Source: taken, Dest: filepath.Join(stage, "taken.safetensors")},
		{Source: free, Dest: filepath.Join(stage, "free.safetensors")},
	}
	for path, body := range map[string]string{
		taken: "new download", plan[0].Dest: "old download", plan[1].Dest: "return this",
		filepath.Join(stage, "extra"): "unrecorded file",
	} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	before := identities(t, stage)[0]
	p, err := newPlacements(root, stage)
	if err != nil {
		t.Fatal(err)
	}
	p.journal.Moves = plan
	if err := p.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := recoverPlacements(root); err != nil {
			t.Fatal(err)
		}
	}
	kept := keptModelFixtureFolder(t, root)
	after, err := os.Stat(kept)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("the old stage did not move as one folder: %v", err)
	}
	requireBytes(t, taken, "new download")
	requireBytes(t, free, "return this")
	requireBytes(t, filepath.Join(kept, "taken.safetensors"), "old download")
	requireBytes(t, filepath.Join(kept, "extra"), "unrecorded file")
	if _, err := os.Lstat(stage); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the recovered stage is still in the model scan: %v", err)
	}
	if got := journals(t, root); len(got) != 0 {
		t.Fatalf("the completed journal stayed: %v", got)
	}
}

func TestRecoverPlacementsLeavesAValidEmptyJournalAndStage(t *testing.T) {
	root := t.TempDir()
	stage, err := newModelStage(root)
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPlacements(root, stage)
	if err != nil {
		t.Fatal(err)
	}
	record, err := os.ReadFile(p.path)
	if err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(stage, "kept")
	partial := filepath.Join(moveJournalDir(root), ".write-old")
	for path, body := range map[string]string{staged: "stage contents", partial: "unfinished write"} {
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := recoverPlacements(root); err != nil {
		t.Fatal(err)
	}
	requireBytes(t, staged, "stage contents")
	requireBytes(t, partial, "unfinished write")
	requireBytes(t, p.path, string(record))
}

func TestRecoverPlacementsKeepsAChangedJournal(t *testing.T) {
	root := t.TempDir()
	stage, err := newModelStage(root)
	if err != nil {
		t.Fatal(err)
	}
	from, staged := filepath.Join(root, "download.safetensors"), filepath.Join(stage, "0")
	if err := os.WriteFile(staged, []byte("download"), 0600); err != nil {
		t.Fatal(err)
	}
	p, err := newPlacements(root, stage)
	if err != nil {
		t.Fatal(err)
	}
	p.journal.Moves = []placement{{Source: from, Dest: staged}}
	if err := p.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	saved := moveBackFile
	t.Cleanup(func() { moveBackFile = saved })
	moveBackFile = func(source, dest string) error {
		if err := saved(source, dest); err != nil {
			return err
		}
		return os.WriteFile(p.path, []byte("changed record"), 0600)
	}
	if err := recoverPlacements(root); !errors.Is(err, cas.ErrMoved) {
		t.Fatalf("the changed journal answered %v", err)
	}
	requireBytes(t, from, "download")
	requireBytes(t, p.path, "changed record")
}

func TestModelReferenceKeepsTheOriginalFile(t *testing.T) {
	root := t.TempDir()
	var stage string
	path := filepath.Join(modelsDirFor(root), "fixture", "refs", "main")
	wait := t.Context()
	pin := []byte("first-revision")
	if err := writeModelRef(wait, root, &stage, path, pin); err != nil {
		t.Fatal(err)
	}
	before, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeModelRef(wait, root, &stage, path, pin); err != nil {
		t.Fatal(err)
	}
	if err := writeModelRef(wait, root, &stage, path, []byte("another-revision")); !errors.Is(err, ErrSelection) {
		t.Fatalf("the existing reference answered %v", err)
	}
	after, err := os.Lstat(path)
	if err != nil || !os.SameFile(before, after) {
		t.Fatalf("the original reference was replaced: %v", err)
	}
	requireBytes(t, path, string(pin))
}

func TestModelReferenceRefusesALinkedParent(t *testing.T) {
	root, outside := t.TempDir(), t.TempDir()
	var stage string
	provider := filepath.Join(modelsDirFor(root), "fixture")
	if err := os.MkdirAll(provider, 0700); err != nil {
		t.Fatal(err)
	}
	refs := filepath.Join(provider, "refs")
	makeLink := func() error { return os.Symlink(outside, refs) }
	if runtime.GOOS == "windows" {
		makeLink = func() error { return placetest.Junction(refs, outside) }
	}
	if err := makeLink(); err != nil {
		t.Fatal(err)
	}
	for _, existing := range []bool{false, true} {
		if existing {
			if err := os.WriteFile(filepath.Join(outside, "main"), []byte("revision"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := writeModelRef(t.Context(), root, &stage, filepath.Join(refs, "main"), []byte("revision")); err == nil {
			t.Fatalf("a reference below a linked parent was admitted: existing=%v", existing)
		}
		if existing {
			requireBytes(t, filepath.Join(outside, "main"), "revision")
		} else if _, err := os.Lstat(filepath.Join(outside, "main")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("a linked parent received a new reference: %v", err)
		}
	}
}

func TestInitialPlacementJournalKeepsAnUnfinishedWriteOutsideRecovery(t *testing.T) {
	root := t.TempDir()
	stage, err := newModelStage(root)
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("initial journal flush refused")
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if !strings.HasPrefix(filepath.Base(f.Name()), ".write-") {
			t.Fatalf("the initial journal is already visible as %s", f.Name())
		}
		return injected
	}
	if _, err := newPlacements(root, stage); !errors.Is(err, injected) {
		t.Fatalf("creating the initial journal answered %v", err)
	}
	names := journals(t, root)
	if len(names) != 1 || !strings.HasPrefix(names[0], ".write-") {
		t.Fatalf("a refused initial write exposed a recognized journal: %v", names)
	}
	if err := recoverPlacements(root); err != nil {
		t.Fatalf("an unfinished write held later model setup: %v", err)
	}
	after := journals(t, root)
	if len(after) != 1 || after[0] != names[0] {
		t.Fatalf("recovery changed the unfinished write: %v", after)
	}
	if info, err := os.Lstat(stage); err != nil || !info.IsDir() {
		t.Fatalf("the stage did not stay after a refused initial save: %v", err)
	}
}

func TestStageBF16RefusesAChangedJournalBeforeTheNextMove(t *testing.T) {
	root, pins := shortPictureFixture(t)
	saved := renameFile
	t.Cleanup(func() { renameFile = saved })
	var recordPath, staged string
	renameFile = func(from, to string) error {
		if staged != "" {
			t.Fatalf("a download moved after the journal changed")
		}
		if err := saved(from, to); err != nil {
			return err
		}
		staged = to
		names := journals(t, root)
		if len(names) != 1 {
			t.Fatalf("the first move had %d recovery records", len(names))
		}
		recordPath = filepath.Join(moveJournalDir(root), names[0])
		return os.WriteFile(recordPath, []byte("changed after the first move"), 0600)
	}
	if err := withSetupLock(t.Context(), root, func() error {
		return stageBF16(t.Context(), root, testPackage, pins, nil, false)
	}); !errors.Is(err, cas.ErrMoved) {
		t.Fatalf("the changed journal answered %v", err)
	}
	requireBytes(t, recordPath, "changed after the first move")
	requireBytes(t, staged, filepath.ToSlash(pins[0].rel))
	for _, pin := range pins[1:] {
		requireBytes(t, pin.source, filepath.ToSlash(pin.rel))
	}
	snapshot := filepath.Join(modelsDirFor(root), modelRepositoryFolder, "snapshots", approvedRevision, "split_files")
	if _, err := os.Lstat(snapshot); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the live model appeared after the refused update: %v", err)
	}
}

func TestModelReferenceRetriesAfterAnIncompleteStage(t *testing.T) {
	root := t.TempDir()
	var stage string
	path := filepath.Join(modelsDirFor(root), "fixture", "refs", "main")
	pin := []byte("complete revision")
	injected := errors.New("reference write interrupted")
	saved := syncFile
	t.Cleanup(func() { syncFile = saved })
	syncFile = func(f *os.File) error {
		if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("the incomplete reference appeared at its final name: %v", err)
		}
		if err := f.Truncate(1); err != nil {
			t.Fatal(err)
		}
		return injected
	}
	if err := writeModelRef(t.Context(), root, &stage, path, pin); !errors.Is(err, injected) {
		t.Fatalf("the interrupted reference answered %v", err)
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the interrupted reference occupied the final name: %v", err)
	}
	staged, err := filepath.Glob(filepath.Join(stage, ".write-ref-*"))
	if err != nil || len(staged) != 1 {
		t.Fatalf("the incomplete bytes did not stay at their temporary name: %v, %v", staged, err)
	}
	syncFile = saved
	if err := writeModelRef(t.Context(), root, &stage, path, pin); err != nil {
		t.Fatalf("retrying the reference failed: %v", err)
	}
	requireBytes(t, path, string(pin))
	requireBytes(t, staged[0], string(pin[:1]))
	if filepath.Dir(stage) != DownloadDir(root) || fileid.Inside(staged[0], modelsDirFor(root)) {
		t.Fatalf("the unfinished reference is in the model scan: %s", staged[0])
	}
	if entries, err := os.ReadDir(filepath.Dir(path)); err != nil || len(entries) != 1 || entries[0].Name() != "main" {
		t.Fatalf("unexpected files beside the published reference: %v, %v", entries, err)
	}
}

func TestModelReferenceKeepsALateHardLink(t *testing.T) {
	for _, late := range []struct {
		name, body string
		want       error
	}{
		{name: "matches", body: "chosen revision"},
		{name: "differs", body: "another revision", want: ErrSelection},
	} {
		t.Run(late.name, func(t *testing.T) {
			root := t.TempDir()
			var stage string
			path := filepath.Join(modelsDirFor(root), "fixture", "refs", "main")
			source := filepath.Join(root, "other")
			if err := os.WriteFile(source, []byte(late.body), 0600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Lstat(source)
			if err != nil {
				t.Fatal(err)
			}
			saved := syncFile
			t.Cleanup(func() { syncFile = saved })
			syncFile = func(f *os.File) error {
				if err := saved(f); err != nil {
					return err
				}
				return os.Link(source, path)
			}
			if err := writeModelRef(t.Context(), root, &stage, path, []byte("chosen revision")); !errors.Is(err, late.want) {
				t.Fatalf("a late reference answered %v, want %v", err, late.want)
			}
			after, err := os.Lstat(path)
			if err != nil || !os.SameFile(before, after) {
				t.Fatalf("the late reference lost its original identity: %v", err)
			}
			requireBytes(t, path, late.body)
			requireBytes(t, source, late.body)
			temps, err := filepath.Glob(filepath.Join(stage, ".write-ref-*"))
			if err != nil || len(temps) != 1 || filepath.Dir(stage) != DownloadDir(root) {
				t.Fatalf("the unpublished reference did not stay in the download stage: %v, %v", temps, err)
			}
			requireBytes(t, temps[0], "chosen revision")
		})
	}
}
