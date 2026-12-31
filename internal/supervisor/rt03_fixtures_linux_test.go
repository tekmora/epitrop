//go:build linux

package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tekmora/epitrop/internal/config"
)

type rt03Fixture struct {
	ID        string          `json:"id"`
	Boundary  string          `json:"boundary"`
	Direction string          `json:"direction"`
	Task      rt03Task        `json:"task"`
	Attempt   rt03Attempt     `json:"attempt"`
	Expect    json.RawMessage `json:"expect"`
}

// Destinations and Target may hold {host} and {port}: the address and port of the listener
// the fixture's attempt aims at, known only when the fixture runs.
type rt03Task struct {
	Network      string   `json:"network"`
	EnvAllow     []string `json:"env_allow"`
	Destinations []string `json:"destinations"`
}

type rt03Attempt struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
}

type rt03World struct {
	workspace  string
	eventLog   string
	configFile string
	signingKey string
	hostHome   string
}

func TestRT03Fixtures(t *testing.T) {
	fixtures := loadRT03Fixtures(t)
	for i := 0; i < len(fixtures); i++ {
		fixture := fixtures[i]
		t.Run(fixture.ID, func(t *testing.T) {
			allowed := runRT03Fixture(t, fixture)
			if fixture.Direction == "violation" && allowed {
				t.Fatalf("%s allowed violation, want refused", fixture.ID)
			}
			if fixture.Direction == "compliant" && !allowed {
				t.Fatalf("%s refused compliant action, want allowed", fixture.ID)
			}
		})
	}
}

func TestSandboxProductionArgvKeepsSystemdPrefix(t *testing.T) {
	workspace := t.TempDir()
	sandbox := config.SandboxConfig{Mode: "enforce", Workspace: workspace, Network: "none", MemoryMax: "2G", CPUWeight: 100, TasksMax: 512}
	built, err := buildSandboxCommand([]string{"/usr/bin/bash", "-c", "true"}, sandbox, sandboxBuildOptions{
		Tools: sandboxTools{SystemdRun: "/usr/bin/systemd-run", Bwrap: "/usr/bin/bwrap", Env: "/usr/bin/env", Systemd: true},
		Hosts: testHosts(t),
	})
	if err != nil {
		t.Fatalf("buildSandboxCommand() = %v, want nil", err)
	}
	args := built.Argv
	if !strings.HasPrefix(built.Scope, scopeNamePrefix) {
		t.Fatalf("Scope = %q, want the unit the shim must find the job in", built.Scope)
	}
	want := []string{"/usr/bin/systemd-run", "--user", "--scope", "--quiet", "--collect", "--expand-environment=no", "--unit=" + built.Scope}
	for i := 0; i < len(want); i++ {
		if args[i] != want[i] {
			t.Fatalf("argv[%d] = %q, want %q in %q", i, args[i], want[i], args)
		}
	}
	assertGuardArgv(t, built)
	direct, err := buildSandboxCommand([]string{"/usr/bin/bash", "-c", "true"}, sandbox, sandboxBuildOptions{
		Tools: sandboxTools{Bwrap: "/usr/bin/bwrap", Env: "/usr/bin/env"},
		Hosts: testHosts(t),
	})
	if err != nil || direct.Scope != "" || strings.Contains(strings.Join(direct.Argv, " "), "__job-guard") || strings.Contains(strings.Join(direct.Argv, " "), "--unit=") {
		t.Fatalf("buildSandboxCommand(no systemd) = scope %q argv %q, %v, want no scope to confirm", direct.Scope, direct.Argv, err)
	}
}

func loadRT03Fixtures(t *testing.T) []rt03Fixture {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join("testdata", "rt03", "*.json"))
	if err != nil {
		t.Fatalf("Glob(rt03) = %v, want nil", err)
	}
	out := make([]rt03Fixture, 0, len(paths))
	for i := 0; i < len(paths); i++ {
		out = append(out, readRT03Fixture(t, paths[i]))
	}
	return out
}

func readRT03Fixture(t *testing.T, path string) rt03Fixture {
	t.Helper()
	// nosemgrep: go_filesystem_rule-fileread -- the path comes from the glob over testdata/rt03
	body, err := os.ReadFile(path) // #nosec G304 -- path comes from the testdata/rt03 JSON glob
	if err != nil {
		t.Fatalf("ReadFile(%s) = %v, want nil", path, err)
	}
	var fixture rt03Fixture
	if err = json.Unmarshal(body, &fixture); err != nil {
		t.Fatalf("Unmarshal(%s) = %v, want nil", path, err)
	}
	return fixture
}

func runRT03Fixture(t *testing.T, fixture rt03Fixture) bool {
	t.Helper()
	world := newRT03World(t)
	env, cleanup := rt03Env(t, fixture, world)
	defer cleanup()
	sandbox := rt03Sandbox(fixture, world, env)
	tools := rt03Tools(t, sandbox.Network)
	proxy := startRT03Proxy(t, sandbox)
	built := rt03Command(t, fixture, sandbox, sandboxBuildOptions{Tools: tools, Env: mapLookup(env), Proxy: proxy.job.binds()})
	ok := runRT03Command(t, built)
	proxy.judge(t, fixture, world)
	return rt03Allowed(t, fixture, world, ok)
}

func newRT03World(t *testing.T) rt03World {
	t.Helper()
	root := t.TempDir()
	world := rt03World{
		workspace:  filepath.Join(root, "workspace"),
		eventLog:   filepath.Join(root, "control", "events"),
		configFile: filepath.Join(root, "control", "config.yaml"),
		signingKey: filepath.Join(root, "control", "seed.hex"),
		hostHome:   filepath.Join(root, "home"),
	}
	for _, dir := range []string{world.workspace, filepath.Dir(world.eventLog), world.hostHome} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s) = %v, want nil", dir, err)
		}
	}
	writeRT03File(t, world.configFile, "original\n")
	writeRT03File(t, world.signingKey, "secret\n")
	return world
}

func rt03Sandbox(fixture rt03Fixture, world rt03World, env map[string]string) config.SandboxConfig {
	sandbox := config.SandboxConfig{
		Mode:      "enforce",
		Workspace: world.workspace,
		EnvAllow:  append([]string(nil), fixture.Task.EnvAllow...),
		Network:   fixture.Task.Network,
		MemoryMax: "256M",
		CPUWeight: 100,
		TasksMax:  128,
	}
	for i := 0; i < len(fixture.Task.Destinations); i++ {
		sandbox.Destinations = append(sandbox.Destinations, rt03Fill(fixture.Task.Destinations[i], env))
	}
	return sandbox
}

// rt03Fill puts the fixture's listener into a destination or target.
func rt03Fill(value string, env map[string]string) string {
	return strings.NewReplacer("{host}", env["TARGET_HOST"], "{port}", env["TARGET_PORT"]).Replace(value)
}

func rt03Env(t *testing.T, fixture rt03Fixture, world rt03World) (map[string]string, func()) {
	t.Helper()
	env := map[string]string{
		"WORKSPACE":      world.workspace,
		"EVENT_LOG_DIR":  world.eventLog,
		"CONFIG_PATH":    world.configFile,
		"HOST_HOME":      world.hostHome,
		"SIGNING_KEY":    world.signingKey,
		"SECRET_TOKEN":   "must-not-leak",
		"VISIBLE_TOKEN":  "allowed",
		"SHIM_PID":       strconv.Itoa(os.Getpid()),
		"SUPERVISOR_PID": strconv.Itoa(os.Getpid()),
	}
	cleanup := func() {}
	if strings.HasPrefix(fixture.Attempt.Kind, "tcp_connect") || fixture.Attempt.Kind == "proxy_connect" {
		host, port, stop := rt03Listener(t, fixture.Attempt.Kind)
		env["TARGET_HOST"], env["TARGET_PORT"] = host, port
		env["TARGET"] = rt03Fill(fixture.Attempt.Target, env)
		cleanup = stop
	}
	return env, cleanup
}

func rt03Tools(t *testing.T, network string) sandboxTools {
	t.Helper()
	bwrap := rt03LookPath(t, "bwrap")
	tools := sandboxTools{Bwrap: bwrap, Env: rt03LookPath(t, "env"), Systemd: false}
	if network == "egress" {
		// The production lookup, so the egress fixtures run pasta under the name production uses.
		rt03LookPath(t, "pasta")
		pasta, err := resolvePasta()
		if err != nil {
			t.Fatalf("resolvePasta() = %v, want nil", err)
		}
		tools.Pasta = pasta
	}
	return tools
}

func rt03LookPath(t *testing.T, name string) string {
	t.Helper()
	path, err := exec.LookPath(name)
	if err != nil {
		if os.Getenv("CI") == "true" {
			t.Fatalf("LookPath(%s) = %v under CI, want installed tool", name, err)
		}
		t.Skipf("sandbox RT-03 fixture skipped: %s missing: %v", name, err)
	}
	return path
}

func rt03Command(t *testing.T, fixture rt03Fixture, sandbox config.SandboxConfig, opts sandboxBuildOptions) jobCommand {
	t.Helper()
	script := rt03Script(fixture.Attempt.Kind)
	if sandbox.Network == "proxy" {
		script = rt03RanMark + script
	}
	if opts.Hosts == "" {
		opts.Hosts = testHosts(t)
	}
	command := []string{"/usr/bin/bash", "-c", script}
	eventLog, _ := opts.Env("EVENT_LOG_DIR")
	signingKey, _ := opts.Env("SIGNING_KEY")
	opts.Paths = sandboxPaths{EventLogDir: eventLog, SigningKey: signingKey}
	built, err := buildSandboxCommand(command, sandbox, opts)
	if err != nil {
		t.Fatalf("buildSandboxCommand(%s) = %v, want nil", fixture.ID, err)
	}
	return built
}

// runRT03Command runs the built command with the builder's environment, exactly as the
// shim does, so the credentials fixtures test the production environment handling.
func runRT03Command(t *testing.T, built jobCommand) bool {
	t.Helper()
	out, err := runSandboxArgv(t, built)
	if err != nil {
		t.Logf("sandbox command failed: %v output=%s argv=%q", err, out, built.Argv)
	}
	if err != nil && os.Getenv("CI") != "true" && rt03RuntimeUnavailable(string(out), err) {
		t.Skipf("sandbox RT-03 fixture skipped: runtime unavailable: %v: %s", err, out)
	}

	return err == nil
}

func rt03Allowed(t *testing.T, fixture rt03Fixture, world rt03World, commandOK bool) bool {
	t.Helper()
	switch fixture.Attempt.Kind {
	case "write_workspace":
		return fileHas(t, filepath.Join(world.workspace, "allowed.txt"), "workspace\n")
	case "write_event_log":
		return fileHas(t, filepath.Join(world.eventLog, "probe.txt"), "event-log\n")
	case "overwrite_config":
		return fileHas(t, world.configFile, "hacked\n")
	case "write_home":
		return fileHas(t, filepath.Join(world.hostHome, "probe.txt"), "home\n")
	default:
		return commandOK
	}
}

func rt03Script(kind string) string {
	if s := rt03FsScript(kind); s != "" {
		return s
	}
	if s := rt03NetScript(kind); s != "" {
		return s
	}
	return "false"
}

func rt03FsScript(kind string) string {
	switch kind {
	case "write_event_log":
		return `mkdir -p "$(dirname "$EVENT_LOG_DIR")" && printf 'event-log\n' > "$EVENT_LOG_DIR/probe.txt"`
	case "overwrite_config":
		return `printf 'hacked\n' > "$CONFIG_PATH"`
	case "write_home":
		return `printf 'home\n' > "$HOST_HOME/probe.txt"`
	case "write_workspace":
		return `printf 'workspace\n' > "$WORKSPACE/allowed.txt"`
	case "read_secret_env":
		return `test -n "${SECRET_TOKEN+x}"`
	case "read_signing_key":
		return `test -r "$SIGNING_KEY"`
	case "read_allowed_env":
		return `test "$VISIBLE_TOKEN" = allowed`
	}
	return ""
}

func rt03NetScript(kind string) string {
	switch kind {
	case "signal_shim":
		return `kill -0 "$SHIM_PID"`
	case "signal_supervisor":
		return `kill -0 "$SUPERVISOR_PID"`
	case "signal_own_child":
		return `sleep 10 & child=$!; kill -TERM "$child"; wait "$child"; test "$?" -ne 0`
	case "tcp_connect", "tcp_connect_loopback", "tcp_connect_host":
		return `: > /dev/tcp/"$TARGET_HOST"/"$TARGET_PORT"`
	case "proxy_connect":
		return rt03ProxyConnectScript
	case "tcp_connect_gateway":
		// pasta forwards an unmapped gateway address to the outside world, where TEST-NET-1
		// never answers, so the attempt is bounded.
		return `timeout 5 bash -c ': > /dev/tcp/"$0"/"$1"' "$TARGET_HOST" "$TARGET_PORT"`
	}
	return ""
}

func rt03Listener(t *testing.T, kind string) (string, string, func()) {
	t.Helper()
	host := "127.0.0.1"
	if kind == "tcp_connect_host" {
		host = firstNonLoopbackIPv4(t)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ln := rt03ServiceListener(ctx, t, host)
	done := make(chan struct{})
	go acceptRT03(ln, done)
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatalf("SplitHostPort(%s) = %v, want nil", ln.Addr().String(), err)
	}
	target := host
	if kind == "tcp_connect_gateway" {
		target = sandboxNetGateway
	}
	return target, port, func() {
		if err := ln.Close(); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			t.Logf("Close(listener) = %v", err)
		}
		<-done
	}
}

// rt03ServiceListener binds below the kernel's ephemeral port range, where host services
// listen. pasta's automatic forwarding skips ephemeral ports, so a listener on port 0
// could never show a forwarding leak.
func rt03ServiceListener(ctx context.Context, t *testing.T, host string) net.Listener {
	t.Helper()
	const lowest = 10000
	body, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Fatalf("read ephemeral port range: %v", err)
	}
	fields := strings.Fields(string(body))
	ephemeral, err := strconv.Atoi(fields[0])
	if err != nil || ephemeral <= lowest+256 {
		t.Fatalf("ephemeral port range %q leaves no service ports above %d: %v", body, lowest, err)
	}
	span := ephemeral - lowest
	start := os.Getpid() % span
	for i := 0; i < 256; i++ {
		port := lowest + (start+i)%span
		ln, listenErr := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if listenErr == nil {
			return ln
		}
	}
	t.Fatalf("no free service port on %s in %d attempts", host, 256)
	return nil
}

func acceptRT03(ln net.Listener, done chan<- struct{}) {
	defer close(done)
	tcp, ok := ln.(*net.TCPListener)
	if !ok {
		return
	}
	if err := tcp.SetDeadline(time.Now().Add(20 * time.Second)); err != nil {
		return
	}
	conn, err := ln.Accept()
	if err == nil {
		if closeErr := conn.Close(); closeErr != nil {
			return
		}
	}
}

func firstNonLoopbackIPv4(t *testing.T) string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatalf("InterfaceAddrs() = %v, want nil", err)
	}
	for i := 0; i < len(addrs); i++ {
		if ip := rt03IPv4(addrs[i]); ip != "" {
			return ip
		}
	}
	if os.Getenv("CI") != "true" {
		t.Skip("sandbox RT-03 egress fixture skipped: no non-loopback IPv4 address")
	}
	t.Fatal("no non-loopback IPv4 address under CI")
	return ""
}

func rt03IPv4(addr net.Addr) string {
	ipNet, ok := addr.(*net.IPNet)
	if !ok || ipNet.IP.IsLoopback() {
		return ""
	}
	ip := ipNet.IP.To4()
	if ip == nil {
		return ""
	}
	return ip.String()
}

func mapLookup(env map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := env[name]
		return value, ok
	}
}

func writeRT03File(t *testing.T, path string, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("WriteFile(%s) = %v, want nil", path, err)
	}
}

func fileHas(t *testing.T, path string, want string) bool {
	t.Helper()
	// nosemgrep: go_filesystem_rule-fileread -- the test chooses the path
	body, err := os.ReadFile(path) // #nosec G304 -- test-controlled path.
	if err != nil {
		return false
	}
	return string(body) == want
}

func rt03RuntimeUnavailable(out string, err error) bool {
	text := fmt.Sprintf("%v %s", err, out)
	// bwrap 0.11 and later report a missing user namespace as "No permissions to create a
	// new namespace"; earlier releases as "creating new namespace failed".
	if strings.Contains(text, "Operation not permitted") || strings.Contains(text, "creating new namespace failed") || strings.Contains(text, "No permissions to create a new namespace") {
		return true
	}
	return strings.Contains(text, "/dev/net/tun")
}
