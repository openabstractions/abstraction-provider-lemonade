package setup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	cas "github.com/openabstractions/abstraction-cas/go"
	"github.com/openabstractions/abstraction-identity/fileid"
	"github.com/openabstractions/abstraction-identity/go/recordfile"
	"github.com/openabstractions/abstraction-identity/noreplace"
)

// DownloadDir is the provider's staging area for model downloads under
// root: Setup writes each verified download there, on the volume of the
// models folder, and a setup step publishes it into the models folder by
// rename. The server reads only the models folder, so a partial download
// here is never served.
func DownloadDir(root string) string {
	return filepath.Join(root, "engine-downloads")
}

// moveJournalDir holds one journal per setup step that moves downloads into
// the provider's folders. A journal lists every move before it happens, so
// a step that could not move its downloads back, or was killed, leaves the
// list the next step completes (recoverPlacements).
func moveJournalDir(root string) string {
	return filepath.Join(root, "engine-moves")
}

const placementRecordLimit = 1 << 20

// Initial records and model references use the setup's file and directory
// flush points. Journal updates use CAS's durable writer.
var (
	syncFile   = (*os.File).Sync
	syncFolder = cas.SyncDir
)

// renameFile moves a download into a stage, and moveBackFile moves it back
// to its source; tests replace them.
var (
	renameFile   = noreplace.RenameNew
	moveBackFile = noreplace.RenameNew
)

// placement is one download moved from Source to Dest.
type placement struct {
	Source string `json:"source"`
	Dest   string `json:"dest"`
}

// moveJournal is the record of one step's moves. Stage, when set, is the
// folder the step made for them. The journal never removes that folder.
type moveJournal struct {
	Stage string      `json:"stage,omitempty"`
	Moves []placement `json:"moves"`
}

// placements are the downloads one setup step has moved into the provider's
// folders, recorded in the step's journal before each move. A step that
// fails calls restore, which returns each download that has not been
// published to where it was, so a retry finds it again; a step that
// published calls done.
type placements struct {
	root      string
	record    placementRecord
	path      string
	modelsDir string
	journal   moveJournal
}

// newPlacements starts the journal of one step under root. stage is the
// folder the step moves downloads into, or "" when the step has none.
func newPlacements(root, stage string) (*placements, error) {
	dir := moveJournalDir(root)
	if _, err := liveModelFolder(dir); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	// The journal folder's own name reaches the disk with the first journal.
	if err := syncFolder(root); err != nil {
		return nil, err
	}
	journal := moveJournal{Stage: stage, Moves: []placement{}}
	path, record, err := publishInitialJournal(dir, journal)
	if err != nil {
		return nil, err
	}
	return &placements{root: root, path: path, modelsDir: modelsDirFor(root), record: record, journal: journal}, nil
}

// publishInitialJournal leaves an unfinished write outside the recognized
// journal names. Its complete bytes reach a free journal name only after sync.
func publishInitialJournal(dir string, journal moveJournal) (string, placementRecord, error) {
	data, err := json.Marshal(journal)
	if err != nil {
		return "", placementRecord{}, err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", placementRecord{}, err
	}
	path := filepath.Join(dir, "moves-"+hex.EncodeToString(id[:])+".json")
	f, err := os.CreateTemp(dir, ".write-*")
	if err != nil {
		return "", placementRecord{}, err
	}
	_, err = f.Write(data)
	if err == nil {
		err = syncFile(f)
	}
	info, statErr := f.Stat()
	if err := errors.Join(err, statErr, f.Close()); err != nil {
		return "", placementRecord{}, err
	}
	if err := noreplace.RenameNew(f.Name(), path); err != nil {
		return "", placementRecord{}, err
	}
	if err := syncFolder(dir); err != nil {
		return "", placementRecord{}, err
	}
	record, err := readPlacementRecord(path)
	if err != nil {
		return "", placementRecord{}, err
	}
	if !(placementRecord{data: data, info: info}).same(record) {
		return "", placementRecord{}, cas.ErrMoved
	}
	return path, record, nil
}

// save commits the next entry under the journal's CAS lock before the
// caller makes the move. The outer setup lock orders the whole operation.
func (p *placements) save(ctx context.Context) error {
	data, err := json.Marshal(p.journal)
	if err != nil {
		return err
	}
	err = cas.ChangeLimitContext(ctx, p.path, placementRecordLimit, func(current []byte) ([]byte, error) {
		if current == nil || !bytes.Equal(p.record.data, current) {
			return nil, cas.ErrMoved
		}
		if err := p.checkRecord(); err != nil {
			return nil, err
		}
		return data, nil
	})
	if err != nil {
		return err
	}
	record, err := readPlacementRecord(p.path)
	if err != nil {
		return err
	}
	if !bytes.Equal(data, record.data) {
		return cas.ErrMoved
	}
	p.record = record
	return nil
}

// place moves pin's download to dest by rename and verifies it there. OA
// never makes a copy of a model for an engine (VISION 2026-10-01): a
// download on another volume is refused and stays where it was. A download
// that does not verify goes back to its source and is refused.
func (p *placements) place(ctx context.Context, pin weightPin, dest string, progress func(int64) error) error {
	if _, err := modelDownloadInfo(pin.source, p.modelsDir); err != nil {
		return err
	}
	if err := checkJournalSource(pin.source, p.journal.Stage); err != nil {
		return err
	}
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("%w: %s is already staged", ErrSelection, filepath.Base(dest))
	} else if !os.IsNotExist(err) {
		return err
	}
	move := placement{Source: pin.source, Dest: dest}
	p.journal.Moves = append(p.journal.Moves, move)
	if err := p.save(ctx); err != nil {
		p.journal.Moves = p.journal.Moves[:len(p.journal.Moves)-1]
		return fmt.Errorf("recording the move of %s: %w", filepath.Base(pin.source), err)
	}
	if err := renameFile(pin.source, dest); err != nil {
		return fmt.Errorf("%w: the download %s is published by rename and must be on the volume of the provider's models folder (%v); download it again in Setup, which writes into the provider's download folder", ErrSelection, filepath.Base(pin.source), err)
	}
	return checkDigestCtx(ctx, dest, pin.digest, progress)
}

// restore returns downloads whose original names are free and retains the
// rest. Published downloads no longer have a staging name.
func (p *placements) restore() error { return p.finish(true) }

// done removes only this step's completed journal.
func (p *placements) done() error { return p.finish(false) }

func (p *placements) finish(restore bool) error {
	if len(p.journal.Moves) == 0 {
		return nil
	}
	// The caller holds the setup lock before taking the journal lock.
	// These locks order cooperating writers. A program in the same account
	// that ignores them can still change a name after a path check. Each
	// model move independently refuses an occupied destination.
	unlock, err := cas.LockContext(context.Background(), p.path, false)
	if err != nil {
		return err
	}
	defer unlock()
	if err := p.checkRecord(); err != nil {
		return err
	}
	if restore {
		base, err := checkJournalPaths(p.root, p.journal)
		if err != nil {
			return err
		}
		if err := restoreDownloads(p.root, base, p.journal); err != nil {
			return fmt.Errorf("%w: the recovery journal and the remaining staged files were kept: %w", ErrSelection, err)
		}
		if err := p.checkRecord(); err != nil {
			return err
		}
	}
	if err := os.Remove(p.path); err != nil {
		return fmt.Errorf("removing the completed move journal: %w", modelPathCause(err))
	}
	return nil
}

func (p *placements) checkRecord() error {
	current, err := readPlacementRecord(p.path)
	if err != nil {
		return err
	}
	if !p.record.same(current) {
		return cas.ErrMoved
	}
	return nil
}

type placementRecord struct {
	data []byte
	info os.FileInfo
}

func (r placementRecord) same(other placementRecord) bool {
	return r.info != nil && other.info != nil && os.SameFile(r.info, other.info) && bytes.Equal(r.data, other.data)
}

// readPlacementRecord reads only an ordinary journal under the provider's
// journal folder. Each load is bounded to the existing journal limit.
func readPlacementRecord(path string) (placementRecord, error) {
	root := filepath.Dir(filepath.Dir(path))
	parent, err := fileid.Open(context.Background(), fileid.Self, root, fileid.Options{})
	if err != nil {
		return placementRecord{}, err
	}
	defer parent.Close()
	rel := filepath.Join(filepath.Base(moveJournalDir(root)), filepath.Base(path))
	h, err := parent.Beneath(rel, fileid.Options{Read: true})
	if err != nil {
		return placementRecord{}, err
	}
	defer h.Close()
	file := h.File()
	info, err := file.Stat()
	if err != nil {
		return placementRecord{}, err
	}
	if !info.Mode().IsRegular() {
		return placementRecord{}, ErrSelection
	}
	data, err := io.ReadAll(io.LimitReader(file, placementRecordLimit+1))
	if err != nil {
		return placementRecord{}, err
	}
	if len(data) > placementRecordLimit {
		return placementRecord{}, cas.ErrTooLarge
	}
	return placementRecord{data: data, info: info}, nil
}

// restoreDownloads opens the base and stage below the held provider root,
// refusing links at either leaf or within them. It checks every staged
// occurrence before doing any move, then rechecks each one at its own move.
func restoreDownloads(root, base string, journal moveJournal) error {
	provider, err := fileid.Open(context.Background(), fileid.Self, root, fileid.Options{})
	if err != nil {
		return err
	}
	defer provider.Close()
	stage := base
	if journal.Stage != "" {
		stage = journal.Stage
	}
	rel, err := filepath.Rel(root, stage)
	if err != nil {
		return err
	}
	dir, err := provider.Beneath(rel, fileid.Options{})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("couldn't open the journal's stage through ordinary folders: %w", modelPathCause(err))
	}
	defer dir.Close()
	if !dir.FileID().IsDir() {
		return errors.New("the journal's stage is not a folder")
	}
	for _, move := range journal.Moves {
		file, err := openStagedDownload(dir, stage, move.Dest)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		file.Close()
		if _, err := sourceTaken(move.Source); err != nil {
			return err
		}
	}
	for i := len(journal.Moves) - 1; i >= 0; i-- {
		if err := moveBack(dir, stage, journal.Moves[i]); err != nil {
			return err
		}
	}
	if base == DownloadDir(root) {
		return nil
	}
	if journal.Stage != "" {
		kept, err := modelDownloadName(root, "kept-")
		if err != nil {
			return err
		}
		return renameModel(dir.FileID().Path(), kept)
	}
	return keepLegacyDownloads(root, dir, stage, journal.Moves)
}

func keepLegacyDownloads(root string, dir fileid.Handle, base string, moves []placement) error {
	var kept string
	for i, move := range moves {
		file, err := openStagedDownload(dir, base, move.Dest)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if kept == "" {
			kept, err = modelDownloadName(root, "kept-")
			if err == nil {
				err = os.Mkdir(kept, 0700)
			}
		}
		if err == nil {
			err = renameModel(file.FileID().Path(), filepath.Join(kept, fmt.Sprint(i)))
		}
		file.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func openStagedDownload(dir fileid.Handle, base, dest string) (fileid.Handle, error) {
	rel, err := filepath.Rel(base, dest)
	if err != nil {
		return fileid.Handle{}, err
	}
	file, err := dir.Beneath(rel, fileid.Options{})
	if errors.Is(err, os.ErrNotExist) {
		return fileid.Handle{}, os.ErrNotExist
	}
	name := filepath.Base(dest)
	if err != nil {
		return fileid.Handle{}, fmt.Errorf("couldn't open the staged download %s through ordinary folders", name)
	}
	info, err := file.File().Stat()
	if err != nil || !info.Mode().IsRegular() {
		file.Close()
		return fileid.Handle{}, fmt.Errorf("couldn't prove the staged download %s is an ordinary file", name)
	}
	return file, nil
}

func sourceTaken(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, modelPathCause(err)
	}
	if !info.Mode().IsRegular() {
		return false, errors.New("the recorded download source is not an ordinary file")
	}
	return true, nil
}

// moveBack returns one ordinary download to its original name if it is free.
func moveBack(dir fileid.Handle, base string, m placement) error {
	file, err := openStagedDownload(dir, base, m.Dest)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	taken, err := sourceTaken(m.Source)
	if err != nil || taken {
		return err
	}
	if err := moveBackFile(file.FileID().Path(), m.Source); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("moving %s back to its download source: %w", filepath.Base(m.Dest), modelPathCause(err))
	}
	return nil
}

// recoverPlacements completes the recorded moves an earlier step left.
// Other files, including unfinished writes, stay as they are.
func recoverPlacements(root string) error {
	dir := moveJournalDir(root)
	exists, err := liveModelFolder(dir)
	if err != nil || !exists {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("reading the move journals: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), "moves-") || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("%w: move journal %s is not a regular file", ErrSelection, entry.Name())
		}
		path := filepath.Join(dir, entry.Name())
		record, err := readPlacementRecord(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("reading the move journal %s: %w", entry.Name(), modelPathCause(err))
		}
		var journal moveJournal
		if err := json.Unmarshal(record.data, &journal); err != nil || journal.Moves == nil {
			return fmt.Errorf("%w: move journal %s does not contain a complete record", ErrSelection, entry.Name())
		}
		p := placements{root: root, path: path, record: record, journal: journal}
		if err := p.restore(); err != nil {
			return err
		}
	}
	return nil
}

// checkModelFolders refuses linked roots before the model step uses them.
func checkModelFolders(root string) error {
	for _, path := range []string{modelsDirFor(root), DownloadDir(root)} {
		if _, err := liveModelFolder(path); err != nil {
			return err
		}
	}
	return nil
}

// makeModelDirectory reaches a live model's parent through ordinary folders
// below the provider root. A parent above the provider may be a local link.
func makeModelDirectory(ctx context.Context, root, path string) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || !insideModelPath(path, root) {
		return fmt.Errorf("%w: model directory is outside the provider", ErrSelection)
	}
	dir, err := fileid.Open(ctx, fileid.Self, root, fileid.Options{})
	if err != nil {
		return err
	}
	defer func() { dir.Close() }()
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		if err := fileid.SafeName(name); err != nil {
			return err
		}
		next, err := dir.Beneath(name, fileid.Options{})
		if errors.Is(err, os.ErrNotExist) {
			if err := os.Mkdir(filepath.Join(dir.FileID().Path(), name), 0700); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
			next, err = dir.Beneath(name, fileid.Options{})
		}
		if err != nil {
			return err
		}
		dir.Close()
		dir = next
		if !dir.FileID().IsDir() {
			return fmt.Errorf("%w: the model name needs an ordinary folder", ErrSelection)
		}
	}
	return nil
}

// writeModelRef publishes complete reference bytes into a free name under
// the admitted ordinary parent. Its temporary file stays in the step's
// download stage outside the model scan.
func writeModelRef(ctx context.Context, root string, stage *string, path string, revision []byte) error {
	parent := filepath.Dir(path)
	if err := makeModelDirectory(ctx, root, parent); err != nil {
		return err
	}
	provider, err := fileid.Open(ctx, fileid.Self, root, fileid.Options{})
	if err != nil {
		return err
	}
	defer provider.Close()
	rel, err := filepath.Rel(root, parent)
	if err != nil {
		return err
	}
	dir, err := provider.Beneath(rel, fileid.Options{})
	if err != nil {
		return err
	}
	defer dir.Close()
	name := filepath.Base(path)
	if err := checkModelRef(dir, name, revision, nil); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if *stage == "" {
		*stage, err = newModelStage(root)
		if err != nil {
			return err
		}
	}
	if filepath.Dir(*stage) != DownloadDir(root) || !modelStageName(filepath.Base(*stage)) {
		return fmt.Errorf("%w: the reference stage is outside the download folder", ErrSelection)
	}
	stageRel, err := filepath.Rel(root, *stage)
	if err != nil {
		return err
	}
	staging, err := provider.Beneath(stageRel, fileid.Options{})
	if err != nil {
		return err
	}
	defer staging.Close()
	temp, expected, err := stageModelRef(staging, revision)
	if err != nil {
		return err
	}
	if err := checkModelRef(staging, temp, revision, expected); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := currentRefDirectory(staging)
	if err != nil {
		return err
	}
	destination, err := currentRefDirectory(dir)
	if err != nil {
		return err
	}
	// The shared move is by name. A same-account program can race the
	// last identity check, but the move cannot overwrite the destination.
	if err := noreplace.RenameNew(filepath.Join(source, temp), filepath.Join(destination, name)); err != nil {
		if errors.Is(err, os.ErrExist) {
			return checkModelRef(dir, name, revision, nil)
		}
		return err
	}
	if err := checkModelRef(dir, name, revision, expected); err != nil {
		return err
	}
	return syncFolder(destination)
}

func currentRefDirectory(dir fileid.Handle) (string, error) {
	path := dir.FileID().Path()
	held, err := dir.File().Stat()
	if err != nil {
		return "", err
	}
	named, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !named.IsDir() || !os.SameFile(held, named) {
		return "", cas.ErrMoved
	}
	return path, nil
}

// stageModelRef leaves an unfinished file under a private temporary name.
// A reference is never visible at its final name before the file is synced.
func stageModelRef(dir fileid.Handle, revision []byte) (string, os.FileInfo, error) {
	staging, err := os.OpenRoot(dir.FileID().Path())
	if err != nil {
		return "", nil, err
	}
	defer staging.Close()
	current, err := staging.Stat(".")
	if err != nil {
		return "", nil, err
	}
	held, err := dir.File().Stat()
	if err != nil {
		return "", nil, err
	}
	if !current.IsDir() || !os.SameFile(held, current) {
		return "", nil, cas.ErrMoved
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", nil, err
	}
	name := ".write-ref-" + hex.EncodeToString(id[:])
	file, err := staging.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return "", nil, err
	}
	_, err = file.Write(revision)
	if err == nil {
		err = syncFile(file)
	}
	info, statErr := file.Stat()
	if err := errors.Join(err, statErr, file.Close()); err != nil {
		return "", nil, err
	}
	return name, info, nil
}

func checkModelRef(dir fileid.Handle, name string, revision []byte, expected os.FileInfo) error {
	ref, err := dir.Beneath(name, fileid.Options{Read: true})
	if err != nil {
		return err
	}
	defer ref.Close()
	file := ref.File()
	info, err := file.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: the model reference needs an ordinary file", ErrSelection)
	}
	if expected != nil && (!os.SameFile(expected, info) || ref.FileID().Links() != 1) {
		return cas.ErrMoved
	}
	data, err := io.ReadAll(io.LimitReader(file, int64(len(revision))+1))
	if err != nil {
		return err
	}
	if !bytes.Equal(data, revision) {
		return fmt.Errorf("%w: the model reference names another revision", ErrSelection)
	}
	named, err := dir.Beneath(name, fileid.Options{})
	if err != nil {
		return err
	}
	defer named.Close()
	if !ref.FileID().Equal(named.FileID()) {
		return cas.ErrMoved
	}
	return nil
}

// newModelStage creates one private stage outside the server's model scan.
func newModelStage(root string) (string, error) {
	stage, err := modelDownloadName(root, "stage-")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(stage, 0700); err != nil {
		return "", err
	}
	return stage, nil
}

func modelDownloadName(root, prefix string) (string, error) {
	downloads := DownloadDir(root)
	if _, err := liveModelFolder(downloads); err != nil {
		return "", err
	}
	if err := os.MkdirAll(downloads, 0700); err != nil {
		return "", err
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return filepath.Join(downloads, prefix+hex.EncodeToString(id[:])), nil
}

// liveModelFolder permits a missing name or an ordinary folder. Lstat
// checks the final name itself; the model volume can be reached by a link.
func liveModelFolder(path string) (bool, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("%w: couldn't check the model folder: %w", ErrSelection, modelPathCause(err))
	}
	if info.Mode().Type() != os.ModeDir {
		return false, fmt.Errorf("%w: the model name needs an ordinary folder", ErrSelection)
	}
	return true, nil
}

// modelDownloadBytes checks that the proposed downloads exist outside the
// model cache before creating a stage. Resolve folder aliases by identity,
// so naming a published or kept weight through a junction does not make it
// a download. Normal inputs can be in any admitted external source folder.
func modelDownloadBytes(pins []weightPin, modelsDir string) (int64, error) {
	var total int64
	for _, pin := range pins {
		info, err := modelDownloadInfo(pin.source, modelsDir)
		if err != nil {
			return 0, err
		}
		total += info.Size()
	}
	return total, nil
}

func modelDownloadInfo(source, modelsDir string) (os.FileInfo, error) {
	if !filepath.IsAbs(source) {
		return nil, fmt.Errorf("%w: missing approved weight", ErrSelection)
	}
	_, inside, err := fileid.InsideRel(source, modelsDir)
	if err != nil {
		return nil, fmt.Errorf("%w: couldn't check the approved weight source folder", ErrSelection)
	}
	if inside {
		return nil, fmt.Errorf("%w: provide the approved download from outside the models folder", ErrSelection)
	}
	info, err := os.Lstat(source)
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: approved weight source is missing or not an ordinary file", ErrSelection)
	}
	return info, nil
}

// renameModel publishes or restores an exact folder into a free name.
// Tests inject failures at each move while keeping successful moves real.
var renameModel = noreplace.RenameNew

// publishModelFolder keeps an explicitly replaced folder whole. Only this
// attempt may restore it to a still-free live name after a failed publish.
// A later setup has no authority to choose any kept folder by its name.
func publishModelFolder(ctx context.Context, root, stage, live string, replace bool, unlock func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var kept string
	if replace {
		current, err := liveModelFolder(live)
		if err != nil {
			return err
		}
		if !current {
			return fmt.Errorf("%w: the previous model folder is missing", ErrSelection)
		}
		kept, err = modelDownloadName(root, "kept-")
		if err != nil {
			return err
		}
		if unlock != nil {
			if err := unlock(live); err != nil {
				return fmt.Errorf("%w: couldn't unlock the previous model folder", ErrSelection)
			}
		}
		if err := recordfile.RetryHeld(ctx, live, func() error { return renameModel(live, kept) }); err != nil {
			return fmt.Errorf("couldn't keep the previous model folder: %w", modelPathCause(err))
		}
	}
	if err := recordfile.RetryHeld(ctx, live, func() error { return renameModel(stage, live) }); err != nil {
		refusal := fmt.Errorf("couldn't publish the new model folder: %w", modelPathCause(err))
		if kept != "" {
			// The restore waits within the caller's deadline while it lasts.
			// A setup that ended still gets one attempt to restore its own
			// folder, without replacing an intervening one.
			restoreCtx := ctx
			if ctx.Err() != nil {
				restoreCtx = context.WithoutCancel(ctx)
			}
			if restoreErr := recordfile.RetryHeld(restoreCtx, live, func() error { return renameModel(kept, live) }); restoreErr != nil {
				return errors.Join(refusal, fmt.Errorf("the previous model stays in its kept folder: %w", modelPathCause(restoreErr)))
			}
		}
		return refusal
	}
	return nil
}

func modelPathCause(err error) error {
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return pathErr.Err
	}
	var linkErr *os.LinkError
	if errors.As(err, &linkErr) {
		return linkErr.Err
	}
	return err
}

// checkJournalPaths selects one complete current or legacy journal form.
// Each form has its own staging root, and it restores only outside models.
func checkJournalPaths(root string, journal moveJournal) (string, error) {
	models, downloads := modelsDirFor(root), DownloadDir(root)
	base := models
	if journal.Stage != "" {
		name := filepath.Base(journal.Stage)
		switch {
		case filepath.IsAbs(journal.Stage) && filepath.Clean(journal.Stage) == journal.Stage &&
			filepath.Dir(journal.Stage) == downloads && modelStageName(name):
			base = downloads
		case insideModelPath(journal.Stage, models) && strings.HasPrefix(name, ".") && strings.Contains(name, "stage-"):
		default:
			return "", fmt.Errorf("%w: the journal's stage is outside the provider's staging folders", ErrSelection)
		}
	}
	for _, m := range journal.Moves {
		if !insideModelPath(m.Dest, base) || !filepath.IsAbs(m.Source) {
			return "", fmt.Errorf("%w: the journal's move is outside its staging folder", ErrSelection)
		}
		if err := checkJournalSource(m.Source, models); err != nil {
			return "", err
		}
		if journal.Stage == "" {
			if !strings.HasPrefix(filepath.Base(m.Dest), stageModelPrefix) {
				return "", fmt.Errorf("%w: the journal does not name a temporary model file", ErrSelection)
			}
			continue
		}
		if !insideModelPath(m.Dest, journal.Stage) {
			return "", fmt.Errorf("%w: the journal does not name a download within its stage", ErrSelection)
		}
		if base == downloads {
			if err := checkJournalSource(m.Source, journal.Stage); err != nil {
				return "", err
			}
		}
	}
	return base, nil
}

func insideModelPath(path, folder string) bool {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return false
	}
	rel, err := filepath.Rel(folder, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func checkJournalSource(path, folder string) error {
	_, inside, err := fileid.InsideRel(path, folder)
	if err != nil || inside {
		return fmt.Errorf("%w: the journal does not name a download outside its staging and model folders", ErrSelection)
	}
	return nil
}

func modelStageName(name string) bool {
	suffix, ok := strings.CutPrefix(name, "stage-")
	if !ok || len(suffix) != 32 || strings.ToLower(suffix) != suffix {
		return false
	}
	_, err := hex.DecodeString(suffix)
	return err == nil
}
