//go:build windows

package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	wire "github.com/openabstractions/abstraction-resource/go/abstraction/resource"
	res "github.com/openabstractions/abstraction-resource/go/client"
	"github.com/openabstractions/abstraction-resource/go/instrument"
	resourceservice "github.com/openabstractions/abstraction-resource/go/service"
)

var resourceTableEndpointSequence atomic.Int64

// The resource table with Lemonade's engines running (ruling 45 item 7). The
// card lease is bound to the Lemonade process, as the provider's holder binds
// it (provider card.go), through a resource service on this machine's real
// GPU instrument. While the picture engine holds its model, every row of
// Lemonade's tree MUST carry that lease: a row with no lease stands beside
// the lease as foreign use, and the card is charged twice for the same bytes
// (resource CONTRACT.md RES-L2; Lemonade CONTRACT.md "Not built").
func TestLiveEnginesOccupyTheirCardLease(t *testing.T) {
	live := startLiveBF16(t)
	ctx, s := live.ctx, live.s

	table := resourceservice.NewTable(instrument.Detect(), nil, 0)
	permit := func(context.Context, *identity.Peer, string, string) error { return nil }
	book, err := resourceservice.OpenBook(resourceservice.BookOptions{Table: table, Hold: permit,
		Standing: func(context.Context, resourceservice.Subject, string, string) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	leases := serveLeases(t, table, book, permit)

	amount, ok := s.AdmissionEstimate()
	if !ok {
		t.Fatal("the launch has no admission estimate")
	}
	acquired, err := leases.Acquire(instrument.Card0, amount, 0)
	if err != nil || acquired.Outcome != wire.AcquireOutcomeAcquired || acquired.Lease == nil {
		t.Fatalf("card lease of %d bytes: %+v %v", amount, acquired, err)
	}
	lease := acquired.Lease.ID
	if bound, err := leases.BindProcess(lease, s.PID()); err != nil || bound.Outcome != wire.ProcessBindOutcomeBound {
		t.Fatalf("binding the Lemonade process %d: %+v %v", s.PID(), bound, err)
	}
	renewing, stop := context.WithCancel(ctx)
	defer stop()
	go func() {
		for renewing.Err() == nil {
			//unchecked: a missed renewal shows as the lease missing from the table below
			leases.RenewContext(renewing, lease)
			select {
			case <-renewing.Done():
			case <-time.After(5 * time.Second):
			}
		}
	}()

	live.post("/api/v1/load", fmt.Sprintf(`{"model_name":%q,"sdcpp_backend":%q,"steps":4,"width":512,"height":512}`, live.model, live.backend))
	live.post("/api/v1/images/generations", fmt.Sprintf(`{"model":%q,"prompt":"a single red apple on a white table","size":"512x512","n":1,"response_format":"b64_json"}`, live.model))

	state, err := table.Holders(instrument.Card0, true)
	if err != nil {
		t.Fatal(err)
	}
	engines := 0
	for _, row := range state.Holders {
		if row.Evidence != wire.EvidenceVerified || !lemonadeTreeProgram(s, row.Program) {
			continue
		}
		t.Logf("%s holds %d bytes, lease %q", row.Program, row.Amount, row.Lease)
		if row.Lease != lease {
			t.Errorf("%s holds %d bytes beside the Lemonade lease %s: the card counts them twice", row.Program, row.Amount, lease)
		}
		if !strings.EqualFold(filepath.Clean(row.Program), filepath.Clean(s.cfg.Program)) {
			engines++
		}
	}
	if engines == 0 {
		t.Fatalf("the instrument shows no engine of Lemonade's tree on %s while the model is loaded: %+v", instrument.Card0, state.Holders)
	}
	free, err := book.Free(instrument.Card0, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("card capacity %d, held %d, lease %d, free %d", state.Capacity, state.Held, amount, free)
}

// serveLeases serves table and book on a fresh endpoint and returns a lease
// client for it, the way the runtime serves abstraction.resource.
func serveLeases(t *testing.T, table *resourceservice.Table, book *resourceservice.Book, policy resourceservice.Policy) *res.Client {
	t.Helper()
	endpoint := listen.Endpoint(fmt.Sprintf("lemonade-resource-table-%d-%d", os.Getpid(), resourceTableEndpointSequence.Add(1)))
	host, err := resourceservice.Listen(endpoint, table)
	if err != nil {
		t.Fatal(err)
	}
	if err := host.EnablePolicy(policy); err != nil {
		t.Fatal(err)
	}
	if err := host.EnableLeases(book); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- host.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		//unchecked: Serve's own return below reports the host's end
		host.Close()
		<-done
	})
	return res.NewWithTransport(listen.FrameClient{Endpoint: endpoint})
}

// lemonadeTreeProgram reports whether program is Lemonade's own program or
// an engine of its staged backends, which live under the launch's cache.
func lemonadeTreeProgram(s *Server, program string) bool {
	if program == "" {
		return false
	}
	clean := strings.ToLower(filepath.Clean(program))
	for _, root := range []string{filepath.Dir(s.cfg.Program), s.cfg.CacheDir} {
		prefix := strings.ToLower(filepath.Clean(root)) + string(filepath.Separator)
		if strings.HasPrefix(clean, prefix) {
			return true
		}
	}
	switch strings.ToLower(filepath.Base(clean)) {
	case "sd-server.exe", "llama-server.exe", "whisper-server.exe", "koko.exe":
		return true
	}
	return false
}
