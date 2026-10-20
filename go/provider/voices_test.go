package provider

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-provider-kit/go/kokoro"
	"github.com/openabstractions/abstraction-provider-lemonade/go/server"
	router "github.com/openabstractions/abstraction-router/go"
)

// A runtime surveying the Lemonade provider as serve does (router.NewNative
// over the provider's own endpoint) reads kokoro-v1's voices as the speech
// alias's capabilities: every voice the speaker admits, with its display
// name and language. Nothing here starts Lemonade.
func TestTheRouterReadsTheSpeechAliasVoicesFromTheProvider(t *testing.T) {
	if err := identity.CanEver(listen.Program); err != nil || runtime.GOOS != "windows" {
		t.Skip("native engine peer proof requires Windows")
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	program, principal := identity.NormalizeSubjectProgram(self), identity.User{Kind: "windows", SID: current.Uid}

	dir := t.TempDir()
	endpoint := providerEndpoint(t, fmt.Sprintf("lemonade-voices-%d-%d", os.Getpid(), servedProviders.Add(1)))
	p, err := New(Config{Name: "lemonade", Endpoint: endpoint,
		RuntimePrograms: []string{os.Args[0]}, StoreRoot: filepath.Join(dir, "store"), RecordPath: filepath.Join(dir, "records.json"),
		Leases: (&fakeLeases{}).client(), Amount: 1 << 30, Wait: time.Second,
		Server: server.Config{Program: os.Args[0], CacheDir: filepath.Join(dir, "cache"), ConfigDir: filepath.Join(dir, "config"), Port: 41234,
			Models: []string{cardLifecycleModel}, Transcription: true, Speech: true}})
	if err != nil {
		t.Fatal(err)
	}
	p.card.engine = &fakeTree{leases: &fakeLeases{}}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error, 1)
	go func() { served <- p.Serve(ctx) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-served:
		case <-time.After(30 * time.Second):
			t.Error("Serve did not return")
		}
	})

	native, err := router.NewNative("lemonade", endpoint, listen.ServerExpectation{Principal: principal, Program: program},
		[]string{kokoro.KokoroV1}, []string{router.ProfileSpeech})
	if err != nil {
		t.Fatal(err)
	}
	routes := router.New(native)
	surveyCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := routes.SurveyContext(surveyCtx); err != nil {
		t.Fatal(err)
	}
	caps := routes.AliasCapabilities("lemonade", kokoro.KokoroV1)
	if caps == nil {
		t.Fatal("the speech alias states no capabilities")
	}
	if len(caps.Voices) != len(kokoro.Voices()) {
		t.Fatalf("%d voices, want %d: %+v", len(caps.Voices), len(kokoro.Voices()), caps.Voices)
	}
	for _, v := range caps.Voices {
		if err := kokoro.CheckVoice(v.ID); err != nil {
			t.Fatalf("listed voice the speaker refuses: %v", err)
		}
	}
	heart := slices.IndexFunc(caps.Voices, func(v router.Voice) bool { return v.ID == "af_heart" })
	george := slices.IndexFunc(caps.Voices, func(v router.Voice) bool { return v.ID == "bm_george" })
	if heart < 0 || george < 0 {
		t.Fatalf("voices %+v", caps.Voices)
	}
	if v := caps.Voices[heart]; v.Name != "Heart" || !slices.Equal(v.Languages, []string{"en-US"}) {
		t.Fatalf("af_heart %+v", v)
	}
	if v := caps.Voices[george]; v.Name != "George" || !slices.Equal(v.Languages, []string{"en-GB"}) {
		t.Fatalf("bm_george %+v", v)
	}
}
