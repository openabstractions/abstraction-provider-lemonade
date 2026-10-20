package server

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	registration "github.com/openabstractions/abstraction-facade/go/abstraction/facade/registration"
)

func TestLemonadeOfferPinsPreserveTheReviewedRuntimeInputs(t *testing.T) {
	// This fingerprints all 13 ordered file tuples extracted from the
	// provider tables before AA moved them (2a3cfda325, models.go and speech.go).
	const previous = "7aaf779c2057e7f1cdaac794d8e5397a6078d9f380efd1b924c782c36960bac8"
	h := sha256.New()
	for _, model := range ImageModels {
		for _, file := range model.Files {
			fmt.Fprintf(h, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", model.ID, file.Role, file.Repository, file.Revision, file.Path, file.Bytes, file.SHA256)
		}
	}
	for _, model := range []SpeechModel{WhisperLargeV3TurboModel, KokoroV1Model} {
		repository := strings.ReplaceAll(strings.TrimPrefix(model.Folder, "models--"), "--", "/")
		for _, file := range model.Files {
			fmt.Fprintf(h, "%s\t%s\t%s\t%s\t%s\t%d\t%s\n", model.Name, speechRole(file.Name), repository, model.Revision, file.Name, file.Size, file.SHA256)
		}
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != previous {
		t.Fatalf("reviewed runtime pin tuples changed: %s", got)
	}
}

func TestLemonadeModelOffersRequireTheExactRuntimeRoster(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*registration.ModelOffers)
	}{
		{"runtime model without an offer", func(d *registration.ModelOffers) { d.Offers = d.Offers[1:] }},
		{"offer without a runtime model", func(d *registration.ModelOffers) {
			extra := d.Offers[0]
			extra.Model = "user.AnotherModel"
			d.Offers = append(d.Offers, extra)
		}},
		{"duplicate offer", func(d *registration.ModelOffers) { d.Offers = append(d.Offers, d.Offers[0]) }},
		{"unmatched engine", func(d *registration.ModelOffers) { d.Offers[0].Engine = "other" }},
		{"unmatched modality", func(d *registration.ModelOffers) { d.Offers[0].Modalities[0] = "video" }},
		{"duplicate file role", func(d *registration.ModelOffers) { d.Offers[0].Files[1].Role = "main" }},
		{"ambiguous runtime source", func(d *registration.ModelOffers) {
			pin := &d.Offers[0].Files[0]
			pin.Sources = append(pin.Sources, pin.Sources[0])
		}},
		{"non-revision source", func(d *registration.ModelOffers) {
			source := &d.Offers[0].Files[0].Sources[0]
			repository, revisionAndPath, _ := strings.Cut(source.Locator, "/resolve/")
			_, file, _ := strings.Cut(revisionAndPath, "/")
			source.Locator = repository + "/resolve/main/" + file
		}},
		{"split speech snapshot", func(d *registration.ModelOffers) {
			for _, offer := range d.Offers {
				if offer.Engine == "kokoros" {
					source := &offer.Files[1].Sources[0]
					repository, revisionAndPath, _ := strings.Cut(source.Locator, "/resolve/")
					_, file, _ := strings.Cut(revisionAndPath, "/")
					source.Locator = repository + "/resolve/" + strings.Repeat("b", 40) + "/" + file
				}
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, err := registration.DecodeModelOffers(modelOffersDocument)
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(d)
			if _, _, _, err := loadModelOffers(registration.EncodeModelOffers(d)); err == nil {
				t.Fatal("an inexact runtime offer was accepted")
			}
		})
	}
}
