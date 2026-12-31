//go:build linux

package supervisor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

func TestSandboxArgvCarriesNoEnvValues(t *testing.T) {
	const secret = "s3cr3t-value-never-on-argv"
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Network: "egress", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512, EnvAllow: []string{"FORGE_TOKEN"}}
	built, err := buildSandboxCommand([]string{"/usr/bin/true"}, sandbox, sandboxBuildOptions{
		Tools: sandboxTools{SystemdRun: "/usr/bin/systemd-run", Bwrap: "/usr/bin/bwrap", Pasta: "/usr/bin/pasta", Env: "/usr/bin/env", Systemd: true},
		Env:   mapLookup(map[string]string{"FORGE_TOKEN": secret, "XDG_RUNTIME_DIR": "/run/user/1000", "UNLISTED": "x"}),
		Hosts: testHosts(t),
	})
	if err != nil {
		t.Fatalf("buildSandboxCommand() = %v, want nil", err)
	}
	for i := 0; i < len(built.Argv); i++ {
		if strings.Contains(built.Argv[i], secret) {
			t.Fatalf("argv[%d] = %q carries the secret, want it only in the environment", i, built.Argv[i])
		}
	}
	env := strings.Join(built.Env, "\n")
	if !strings.Contains(env, "FORGE_TOKEN="+secret) || !strings.Contains(env, "XDG_RUNTIME_DIR=/run/user/1000") || strings.Contains(env, "UNLISTED=") {
		t.Fatalf("env = %q, want the allowlisted and bus variables only", built.Env)
	}
	// The builder binds and runs the command at its resolved path; some distributions make
	// /usr/bin/true a symlink.
	truePath, err := filepath.EvalSymlinks("/usr/bin/true")
	if err != nil {
		t.Fatalf("EvalSymlinks(/usr/bin/true) = %v, want nil", err)
	}
	argv := strings.Join(built.Argv, " ")
	for _, want := range []string{"-- /usr/bin/env --ignore-signal=TERM /usr/bin/pasta", "--address 192.0.2.2", "--map-host-loopback none", "-T none -U none", "-D none", "--unsetenv XDG_RUNTIME_DIR", "--unsetenv DBUS_SESSION_BUS_ADDRESS", "--unsetenv INVOCATION_ID", "-- /usr/bin/env --default-signal=TERM " + truePath} {
		if !strings.Contains(argv, want) {
			t.Fatalf("argv = %q, want %q", argv, want)
		}
	}
}

func TestSandboxJobSeesExactlyItsEnvironment(t *testing.T) {
	tools := rt03Tools(t, "none")
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512, EnvAllow: []string{"ALLOWED"}}
	built, err := buildSandboxCommand([]string{"/usr/bin/env"}, sandbox, sandboxBuildOptions{
		Tools: tools,
		Env:   mapLookup(map[string]string{"ALLOWED": "yes", "SECRET": "no", "XDG_RUNTIME_DIR": "/run/user/1", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/x"}),
		Hosts: testHosts(t),
	})
	if err != nil {
		t.Fatalf("buildSandboxCommand() = %v, want nil", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, built.Argv[0], built.Argv[1:]...) // #nosec G204 -- argv built by sandbox builder under test.
	cmd.Env = append(append([]string(nil), built.Env...), "INVOCATION_ID=systemd-would-add-this")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && os.Getenv("CI") != "true" && rt03RuntimeUnavailable(string(exit.Stderr), err) {
			t.Skipf("sandbox environment test skipped: runtime unavailable: %v: %s", err, exit.Stderr)
		}
		t.Fatalf("sandboxed env = %v, want nil", err)
	}
	var names []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		names = append(names, strings.SplitN(line, "=", 2)[0])
	}
	sort.Strings(names)
	if got, want := strings.Join(names, ","), "ALLOWED,HOME,PATH,PWD,TMPDIR"; got != want {
		t.Fatalf("variables inside the sandbox = %s, want exactly %s", got, want)
	}
}

func TestSandboxRuntimeRefusesWorkspaceChangedSinceLoad(t *testing.T) {
	base := t.TempDir()
	other := filepath.Join(base, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatalf("Mkdir(other) = %v, want nil", err)
	}
	workspace := filepath.Join(base, "workspace")
	if err := os.Symlink(other, workspace); err != nil {
		t.Fatalf("Symlink(workspace) = %v, want nil", err)
	}
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: workspace, Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	_, err := buildSandboxCommand([]string{"/usr/bin/true"}, sandbox, sandboxBuildOptions{
		Tools: sandboxTools{Bwrap: "/usr/bin/bwrap"},
	})
	if err == nil || !strings.Contains(err.Error(), "changed since config load") {
		t.Fatalf("buildSandboxCommand(workspace now a symlink) = %v, want refusal", err)
	}
}

// TestSandboxedJobDiesWithItsShim proves the job inside the sandbox, not only bwrap, dies
// with a killed shim: the job's heartbeat file stops growing.
func TestSandboxedJobDiesWithItsShim(t *testing.T) {
	requireSystemdUserScope(t)
	job := sandboxedSupervisorJob(t, "sandbox-orphan", untilStopped(`printf . >> "$PWD/beat";`, 50*time.Millisecond))
	beat := filepath.Join(job.Sandbox.Workspace, "beat")
	sup := testSupervisor(t, job)
	if err := sup.Start(testContext(t), job.Name); err != nil {
		t.Fatalf("Start() = %v, want nil", err)
	}
	if !waitUntil(func() bool { return fileSize(beat) != 0 }) {
		t.Fatalf("heartbeat %s never started", beat)
	}
	before := statusOne(t, sup, job.Name)
	assertSafeSignalPID(t, before.ShimPID)
	proc := os.Process{Pid: before.ShimPID}
	if err := proc.Signal(os.Kill); err != nil {
		t.Fatalf("SIGKILL shim %d = %v, want nil", before.ShimPID, err)
	}
	waitForProcessGone(t, before.PID)
	stable := false
	for i := 0; i < 20 && !stable; i++ {
		first := fileSize(beat)
		time.Sleep(300 * time.Millisecond)
		stable = fileSize(beat) == first
	}
	if !stable {
		t.Fatalf("heartbeat %s still growing after the shim was killed: the sandboxed job outlived its shim", beat)
	}
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

func TestSandboxPreflightRefusesTIOCSTI(t *testing.T) {
	old := sandboxReadFile
	t.Cleanup(func() { sandboxReadFile = old })
	sandboxReadFile = func(string) ([]byte, error) { return []byte("1\n"), nil }
	if err := requireTIOCSTIDisabled(); err == nil || !strings.Contains(err.Error(), "must be 0") {
		t.Fatalf("requireTIOCSTIDisabled(legacy_tiocsti=1) = %v, want refusal", err)
	}
	sandboxReadFile = func(string) ([]byte, error) { return []byte("0\n"), nil }
	if err := requireTIOCSTIDisabled(); err != nil {
		t.Fatalf("requireTIOCSTIDisabled(legacy_tiocsti=0) = %v, want nil", err)
	}
}

func TestSandboxPreflightRefusesMissingPasta(t *testing.T) {
	rt03LookPath(t, "systemd-run")
	rt03LookPath(t, "bwrap")
	old := sandboxLookPath
	t.Cleanup(func() { sandboxLookPath = old })
	sandboxLookPath = func(name string) (string, error) {
		if name == "pasta" {
			return "", exec.ErrNotFound
		}
		return old(name)
	}
	if _, err := sandboxToolchain(config.SandboxConfig{Network: "egress"}, sandboxTools{}); err == nil || !strings.Contains(err.Error(), "sandbox: pasta") {
		t.Fatalf("sandboxToolchain(egress, no pasta) = %v, want pasta refusal", err)
	}
}

func TestSandboxRuntimeRefusesWorkspaceOverlappingEventLog(t *testing.T) {
	base := t.TempDir()
	events := filepath.Join(base, "events")
	if err := os.Mkdir(events, 0o700); err != nil {
		t.Fatalf("Mkdir(events) = %v, want nil", err)
	}
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: base, Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	_, err := buildSandboxCommand([]string{"/usr/bin/true"}, sandbox, sandboxBuildOptions{
		Paths: sandboxPaths{EventLogDir: events},
		Tools: sandboxTools{Bwrap: "/usr/bin/bwrap", Env: "/usr/bin/env"},
	})
	if err == nil || !strings.Contains(err.Error(), "overlaps protected path") {
		t.Fatalf("buildSandboxCommand(workspace contains the event log) = %v, want refusal", err)
	}
}

// withToolLookPath makes the sandbox preflight find one tool at the given path.
func withToolLookPath(t *testing.T, tool string, path string) {
	t.Helper()
	old := sandboxLookPath
	t.Cleanup(func() { sandboxLookPath = old })
	sandboxLookPath = func(name string) (string, error) {
		if name == tool {
			return path, nil
		}
		return old(name)
	}
}

func TestSandboxPreflightRefusesEnvOutsideUsr(t *testing.T) {
	body, err := os.ReadFile(rt03LookPath(t, "env"))
	if err != nil {
		t.Fatalf("read env: %v", err)
	}
	outside := filepath.Join(t.TempDir(), "env")
	// #nosec G703 -- outside is the env copy under t.TempDir.
	if err = os.WriteFile(outside, body, 0o600); err != nil {
		t.Fatalf("copy env: %v", err)
	}
	withToolLookPath(t, "env", outside)
	if _, err = resolveSignalEnv(); err == nil || !strings.Contains(err.Error(), "outside /usr") {
		t.Fatalf("resolveSignalEnv(%s) = %v, want outside-/usr refusal", outside, err)
	}
}

func TestSandboxPreflightRefusesEnvWithoutSignalFlags(t *testing.T) {
	withToolLookPath(t, "env", rt03LookPath(t, "false"))
	if _, err := resolveSignalEnv(); err == nil || !strings.Contains(err.Error(), "lacks --ignore-signal") {
		t.Fatalf("resolveSignalEnv(false) = %v, want probe refusal", err)
	}
}

// oldScopeRunner stands in for a systemd-run older than 254: it knows --version and refuses
// --expand-environment the way getopt refuses an unknown option.
const oldScopeRunner = `#!/bin/sh
for arg in "$@"; do
	case "$arg" in
	--expand-environment=*) echo "systemd-run: unrecognized option '$arg'" >&2; exit 1 ;;
	esac
done
echo "systemd 253 (stand-in)"
`

func TestSandboxPreflightRefusesScopeRunnerWithoutNoExpand(t *testing.T) {
	old := filepath.Join(t.TempDir(), "systemd-run")
	if err := os.WriteFile(old, []byte(oldScopeRunner), 0o700); err != nil { // #nosec G306 -- a stand-in the test must be able to start.
		t.Fatalf("WriteFile(stand-in) = %v, want nil", err)
	}
	withToolLookPath(t, "systemd-run", old)
	if _, err := resolveScopeRunner(); err == nil || !strings.Contains(err.Error(), "lacks --expand-environment") || !strings.Contains(err.Error(), "unrecognized option") {
		t.Fatalf("resolveScopeRunner(stand-in for systemd 253) = %v, want a refusal that names the switch and carries the tool's message", err)
	}
	if _, err := sandboxToolchain(config.SandboxConfig{Network: "none"}, sandboxTools{}); err == nil || !strings.Contains(err.Error(), "lacks --expand-environment") {
		t.Fatalf("sandboxToolchain(stand-in for systemd 253) = %v, want the preflight to refuse", err)
	}
	withToolLookPath(t, "systemd-run", filepath.Join(t.TempDir(), "absent"))
	if _, err := resolveScopeRunner(); err == nil || !strings.Contains(err.Error(), "sandbox: systemd-run:") || strings.Contains(err.Error(), "lacks") {
		t.Fatalf("resolveScopeRunner(absent) = %v, want the missing tool named, not its switch", err)
	}
}

// TestSandboxedJobArgumentsArriveUnexpanded: a job gets its arguments as its config wrote
// them. systemd-run would rewrite them from its own environment, which carries the env_allow
// values: the value would land on the argv, and an unset $NAME argument would be dropped.
func TestSandboxedJobArgumentsArriveUnexpanded(t *testing.T) {
	requireSystemdUserScope(t)
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Network: "none", MemoryMax: "256M", CPUWeight: 100, TasksMax: 128, EnvAllow: []string{"ALLOWED"}}
	requireSandboxToolchain(t, sandbox)
	args := []string{"${ALLOWED}", "$ALLOWED", "a$$b", "$UNSET_NAME", "--flag=${ALLOWED}"}
	built, err := buildSandboxCommand(append([]string{"/usr/bin/printf", `%s\n`}, args...), sandbox, sandboxBuildOptions{
		Env: func(name string) (string, bool) {
			if name == "ALLOWED" {
				return "value-from-the-environment", true
			}
			return os.LookupEnv(name)
		},
		Hosts: testHosts(t),
	})
	if err != nil {
		t.Fatalf("buildSandboxCommand() = %v, want nil", err)
	}
	out, err := runSandboxArgv(t, built)
	if err != nil {
		if os.Getenv("CI") != "true" && rt03RuntimeUnavailable(string(out), err) {
			t.Skipf("sandbox argument test skipped: runtime unavailable: %v: %s", err, out)
		}
		t.Fatalf("sandboxed printf = %v, want nil; job log=%s", err, out)
	}
	if got, want := string(out), strings.Join(args, "\n")+"\n"; got != want {
		t.Fatalf("arguments inside the sandbox = %q, want them unchanged: %q", got, want)
	}
}

func TestSandboxRuntimeRefusesInputExposingSigningKey(t *testing.T) {
	keyDir := t.TempDir()
	key := filepath.Join(keyDir, "seed")
	if err := os.WriteFile(key, []byte("seed"), 0o600); err != nil {
		t.Fatalf("WriteFile(key) = %v, want nil", err)
	}
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Inputs: []string{keyDir}, Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	_, err := buildSandboxCommand([]string{"/usr/bin/true"}, sandbox, sandboxBuildOptions{
		Paths: sandboxPaths{SigningKey: key},
		Tools: sandboxTools{Bwrap: "/usr/bin/bwrap", Env: "/usr/bin/env"},
	})
	if err == nil || !strings.Contains(err.Error(), "input "+keyDir+" overlaps protected path") {
		t.Fatalf("buildSandboxCommand(input contains the signing key) = %v, want refusal", err)
	}
}

func TestSandboxRuntimeRefusesInputChangedSinceLoad(t *testing.T) {
	base := t.TempDir()
	target := filepath.Join(base, "elsewhere")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatalf("Mkdir(target) = %v, want nil", err)
	}
	input := filepath.Join(base, "input")
	if err := os.Symlink(target, input); err != nil {
		t.Fatalf("Symlink(input) = %v, want nil", err)
	}
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: t.TempDir(), Inputs: []string{input}, Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	_, err := buildSandboxCommand([]string{"/usr/bin/true"}, sandbox, sandboxBuildOptions{
		Tools: sandboxTools{Bwrap: "/usr/bin/bwrap", Env: "/usr/bin/env"},
	})
	if err == nil || !strings.Contains(err.Error(), "input "+input+" now resolves to "+target) {
		t.Fatalf("buildSandboxCommand(input now a symlink) = %v, want refusal", err)
	}
}

func TestRT03RuntimeUnavailableRecognisesBwrapMessages(t *testing.T) {
	exit := errors.New("exit status 1")
	for _, out := range []string{
		"bwrap: No permissions to create a new namespace, likely because the kernel does not allow non-privileged user namespaces.",
		"bwrap: Creating new namespace failed: Operation not permitted",
	} {
		if !rt03RuntimeUnavailable(out, exit) {
			t.Fatalf("rt03RuntimeUnavailable(%q) = false, want true", out)
		}
	}
	if rt03RuntimeUnavailable("bash: line 1: /workspace/x: Read-only file system", exit) {
		t.Fatal("rt03RuntimeUnavailable(job failure) = true, want false: a job failure must not skip")
	}
}

func TestResolvePastaKeepsTheNamePastaChoosesItsModeBy(t *testing.T) {
	dir := t.TempDir()
	passt := filepath.Join(dir, "passt")
	// #nosec G306 -- the fake executable must be executable and is private to t.TempDir
	if err := os.WriteFile(passt, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatalf("WriteFile(passt) = %v, want nil", err)
	}
	pasta := filepath.Join(dir, "pasta")
	if err := os.Symlink("passt", pasta); err != nil {
		t.Fatalf("Symlink(pasta) = %v, want nil", err)
	}
	old := sandboxLookPath
	t.Cleanup(func() { sandboxLookPath = old })
	sandboxLookPath = func(name string) (string, error) {
		if name == "pasta" {
			return pasta, nil
		}
		return old(name)
	}
	got, err := resolvePasta()
	if err != nil || got != pasta {
		t.Fatalf("resolvePasta() = %q, %v, want %q: started as passt it refuses --config-net", got, err, pasta)
	}
	sandboxLookPath = func(string) (string, error) { return "pasta", nil }
	if _, err = resolvePasta(); err == nil || !strings.Contains(err.Error(), "not absolute") {
		t.Fatalf("resolvePasta(relative) = %v, want refusal", err)
	}
}

// Scoped commands reserve stdin and stdout for the handshake. Both job
// streams go to the shim log. Direct fixtures have no guard.
func runSandboxArgv(t *testing.T, built jobCommand) ([]byte, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var out []byte
	var err error
	if built.Scope == "" {
		// #nosec G204 -- the argv is the sandbox command the test built
		// nosemgrep: go.lang.security.audit.dangerous-exec-command.dangerous-exec-command -- the arguments are the sandbox command this test built
		cmd := exec.CommandContext(ctx, built.Argv[0], built.Argv[1:]...) // nosemgrep: go_subproc_rule-subproc -- the arguments are the sandbox command this test built
		cmd.Env = built.Env
		out, err = cmd.CombinedOutput()
	} else {
		cfg := validShimConfig(t, "argv")
		log, openErr := openRotatingLog(cfg.LogPath, cfg.LogRotation)
		if openErr != nil {
			t.Fatal(openErr)
		}
		stream, job, started, startErr := startConfirmedJob(ctx, cfg, built, log)
		err = startErr
		if started != "" {
			err = errors.Join(err, job.waitUncollected(), job.Wait())
		}
		_, cleanupErr := job.finishScope()
		err = errors.Join(err, cleanupErr, stream.drain(shimDrainTimeout(0)), log.Close())
		out = mustReadLogFile(t, cfg.LogPath)
	}
	if ctx.Err() != nil {
		t.Fatalf("sandbox command timed out: %v output=%s", ctx.Err(), out)
	}
	return out, err
}
