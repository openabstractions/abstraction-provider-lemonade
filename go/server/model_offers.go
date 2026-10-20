package server

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"path"
	"strings"

	registration "github.com/openabstractions/abstraction-facade/go/abstraction/facade/registration"
	"github.com/openabstractions/abstraction-provider-kit/go/kokoro"
	"github.com/openabstractions/abstraction-provider-kit/go/whispercpp"
)

//go:embed models.json
var modelOffersDocument []byte

// ImageModels lists the reviewed picture models in Setup's existing order.
// WhisperLargeV3TurboModel and KokoroV1Model hold the reviewed audio trees,
// including the Kokoros index and voices. All pins come from models.json.
var ImageModels, WhisperLargeV3TurboModel, KokoroV1Model = mustLoadModelOffers()

func mustLoadModelOffers() ([]ImageModel, SpeechModel, SpeechModel) {
	images, whisper, voice, err := loadModelOffers(modelOffersDocument)
	if err != nil {
		panic(fmt.Errorf("lemonade embedded models.json: %w", err))
	}
	return images, whisper, voice
}

// decodeOffersMember decodes the offers member of a models.json document;
// its other members, such as recorded_identities, are other readers' data.
func decodeOffersMember(raw []byte) (*registration.ModelOffers, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return nil, err
	}
	return registration.DecodeModelOffers([]byte(`{"offers":` + string(members["offers"]) + `}`))
}

func loadModelOffers(raw []byte) ([]ImageModel, SpeechModel, SpeechModel, error) {
	document, err := decodeOffersMember(raw)
	if err != nil {
		return nil, SpeechModel{}, SpeechModel{}, err
	}
	remaining := make(map[string]registration.ModelOffer, len(document.Offers))
	for _, offer := range document.Offers {
		if _, exists := remaining[offer.Model]; exists {
			return nil, SpeechModel{}, SpeechModel{}, fmt.Errorf("%w: duplicate offer %q", ErrImageModel, offer.Model)
		}
		remaining[offer.Model] = offer
	}
	images := make([]ImageModel, 0, len(imageModelRuntime))
	for _, model := range imageModelRuntime {
		offer, files, err := takeModelOffer(remaining, model.ID, "sdcpp", "image", len(modelRoles))
		if err != nil {
			return nil, SpeechModel{}, SpeechModel{}, err
		}
		model.Title, model.License.Name, model.Files = offer.Title, offer.License, files
		if err := model.Valid(); err != nil {
			return nil, SpeechModel{}, SpeechModel{}, err
		}
		images = append(images, model)
	}
	whisper, err := takeSpeechOffer(remaining, whispercpp.LargeV3Turbo, "whispercpp", "transcription", 1)
	if err != nil {
		return nil, SpeechModel{}, SpeechModel{}, err
	}
	voice, err := takeSpeechOffer(remaining, kokoro.KokoroV1, "kokoros", "speech", 3)
	if err != nil {
		return nil, SpeechModel{}, SpeechModel{}, err
	}
	if len(remaining) != 0 {
		return nil, SpeechModel{}, SpeechModel{}, fmt.Errorf("%w: offer without a runtime model", ErrImageModel)
	}
	return images, whisper, voice, nil
}

func takeModelOffer(remaining map[string]registration.ModelOffer, name, engine, modality string, count int) (registration.ModelOffer, []ModelFile, error) {
	offer, ok := remaining[name]
	if !ok || offer.Engine != engine || len(offer.Modalities) != 1 || offer.Modalities[0] != modality || len(offer.Files) != count {
		return registration.ModelOffer{}, nil, fmt.Errorf("%w: missing or mismatched offer for %q", ErrImageModel, name)
	}
	files := make([]ModelFile, 0, len(offer.Files))
	roles := make(map[string]bool, len(offer.Files))
	for _, file := range offer.Files {
		pin, valid := modelFileFromOffer(file)
		if !valid || roles[pin.Role] {
			return registration.ModelOffer{}, nil, fmt.Errorf("%w: invalid offer file for %q", ErrImageModel, name)
		}
		roles[pin.Role] = true
		files = append(files, pin)
	}
	delete(remaining, name)
	return offer, files, nil
}

// The current standalone Lemonade runtime uses one pinned Hugging Face
// snapshot per file. Recover its existing cache tuple from that exact URL.
func modelFileFromOffer(file registration.OfferFile) (ModelFile, bool) {
	if len(file.Sources) != 1 || file.Sources[0].Scheme != "https" || file.Sources[0].Credential != "" {
		return ModelFile{}, false
	}
	const hub = "https://huggingface.co/"
	locator, onHub := strings.CutPrefix(file.Sources[0].Locator, hub)
	repository, snapshot, hasResolve := strings.Cut(locator, "/resolve/")
	owner, repo, hasOwner := strings.Cut(repository, "/")
	revision, name, hasRevision := strings.Cut(snapshot, "/")
	digest, isSHA256 := strings.CutPrefix(file.Artifact.Digest, "sha256:")
	if !onHub || !hasResolve || !hasOwner || !safeName(owner) || !safeName(repo) || !hasRevision ||
		len(revision) != 40 || !lowerHex(revision) || !fs.ValidPath(name) || strings.ContainsAny(name, "\\:%?#") || path.Base(name) != file.Name ||
		!isSHA256 || !hex64(digest) || file.Artifact.Size <= 0 {
		return ModelFile{}, false
	}
	return ModelFile{Role: file.Role, Repository: repository, Revision: revision, Path: name, Bytes: file.Artifact.Size, SHA256: digest}, true
}

func takeSpeechOffer(remaining map[string]registration.ModelOffer, name, engine, modality string, count int) (SpeechModel, error) {
	_, files, err := takeModelOffer(remaining, name, engine, modality, count)
	if err != nil {
		return SpeechModel{}, err
	}
	m := SpeechModel{Name: name, Folder: files[0].CacheFolder(), Revision: files[0].Revision}
	var main, index, voices bool
	for _, pin := range files {
		if pin.Repository != files[0].Repository || pin.Revision != m.Revision || path.Base(pin.Path) != pin.Path || speechRole(pin.Path) != pin.Role {
			return SpeechModel{}, fmt.Errorf("%w: inconsistent speech snapshot for %q", ErrImageModel, name)
		}
		main = main || pin.Role == "main"
		index = index || pin.Role == "index"
		voices = voices || pin.Role == "voices"
		m.Files = append(m.Files, ManifestFile{Name: pin.Path, Size: pin.Bytes, SHA256: pin.SHA256})
	}
	if !main || count == 3 && (!index || !voices) || !m.valid() {
		return SpeechModel{}, fmt.Errorf("%w: invalid speech snapshot for %q", ErrImageModel, name)
	}
	return m, nil
}
