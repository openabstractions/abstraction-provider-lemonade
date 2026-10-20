package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-facade/go/supervision"
	"github.com/openabstractions/abstraction-provider-lemonade/go/internal/launch"
	"github.com/openabstractions/abstraction-resource/go/holder"
)

func TestFailedStartOwnsOnlyTheRetainedLaunch(t *testing.T) {
	proc := &supervision.Process{}
	exited := make(chan struct{})
	waitErr := errors.New("fixture tree exit unconfirmed")
	close(exited)
	s := &Server{proc: proc, exited: exited, waitErr: waitErr}
	if err := s.Start(t.Context()); !errors.Is(err, ErrUnavailable) {
		t.Fatal("previous unconfirmed launch was accepted", err)
	} else if _, transferred := err.(*launch.Failure); transferred {
		t.Fatal("a pre-start refusal transferred the previous launch")
	}
	s.mu.Lock()
	err := s.failedStartLocked(proc, exited, s.exitedBeforeReadyLocked())
	s.mu.Unlock()
	failure, ok := err.(*launch.Failure)
	if !ok || !errors.Is(failure, waitErr) {
		t.Fatal("unconfirmed launch did not carry its own failure", err)
	}
	if owner := failure.Owned; owner.PID() != 0 || owner.Alive() || owner.Stop() || owner.(holder.ExitConfirmer).ExitConfirmed() {
		t.Fatal("unconfirmed launch was bound or stopped")
	}

	// An in-flight wait can confirm this occurrence after the failed start.
	exited = make(chan struct{})
	s = &Server{proc: proc, exited: exited}
	s.mu.Lock()
	failure = s.failedStartLocked(proc, exited, waitErr).(*launch.Failure)
	s.mu.Unlock()
	close(exited)
	if owner := failure.Owned; !owner.Stop() || !owner.(holder.ExitConfirmer).ExitConfirmed() {
		t.Fatal("confirmed launch still held")
	}
	// The signal target cannot follow a later occurrence, even when it has
	// the same numeric PID. A fresh channel identifies the new launch here.
	successor := make(chan struct{})
	close(successor)
	s.proc, s.exited = proc, successor
	if !failure.Owned.Stop() || failure.Owned.Alive() || s.proc != proc || s.exited != successor {
		t.Fatal("old custody changed the later occurrence")
	}
}

func TestStartRechecksReadinessAfterSocketVerification(t *testing.T) {
	proc := &supervision.Process{}
	waitErr := errors.New("fixture tree exit unconfirmed during socket verification")
	t.Run("unconfirmed exit", func(t *testing.T) {
		exited := make(chan struct{})
		s := &Server{proc: proc, exited: exited}
		var verified *supervision.Process
		s.mu.Lock()
		err := s.finishStartLocked(t.Context(), proc, exited, func(checked *supervision.Process) error {
			verified = checked
			s.waitErr = waitErr
			close(exited)
			return nil
		})
		s.mu.Unlock()
		failure, ok := err.(*launch.Failure)
		if !ok || !errors.Is(err, waitErr) || failure.Owned.PID() != 0 || s.ready || verified != proc || s.proc != proc || s.exited != exited {
			t.Fatal("socket result lost the unconfirmed occurrence or its cause", err)
		}
	})
	t.Run("canceled budget", func(t *testing.T) {
		ready, cancel := context.WithCancel(t.Context())
		defer cancel()
		exited := make(chan struct{})
		s := &Server{proc: proc, exited: exited}
		s.mu.Lock()
		err := s.finishStartLocked(ready, proc, exited, func(*supervision.Process) error {
			cancel()
			close(exited)
			return nil
		})
		s.mu.Unlock()
		_, held := err.(*launch.Failure)
		if !errors.Is(err, context.Canceled) || held || s.ready || s.proc != nil {
			t.Fatal("canceled start published readiness or retained a confirmed exit", err)
		}
	})
}

func TestCloseStopsOnlyTheLaunchWhoseStartItCanceled(t *testing.T) {
	for _, successor := range []bool{false, true} {
		name := "same launch"
		if successor {
			name = "later launch"
		}
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), fixtureReady(t))
			defer cancel()
			proc := &supervision.Process{}
			exited, started, canceled := make(chan struct{}), make(chan struct{}), make(chan struct{})
			close(exited)
			s := &Server{proc: proc, exited: exited, starting: true, startDone: started, startCancel: func() { close(canceled) }}
			result := make(chan error, 1)
			go func() { result <- s.Close() }()
			select {
			case <-canceled:
			case <-ctx.Done():
				close(started)
				t.Fatal("Close did not cancel its start", ctx.Err())
			}
			s.mu.Lock()
			s.starting, s.startDone, s.startCancel = false, nil, nil
			if successor {
				s.exited = make(chan struct{})
				close(s.exited)
			}
			current := s.exited
			close(started)
			s.mu.Unlock()
			select {
			case err := <-result:
				if err != nil {
					t.Fatal("Close failed", err)
				}
			case <-ctx.Done():
				t.Fatal("Close did not join the canceled start", ctx.Err())
			}
			if successor {
				if s.proc != proc || s.exited != current {
					t.Fatal("Close cleared the later launch")
				}
			} else if s.proc != nil || s.exited != nil {
				t.Fatal("Close left its own confirmed launch")
			}
		})
	}
}

// fixtureReady is a fixture's readiness budget: the invoking test's remaining
// deadline, within the five minutes New accepts. The fixture engine is a fresh
// copy of the test binary, and its first launch on a loaded machine takes from
// under a second to half a minute.
func fixtureReady(t *testing.T) time.Duration {
	t.Helper()
	budget := 5 * time.Minute
	if deadline, ok := t.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < budget {
			budget = remaining
		}
	}
	if budget <= 0 {
		t.Fatal("the test's deadline ended before its fixture started")
	}
	return budget
}

func TestTransportDiagnosticsDistinguishLaunchedFrontEndAndBackendPlan(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	cfg := Config{ProgramSHA256: strings.Repeat("a", 64), SDBackend: SDCppVulkan, WhisperBackend: WhisperCppVulkan, KokoroBackend: KokorosB17}
	logTransport(cfg)
	if strings.Contains(log.String(), "whisper-server") || strings.Contains(log.String(), "Kokoros") {
		t.Fatal("inactive audio plan claimed", log.String())
	}
	log.Reset()
	cfg.Transcription, cfg.Speech = true, true
	logTransport(cfg)
	var entries []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(log.String()), "\n") {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatal(err)
		}
		entries = append(entries, entry)
		if entry["level"] != "INFO" || entry["transport"] != "tcp-loopback" || entry["reason"] != "IPC not implemented in this adopter" || entry["pin"] == "unqualified" {
			t.Fatal(entry)
		}
		if entry["engine"] == "lemond" {
			if entry["scope"] != "launched" || entry["deny"] != "none" || entry["deny_reason"] != lemondUndenied {
				t.Fatal(entry)
			}
		} else if entry["scope"] != "adopter-plan" {
			t.Fatal(entry)
		}
	}
	if len(entries) != 4 {
		t.Fatal(entries)
	}
}

// windowsLaunch skips a test of the launch plan or its environment, which
// is built from the Windows system folder: the reviewed Lemonade package is
// Windows x64 only (packaging/windows-amd64.json, system_other.go).
func windowsLaunch(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("the reviewed Lemonade package and its launch plan are Windows only")
	}
}

func TestSelectedRuntimeEnvironment(t *testing.T) {
	windowsLaunch(t)
	t.Setenv("ABSTRACTION_RUNTIME_ENDPOINT", "stale-ambient")
	keys := launchKeys{api: "api", admin: "admin"}
	temp := t.TempDir()
	for _, selected := range []string{"", `\\.\pipe\private-runtime`} {
		env, e := childEnvironment(`C:\Windows`, temp, keys, selected)
		if e != nil {
			t.Fatal(e)
		}
		if e = validateEnvironment(env, temp, selected); e != nil {
			t.Fatal(e)
		}
		for _, item := range env {
			if strings.Contains(item, "stale-ambient") {
				t.Fatal("ambient routing inherited")
			}
		}
		if selected == "" {
			if e = validateEnvironment(append(slices.Clone(env), "ABSTRACTION_RUNTIME_ENDPOINT=other"), temp, selected); e == nil {
				t.Fatal("unconfigured route admitted")
			}
			continue
		}
		for _, bad := range []string{"ABSTRACTION_RUNTIME_ENDPOINT=other", "abstraction_runtime_endpoint=" + selected, "ABSTRACTION_LOG_SERVICE=other"} {
			if e = validateEnvironment(append(slices.Clone(env), bad), temp, selected); e == nil {
				t.Fatal("extra routing admitted", bad)
			}
		}
		without := slices.DeleteFunc(slices.Clone(env), func(s string) bool { return strings.HasPrefix(s, "ABSTRACTION_RUNTIME_ENDPOINT=") })
		if e = validateEnvironment(without, temp, selected); e == nil {
			t.Fatal("missing route admitted")
		}
		wrong := append(without, "ABSTRACTION_RUNTIME_ENDPOINT=other")
		if e = validateEnvironment(wrong, temp, selected); e == nil {
			t.Fatal("wrong route admitted")
		}
		cfg := planConfig(t)
		cfg.RuntimeEndpoint = selected
		replacement, e := (Binding{Program: cfg.Program, CacheDir: cfg.CacheDir, ConfigDir: cfg.ConfigDir, StateDir: t.TempDir()}).apply(cfg)
		if e != nil {
			t.Fatal(e)
		}
		if replacement.RuntimeEndpoint != selected {
			t.Fatal("binding discarded route")
		}
		running := &Server{cfg: Config{chatBackend: LlamaCppVulkanB10825, ModelsDir: t.TempDir(), RuntimeEndpoint: "later-config", TempDir: t.TempDir()}, launched: Config{LlamaBackend: LlamaCppVulkanB10825, RuntimeEndpoint: selected, TempDir: temp}, llamaHeld: true, launchEnv: env}
		if e = running.chatReadyLocked(); e != nil {
			t.Fatal(e)
		}
		running.launchEnv = wrong
		if e = running.chatReadyLocked(); e == nil {
			t.Fatal("chat accepted mismatched launched route")
		}
	}
}

func planConfig(t *testing.T) Config {
	t.Helper()
	windowsLaunch(t)
	dir := t.TempDir()
	return Config{
		Program: os.Args[0], CacheDir: filepath.Join(dir, "engine-cache"), ConfigDir: filepath.Join(dir, "engine-config"),
		Port: 41234, Models: []string{"user.ApprovedKlein"},
	}
}

func TestChildEnvironmentIsBuiltFromNothing(t *testing.T) {
	for name, value := range map[string]string{
		"HF_TOKEN": "hf_secret", "HF_ENDPOINT": "https://mirror.invalid", "HF_HOME": `C:\hf`, "HF_HUB_CACHE": `C:\hf\hub`,
		"LEMONADE_SDCPP_VULKAN_BIN": `C:\planted\sd-server.exe`, "LEMONADE_DEFAULTS_PATH": `C:\planted\defaults.json`,
		"LEMONADE_ALLOWED_ORIGINS": "https://example.invalid", "LEMONADE_OPENAI_API_KEY": "sk-cloud",
		"LLAMA_ARG_HOST": "0.0.0.0", "LLAMA_ARG_RPC": "192.0.2.1:50052", "LLAMA_CACHE": `C:\llama`,
		"HTTP_PROXY": "http://proxy.invalid:8080", "HTTPS_PROXY": "http://proxy.invalid:8080", "ALL_PROXY": "socks5://proxy.invalid",
		"NO_PROXY": "*", "OPENAI_API_KEY": "sk-user", "ROCM_PATH": `C:\planted\rocm`, "VK_ICD_FILENAMES": `C:\planted\icd.json`,
		"SystemRoot": `C:\planted`, "PATH": `C:\planted;C:\Windows\System32`, "USERPROFILE": `C:\planted\profile`,
	} {
		t.Setenv(name, value)
	}
	cfg := planConfig(t)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s.systemDir = func() (string, error) { return `C:\Windows`, nil }
	keys := launchKeys{api: strings.Repeat("a", 64), admin: strings.Repeat("b", 64)}
	plan, err := s.plan(keys)
	if err != nil {
		t.Fatal(err)
	}
	temp := filepath.Join(filepath.Dir(cfg.CacheDir), "engine-temp")
	want := []string{
		"LEMONADE_ADMIN_API_KEY=" + keys.admin, "LEMONADE_API_KEY=" + keys.api,
		`PATH=C:\Windows\System32;C:\Windows;C:\Windows\System32\Wbem`,
		"SystemDrive=C:", `SystemRoot=C:\Windows`, "TEMP=" + temp, "TMP=" + temp,
		"USERPROFILE=" + temp, `windir=C:\Windows`,
	}
	if !slices.Equal(plan.Env, want) {
		// Names only: a failing run must not print the inherited values.
		names := make([]string, 0, len(plan.Env))
		for _, item := range plan.Env {
			name, _, _ := strings.Cut(item, "=")
			names = append(names, name)
		}
		t.Fatalf("child environment names %q differ from the allow-list", names)
	}
	for _, bad := range []string{"HF_TOKEN=x", "LEMONADE_SDCPP_VULKAN_BIN=x", "LLAMA_ARG_HOST=0.0.0.0", "HTTPS_PROXY=x", "OPENAI_API_KEY=x", "USERPROFILE=" + temp} {
		if err := validateEnvironment(append(slices.Clone(want), bad), temp, ""); !errors.Is(err, ErrForbiddenEnvironment) {
			name, _, _ := strings.Cut(bad, "=")
			t.Fatalf("surplus %s accepted: %v", name, err)
		}
	}
	withoutProfile := slices.DeleteFunc(slices.Clone(want), func(item string) bool {
		return strings.HasPrefix(item, "USERPROFILE=")
	})
	if err := validateEnvironment(withoutProfile, temp, ""); !errors.Is(err, ErrForbiddenEnvironment) {
		t.Fatalf("missing private profile accepted: %v", err)
	}
	for _, bad := range []string{"USERPROFILE=" + filepath.Join(temp, "other"), "userprofile=" + temp} {
		if err := validateEnvironment(append(slices.Clone(withoutProfile), bad), temp, ""); !errors.Is(err, ErrForbiddenEnvironment) {
			t.Fatalf("changed private profile accepted: %v", err)
		}
	}
}

// Lemonade on Windows starts llama-server and sd-server with its own
// environment block (CreateProcessA with a null environment when the Vulkan
// backend adds no variable, process_windows.cpp), so the names the llama.cpp
// b10825 review forbids are refused by name as well: GGML_BACKEND_PATH loads
// the DLL it names, MTMD_* reach the multimodal helper, LLAMA_* carry
// LLAMA_ARG_* options, LLAMA_API_KEY and LLAMA_CACHE. A name added to the
// allow-list by mistake is still refused.
func TestForbiddenEngineEnvironmentRefusedWhateverTheAllowList(t *testing.T) {
	windowsLaunch(t)
	temp := filepath.Join(t.TempDir(), "engine-temp")
	keys := launchKeys{api: strings.Repeat("a", 64), admin: strings.Repeat("b", 64)}
	base, err := childEnvironment(`C:\Windows`, temp, keys, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := validateEnvironment(base, temp, ""); err != nil {
		t.Fatalf("reviewed environment refused: %v", err)
	}
	for _, name := range []string{
		"GGML_BACKEND_PATH", "GGML_VK_VISIBLE_DEVICES", "ggml_backend_path", "MTMD_BACKEND_DEVICE", "LLAMA_ARG_MEDIA_PATH",
		"LLAMA_API_KEY", "LLAMA_CACHE", "HF_TOKEN", "HTTPS_PROXY", "http_proxy", "ALL_PROXY", "NO_PROXY", "LEMONADE_SDCPP_VULKAN_BIN",
	} {
		upper := strings.ToUpper(name)
		childEnvironmentNames[upper] = true
		err := validateEnvironment(append(slices.Clone(base), name+"=x"), temp, "")
		delete(childEnvironmentNames, upper)
		if !errors.Is(err, ErrForbiddenEnvironment) {
			t.Fatalf("%s accepted once allow-listed: %v", name, err)
		}
	}
}

func TestLaunchPlanIsTheAllowList(t *testing.T) {
	cfg := planConfig(t)
	s, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.plan(launchKeys{api: strings.Repeat("a", 64), admin: strings.Repeat("b", 64)})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{cfg.CacheDir, cfg.ConfigDir, "--port", "41234", "--host", "127.0.0.1", "--no-broadcast"}
	if plan.Program != cfg.Program || !slices.Equal(plan.Args, want) {
		t.Fatalf("launch plan %q %q", plan.Program, plan.Args)
	}
}

func TestLaunchKeysComeFromTheRandomSource(t *testing.T) {
	a, err := newLaunchKeys(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := newLaunchKeys(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	if a == b || a.api == a.admin || !hex64.MatchString(a.api) || !hex64.MatchString(a.admin) {
		t.Fatalf("keys not fresh, distinct 256-bit values: %+v %+v", a, b)
	}
	if _, err := newLaunchKeys(bytes.NewReader(make([]byte, 64))); err == nil {
		t.Fatal("identical admin and API keys accepted")
	}
	if _, err := newLaunchKeys(bytes.NewReader(make([]byte, 40))); err == nil {
		t.Fatal("short random read accepted")
	}
}

func TestLaunchKeysTravelOnlyInTheChildEnvironment(t *testing.T) {
	t.Setenv("LEMONADE_API_KEY", "inherited-api")
	t.Setenv("LEMONADE_ADMIN_API_KEY", "inherited-admin")
	s, err := New(planConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	keys := launchKeys{api: strings.Repeat("a", 64), admin: strings.Repeat("b", 64)}
	plan, err := s.plan(keys)
	if err != nil {
		t.Fatal(err)
	}
	var api, admin []string
	for _, item := range plan.Env {
		name, value, _ := strings.Cut(item, "=")
		switch strings.ToUpper(name) {
		case "LEMONADE_API_KEY":
			api = append(api, value)
		case "LEMONADE_ADMIN_API_KEY":
			admin = append(admin, value)
		}
	}
	if !slices.Equal(api, []string{keys.api}) || !slices.Equal(admin, []string{keys.admin}) {
		t.Fatalf("child keys %q %q", api, admin)
	}
	for _, arg := range plan.Args {
		if strings.Contains(arg, keys.api) || strings.Contains(arg, keys.admin) {
			t.Fatal("key on the command line")
		}
	}
}

// The provider never passes these llama.cpp or lemond options. Each is refused
// by the allow-list wherever it appears in the argument list.
func TestForbiddenLaunchArgumentsRefused(t *testing.T) {
	cfg := planConfig(t)
	base := lemondArgs(cfg)
	if err := validateLemondArgs(base, cfg); err != nil {
		t.Fatalf("reviewed plan refused: %v", err)
	}
	for _, extra := range [][]string{
		{"--sleep-idle-seconds", "60"}, {"--rpc", "192.0.2.1:50052"}, {"--tools", "all"}, {"--agent"},
		{"--mcp-servers-config", "mcp.json"}, {"--mcp-servers-json", "{}"}, {"--webui-mcp-proxy"},
		{"-hf", "org/repo"}, {"--hf-repo", "org/repo"}, {"--model-url", "https://example.invalid/m.gguf"},
		{"--slot-save-path", "C:\\slots"}, {"--llamacpp-args", "--rpc x"}, {"--port", "41234"}, {"--host", "127.0.0.1"},
		{"--log-file", "C:\\out.log"}, {"C:\\another-cache"},
	} {
		for _, at := range []int{2, len(base)} {
			args := slices.Concat(base[:at], extra, base[at:])
			if err := validateLemondArgs(args, cfg); !errors.Is(err, ErrForbiddenArgument) {
				t.Fatalf("%q at %d accepted: %v", extra, at, err)
			}
		}
	}
	wide := slices.Clone(base)
	wide[slices.Index(wide, "--host")+1] = "0.0.0.0"
	if err := validateLemondArgs(wide, cfg); !errors.Is(err, ErrForbiddenArgument) {
		t.Fatalf("wildcard host accepted: %v", err)
	}
	other := slices.Clone(base)
	other[slices.Index(other, "--port")+1] = "13305"
	if err := validateLemondArgs(other, cfg); !errors.Is(err, ErrForbiddenArgument) {
		t.Fatalf("other port accepted: %v", err)
	}
	if err := validateLemondArgs(slices.DeleteFunc(slices.Clone(base), func(a string) bool { return a == "--no-broadcast" }), cfg); !errors.Is(err, ErrForbiddenArgument) {
		t.Fatalf("broadcast left on: %v", err)
	}
	for _, token := range base {
		if strings.HasPrefix(strings.ToUpper(token), "LLAMA_ARG_") {
			t.Fatalf("launch plan carries %s", token)
		}
	}
}
