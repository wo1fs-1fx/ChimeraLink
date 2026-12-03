//go:build linux

package platform

import (
	"bufio"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Socket activation without systemd (docs/SPEC.md §8.1). chimeralink.socket
// makes systemd listen on 127.0.0.1:<ui port>. When systemd starts chimeralink.service it
// passes the listening socket as fd 3 with LISTEN_FDS=1, LISTEN_FDNAMES=chimeralink-ui and
// LISTEN_PID=<the service's own PID>, and it keeps its own copy while the service
// stops, crashes or restarts. These tests play systemd's part on a real Linux kernel:
// the test process binds the port and starts the test binary itself as the "service"
// (startActivated), to check the env/fd contract the core relies on:
//
//   - the service finds the socket at fd 3 (or by its name) and net.FileListener turns
//     it into a working *net.TCPListener on the same address;
//   - LISTEN_PID is the service's own PID (systemd sets it between fork and exec; here a
//     shell exports $$ and execs the program, which keeps the PID);
//   - once the service has unset LISTEN_* and made the passed fds close-on-exec, the
//     programs it starts see neither;
//   - while no service runs, the port stays bound (nobody else can bind it) and a new
//     connection waits in the backlog until the next service accepts it.
//
// takeActivatedListener is a reference implementation of the core's side of socket
// activation (the core has its own, in internal/app). startActivated can start any program this way,
// e.g. a real `chimeralink serve --headless`.

// Environment of the helper process (TestSocketActivatedChild).
const (
	sockActModeEnv  = "CHIMERALINK_SOCKACT_MODE"  // serve, report or inspect
	sockActServeEnv = "CHIMERALINK_SOCKACT_SERVE" // serve: connections to answer before exiting
	sockActOutEnv   = "CHIMERALINK_SOCKACT_OUT"   // report, inspect: file to write the JSON to
)

// listenEnv are the variables of the socket activation protocol (sd_listen_fds(3)).
var listenEnv = []string{"LISTEN_PID", "LISTEN_FDS", "LISTEN_FDNAMES"}

// activation describes how startActivated starts the "service".
type activation struct {
	files []*os.File // passed as fds 3, 4, …
	names string     // LISTEN_FDNAMES ("" = unset)
	pid   string     // LISTEN_PID ("" = the started program's own PID; else a number)
	fds   string     // LISTEN_FDS ("" = len(files))
	env   []string   // more KEY=VALUE entries
}

// startActivated starts argv the way systemd starts a socket-activated service (see
// above) and kills it at the end of the test if it still runs. Its output goes to the
// test log.
func startActivated(t *testing.T, a activation, argv ...string) *exec.Cmd {
	t.Helper()
	pid := "$$"
	if a.pid != "" {
		if _, err := strconv.Atoi(a.pid); err != nil {
			t.Fatalf("LISTEN_PID %q is not a number", a.pid)
		}
		pid = a.pid
	}
	cmd := exec.Command("/bin/sh", append([]string{"-c", `LISTEN_PID=` + pid + `; export LISTEN_PID; exec "$@"`, "sh"}, argv...)...)
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.Contains(listenEnv, k) || strings.HasPrefix(k, "CHIMERALINK_SOCKACT_")
	})
	fds := strconv.Itoa(len(a.files))
	if a.fds != "" {
		fds = a.fds
	}
	env = append(env, "LISTEN_FDS="+fds)
	if a.names != "" {
		env = append(env, "LISTEN_FDNAMES="+a.names)
	}
	cmd.Env = append(env, a.env...)
	cmd.ExtraFiles = a.files
	out := &lockedBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if t.Failed() {
			t.Logf("service %d output:\n%s", cmd.Process.Pid, out.String())
		}
	})
	return cmd
}

// lockedBuffer collects a child's output.
type lockedBuffer struct {
	mu sync.Mutex
	b  []byte
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.b = append(l.b, p...)
	return len(p), nil
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return string(l.b)
}

// helperArgs runs this test binary as the helper process.
func helperArgs() []string {
	return []string{os.Args[0], "-test.run=^TestSocketActivatedChild$", "-test.count=1"}
}

// takeActivatedListener is the reference implementation of the core's side of socket
// activation: when LISTEN_PID is this process and LISTEN_FDS ≥ 1, take the fd named
// chimeralink-ui in LISTEN_FDNAMES (fd 3 when no names are given) with net.FileListener and
// keep it only if it is a listening TCP socket on a loopback address. In every case
// LISTEN_PID, LISTEN_FDS and LISTEN_FDNAMES are unset and (when they are ours) the
// passed fds are made close-on-exec or closed, so programs started later inherit
// neither. why says why nothing was taken.
func takeActivatedListener() (ln *net.TCPListener, why string) {
	pid, fds, names := os.Getenv("LISTEN_PID"), os.Getenv("LISTEN_FDS"), os.Getenv("LISTEN_FDNAMES")
	for _, k := range listenEnv {
		_ = os.Unsetenv(k)
	}
	if pid == "" || pid != strconv.Itoa(os.Getpid()) {
		return nil, "LISTEN_PID is not this process" // the fds, if any, aren't ours: hands off
	}
	n, err := strconv.Atoi(fds)
	if err != nil || n < 1 {
		return nil, "no LISTEN_FDS"
	}
	n = min(n, 64) // a sane bound; systemd passes one here
	for fd := 3; fd < 3+n; fd++ {
		syscall.CloseOnExec(fd) // what sd_listen_fds does; harmless for fds not open
	}
	idx := 0
	if names != "" {
		if idx = slices.Index(strings.Split(names, ":"), uiSocketFDName); idx < 0 || idx >= n {
			return nil, "no fd named " + uiSocketFDName
		}
	}
	f := os.NewFile(uintptr(3+idx), uiSocketFDName)
	l, err := net.FileListener(f) // a close-on-exec duplicate
	_ = f.Close()
	if err != nil {
		return nil, "not a listener: " + err.Error()
	}
	tl, ok := l.(*net.TCPListener)
	if !ok {
		_ = l.Close()
		return nil, "not a TCP listener"
	}
	if ip := tl.Addr().(*net.TCPAddr).IP; !ip.IsLoopback() {
		_ = tl.Close()
		return nil, "not on a loopback address"
	}
	// FileListener accepts any TCP socket, a connected one too.
	listening := false
	if raw, err := tl.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			v, err := syscall.GetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_ACCEPTCONN)
			listening = err == nil && v == 1
		})
	}
	if !listening {
		_ = tl.Close()
		return nil, "not listening"
	}
	return tl, ""
}

// activationReport is what the helper reports.
type activationReport struct {
	PID      int    `json:"pid"`
	Taken    bool   `json:"taken"`
	Why      string `json:"why"`
	Addr     string `json:"addr"`
	EnvAfter string `json:"env_after"` // LISTEN_PID|LISTEN_FDS|LISTEN_FDNAMES after taking
	// What a program started by the service sees: its LISTEN_* and whether it holds
	// the listening socket (the service's fd 3 must not leak into xdg-open & co.).
	ChildEnv    string `json:"child_env"`
	ChildHasFD  bool   `json:"child_has_fd"`
	ChildFD3    string `json:"child_fd3"` // what fd 3 is in that program ("" = not open)
	Echo        string `json:"echo"`      // serve: the line the client sent
	ServeErrors string `json:"serve_errors,omitempty"`
}

// inspectReport is what the helper in inspect mode (a program started by the service)
// reports about itself.
type inspectReport struct {
	Env   string   `json:"env"`
	Links []string `json:"links"` // /proc/self/fd/* targets
	FD3   string   `json:"fd3"`
}

func listenEnvString() string {
	return os.Getenv("LISTEN_PID") + "|" + os.Getenv("LISTEN_FDS") + "|" + os.Getenv("LISTEN_FDNAMES")
}

// TestSocketActivatedChild is the helper process of the socket activation tests: the
// "service" (modes serve and report) and a program it starts (mode inspect). It does
// nothing in a normal test run.
func TestSocketActivatedChild(t *testing.T) {
	mode := os.Getenv(sockActModeEnv)
	switch mode {
	case "":
		t.Skip("helper process of the socket activation tests")
	case "inspect":
		rep := inspectReport{Env: listenEnvString()}
		entries, _ := os.ReadDir("/proc/self/fd")
		for _, e := range entries {
			if target, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil {
				rep.Links = append(rep.Links, target)
				if e.Name() == "3" {
					rep.FD3 = target
				}
			}
		}
		writeJSONFile(t, os.Getenv(sockActOutEnv), rep)
		return
	}

	rep := activationReport{PID: os.Getpid()}
	ln, why := takeActivatedListener()
	rep.Taken, rep.Why, rep.EnvAfter = ln != nil, why, listenEnvString()
	ino := ""
	if ln != nil {
		rep.Addr = ln.Addr().String()
		raw, err := ln.SyscallConn()
		if err != nil {
			t.Fatal(err)
		}
		_ = raw.Control(func(fd uintptr) {
			var st syscall.Stat_t
			if syscall.Fstat(int(fd), &st) == nil {
				ino = "socket:[" + strconv.FormatUint(st.Ino, 10) + "]"
			}
		})
	}
	// Start a program the way the core starts xdg-open or a browser.
	out := filepath.Join(t.TempDir(), "inspect.json")
	cmd := exec.Command(helperArgs()[0], helperArgs()[1:]...)
	cmd.Env = append(os.Environ(), sockActModeEnv+"=inspect", sockActOutEnv+"="+out)
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("inspect helper: %v\n%s", err, b)
	}
	var child inspectReport
	readJSONFile(t, out, &child)
	rep.ChildEnv, rep.ChildFD3 = child.Env, child.FD3
	rep.ChildHasFD = ino != "" && slices.Contains(child.Links, ino)

	switch mode {
	case "report":
		writeJSONFile(t, os.Getenv(sockActOutEnv), rep)
	case "serve":
		if ln == nil {
			t.Fatalf("serve: no listener (%s)", why)
		}
		n, _ := strconv.Atoi(os.Getenv(sockActServeEnv))
		for range max(n, 1) {
			c, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			_ = c.SetDeadline(time.Now().Add(20 * time.Second))
			line, err := bufio.NewReader(c).ReadString('\n')
			r := rep
			r.Echo = strings.TrimSuffix(line, "\n")
			if err != nil {
				r.ServeErrors = err.Error()
			}
			b, _ := json.Marshal(r)
			_, _ = c.Write(append(b, '\n'))
			_ = c.Close()
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v: %s", path, err, b)
	}
}

// systemdSocket is "systemd's" listening socket: a TCP listener on 127.0.0.1 and the
// file to pass. The test keeps both open (systemd keeps its copy) and never accepts.
func systemdSocket(t *testing.T) (*net.TCPListener, *os.File) {
	t.Helper()
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := l.(*net.TCPListener)
	f, err := ln.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = f.Close()
		_ = ln.Close()
	})
	return ln, f
}

// ask connects to addr, sends line and returns the service's report.
func ask(t *testing.T, addr, line string) activationReport {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write([]byte(line + "\n")); err != nil {
		t.Fatal(err)
	}
	return readReport(t, c)
}

func readReport(t *testing.T, c net.Conn) activationReport {
	t.Helper()
	b, err := bufio.NewReader(c).ReadBytes('\n')
	if err != nil {
		t.Fatalf("no answer from the service: %v (%q)", err, b)
	}
	var rep activationReport
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatalf("answer %q: %v", b, err)
	}
	return rep
}

// checkClean verifies that the service unset LISTEN_* and that the programs it starts
// get neither the variables nor the listening socket.
func checkClean(t *testing.T, rep activationReport) {
	t.Helper()
	if rep.EnvAfter != "||" || rep.ChildEnv != "||" {
		t.Errorf("LISTEN_* left behind: in the service %q, in its child %q", rep.EnvAfter, rep.ChildEnv)
	}
	if rep.ChildHasFD {
		t.Error("a program started by the service inherited the listening socket")
	}
	if strings.HasPrefix(rep.ChildFD3, "socket:") {
		t.Errorf("fd 3 of a program started by the service is %s", rep.ChildFD3)
	}
}

func requireShell(t *testing.T) {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
}

// TestSocketActivationHandOver: the service gets systemd's listening socket as fd 3
// and answers on systemd's address with it.
func TestSocketActivationHandOver(t *testing.T) {
	requireShell(t)
	ln, f := systemdSocket(t)
	cmd := startActivated(t, activation{files: []*os.File{f}, names: uiSocketFDName,
		env: []string{sockActModeEnv + "=serve", sockActServeEnv + "=1"}}, helperArgs()...)
	rep := ask(t, ln.Addr().String(), "hello")
	if !rep.Taken || rep.Addr != ln.Addr().String() || rep.Echo != "hello" {
		t.Fatalf("report = %+v, want the listener %s", rep, ln.Addr())
	}
	if rep.PID != cmd.Process.Pid {
		t.Errorf("service PID %d, started PID %d: LISTEN_PID wouldn't match", rep.PID, cmd.Process.Pid)
	}
	checkClean(t, rep)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("service: %v", err)
	}
}

// TestSocketActivationKeepsPortAcrossRestart: between a service's exit (or crash) and
// the next start, the port stays bound — nobody can bind it — and a connection made
// meanwhile waits in the backlog until the next service accepts it.
func TestSocketActivationKeepsPortAcrossRestart(t *testing.T) {
	requireShell(t)
	ln, f := systemdSocket(t)
	addr := ln.Addr().String()
	serve := activation{files: []*os.File{f}, names: uiSocketFDName, env: []string{sockActModeEnv + "=serve", sockActServeEnv + "=2"}}

	first := startActivated(t, serve, helperArgs()...)
	if rep := ask(t, addr, "one"); !rep.Taken || rep.PID != first.Process.Pid {
		t.Fatalf("first service: %+v", rep)
	}
	// It crashes.
	if err := first.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = first.Wait()

	// Nobody can take the port while no service runs.
	if l, err := net.Listen("tcp4", addr); err == nil {
		l.Close()
		t.Fatal("the port could be bound between two services")
	} else if !errors.Is(err, syscall.EADDRINUSE) {
		t.Fatalf("bind during the restart: %v", err)
	}
	// A client connects meanwhile: the kernel completes the handshake (backlog), and
	// the request waits.
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("connection during the restart: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write([]byte("queued\n")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // "RestartSec"

	second := startActivated(t, serve, helperArgs()...)
	rep := readReport(t, c)
	if !rep.Taken || rep.PID != second.Process.Pid || rep.Echo != "queued" || rep.Addr != addr {
		t.Fatalf("queued connection answered by %+v, want the second service %d", rep, second.Process.Pid)
	}
	if rep := ask(t, addr, "two"); rep.PID != second.Process.Pid {
		t.Fatalf("second service: %+v", rep)
	}
	if err := second.Wait(); err != nil {
		t.Fatalf("second service: %v", err)
	}
}

// TestSocketActivationChoosesFD: the socket named chimeralink-ui wins; without names, fd 3.
func TestSocketActivationChoosesFD(t *testing.T) {
	requireShell(t)
	other, otherFile := systemdSocket(t)
	ui, uiFile := systemdSocket(t)
	for _, tt := range []struct {
		name  string
		files []*os.File
		names string
		want  string // address taken ("" = none)
		why   string
	}{
		{"named second", []*os.File{otherFile, uiFile}, "other:chimeralink-ui", ui.Addr().String(), ""},
		{"named first", []*os.File{uiFile, otherFile}, "chimeralink-ui:other", ui.Addr().String(), ""},
		{"no names: fd 3", []*os.File{uiFile}, "", ui.Addr().String(), ""},
		{"no names: fd 3 of two", []*os.File{otherFile, uiFile}, "", other.Addr().String(), ""},
		{"no chimeralink-ui among the names", []*os.File{uiFile}, "other", "", "no fd named chimeralink-ui"},
		{"name past LISTEN_FDS", []*os.File{otherFile}, "other:chimeralink-ui", "", "no fd named chimeralink-ui"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rep := activationReportOf(t, activation{files: tt.files, names: tt.names})
			if rep.Taken != (tt.want != "") || rep.Addr != tt.want || rep.Why != tt.why {
				t.Fatalf("report = %+v, want %q %q", rep, tt.want, tt.why)
			}
			checkClean(t, rep)
		})
	}
}

// activationReportOf starts the helper in report mode and returns its report.
func activationReportOf(t *testing.T, a activation) activationReport {
	t.Helper()
	out := filepath.Join(t.TempDir(), "report.json")
	a.env = append(a.env, sockActModeEnv+"=report", sockActOutEnv+"="+out)
	cmd := startActivated(t, a, helperArgs()...)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("service: %v", err)
	}
	var rep activationReport
	readJSONFile(t, out, &rep)
	if rep.PID != cmd.Process.Pid {
		t.Fatalf("report from PID %d, started %d", rep.PID, cmd.Process.Pid)
	}
	return rep
}

// TestSocketActivationRefusals: what the core must not take (and binds a port itself
// instead): fds meant for another process, and sockets that aren't a listening TCP
// socket on a loopback address.
func TestSocketActivationRefusals(t *testing.T) {
	requireShell(t)
	ui, uiFile := systemdSocket(t)

	conn, err := net.Dial("tcp4", ui.Addr().String()) // a connected TCP socket
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	connFile, err := conn.(*net.TCPConn).File()
	if err != nil {
		t.Fatal(err)
	}
	defer connFile.Close()

	udp, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	udpFile, err := udp.(*net.UDPConn).File()
	if err != nil {
		t.Fatal(err)
	}
	defer udpFile.Close()

	wild, err := net.Listen("tcp4", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer wild.Close()
	wildFile, err := wild.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer wildFile.Close()

	unixLn, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
	if err != nil {
		t.Fatal(err)
	}
	defer unixLn.Close()
	unixFile, err := unixLn.(*net.UnixListener).File()
	if err != nil {
		t.Fatal(err)
	}
	defer unixFile.Close()

	for _, tt := range []struct {
		name string
		a    activation
		why  string
		ours bool // the fds were passed to this process: they must not leak into its children
	}{
		// Not ours: left alone (sd_listen_fds semantics), only the variables go.
		{"another process's LISTEN_PID", activation{files: []*os.File{uiFile}, names: uiSocketFDName, pid: "1"}, "LISTEN_PID is not this process", false},
		{"LISTEN_FDS=0", activation{files: []*os.File{uiFile}, names: uiSocketFDName, fds: "0"}, "no LISTEN_FDS", false},
		{"LISTEN_FDS not a number", activation{files: []*os.File{uiFile}, names: uiSocketFDName, fds: "x"}, "no LISTEN_FDS", false},
		// Ours but unusable: closed.
		{"UDP socket", activation{files: []*os.File{udpFile}, names: uiSocketFDName}, "not a listener: ", true},
		{"wildcard address", activation{files: []*os.File{wildFile}, names: uiSocketFDName}, "not on a loopback address", true},
		{"unix socket", activation{files: []*os.File{unixFile}, names: uiSocketFDName}, "not a TCP listener", true},
		{"connected TCP socket", activation{files: []*os.File{connFile}, names: uiSocketFDName}, "not listening", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			rep := activationReportOf(t, tt.a)
			if rep.Taken || !strings.HasPrefix(rep.Why, tt.why) {
				t.Fatalf("report = %+v, want refused: %s", rep, tt.why)
			}
			if rep.EnvAfter != "||" || rep.ChildEnv != "||" {
				t.Errorf("LISTEN_* left behind: %q / %q", rep.EnvAfter, rep.ChildEnv)
			}
			if tt.ours && strings.HasPrefix(rep.ChildFD3, "socket:") {
				t.Errorf("the refused socket leaked into a child: fd 3 = %s", rep.ChildFD3)
			}
		})
	}
}
