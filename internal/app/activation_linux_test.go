//go:build linux

package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Socket activation the way systemd does it: chimeralink.service starts with the listening socket
// of chimeralink.socket as descriptor 3 (and up), LISTEN_FDS, LISTEN_FDNAMES and LISTEN_PID
// set to the service's own pid. Here the test process plays systemd: it keeps its copy
// of each socket, starts a child with the copies as ExtraFiles through a small wrapper
// that sets LISTEN_PID to its own pid and execs the core (exec keeps the pid and the
// descriptors), and checks what the child core does with them.

// activationReport is what the child core reports once it has started.
type activationReport struct {
	PID         int      `json:"pid"`
	ListenPID   string   `json:"listen_pid"` // LISTEN_PID when the core started
	UIPort      int      `json:"ui_port"`
	Inherited   bool     `json:"inherited"`
	CoreEnv     []string `json:"core_env"`     // LISTEN_* left in the core's environment
	CoreSockets []uint64 `json:"core_sockets"` // inodes of the core's sockets
	ChildEnv    []string `json:"child_env"`    // LISTEN_* that a program the core starts sees
	ChildFDs    []string `json:"child_fds"`    // that program's descriptors from 3 ("3=socket:[123]")
	Error       string   `json:"error,omitempty"`
}

// listenVars returns the LISTEN_* variables of env.
func listenVars(env []string) []string {
	var out []string
	for _, kv := range env {
		if strings.HasPrefix(kv, "LISTEN_") {
			out = append(out, kv)
		}
	}
	return out
}

// openFDs lists this process's descriptors from 3 and what they are ("4=socket:[123]").
func openFDs() []string {
	entries, _ := os.ReadDir("/proc/self/fd")
	var out []string
	for _, d := range entries {
		n, err := strconv.Atoi(d.Name())
		if err != nil || n < 3 {
			continue
		}
		target, err := os.Readlink(filepath.Join("/proc/self/fd", d.Name()))
		if err != nil {
			continue // the directory being read
		}
		out = append(out, fmt.Sprintf("%d=%s", n, target))
	}
	return out
}

// socketInodes returns the inodes of the sockets among descriptors ("4=socket:[123]").
func socketInodes(fds []string) []uint64 {
	var out []uint64
	for _, fd := range fds {
		_, target, _ := strings.Cut(fd, "=")
		if s, ok := strings.CutPrefix(target, "socket:["); ok {
			if n, err := strconv.ParseUint(strings.TrimSuffix(s, "]"), 10, 64); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

// TestHelperActivationWrapper is the wrapper: it sets LISTEN_PID to its own pid (or
// to CHIMERALINK_SA_LISTEN_PID) and execs the core helper, the way systemd sets LISTEN_PID
// in the forked service process before exec.
func TestHelperActivationWrapper(t *testing.T) {
	if os.Getenv("CHIMERALINK_SA_WRAP") == "" {
		t.Skip("helper process only")
	}
	pid := cmpOr(os.Getenv("CHIMERALINK_SA_LISTEN_PID"), strconv.Itoa(os.Getpid()))
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "CHIMERALINK_SA_WRAP=") })
	env = append(env, "LISTEN_PID="+pid)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	err = syscall.Exec(exe, []string{exe, "-test.run=^TestHelperActivatedCore$", "-test.v"}, env)
	t.Fatalf("exec: %v", err)
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// TestHelperActivatedCore is the core that systemd starts: it reports what it got,
// what it keeps and what a program it starts sees, serves until it is asked to quit,
// and records how often it stopped chimeralink.socket.
func TestHelperActivatedCore(t *testing.T) {
	reportPath := os.Getenv("CHIMERALINK_SA_REPORT")
	if reportPath == "" {
		t.Skip("helper process only")
	}
	r := activationReport{PID: os.Getpid(), ListenPID: os.Getenv("LISTEN_PID")}
	writeReport := func() {
		data, _ := json.Marshal(r)
		tmp := reportPath + ".tmp"
		if err := os.WriteFile(tmp, data, 0o600); err == nil {
			_ = os.Rename(tmp, reportPath)
		}
	}
	e := newTestEnv(t, ModeHeadless, func(o *Options, _ *fakeSys) {
		o.ConfigDir = os.Getenv("CHIMERALINK_SA_DIR")
		if p, err := strconv.Atoi(os.Getenv("CHIMERALINK_SA_UIPORT")); err == nil {
			o.UIPort = p
		}
	})
	r.UIPort, r.Inherited = e.a.uiPort, e.a.uiInherited
	r.CoreEnv = listenVars(os.Environ())
	r.CoreSockets = socketInodes(openFDs())
	// A program the core starts gets the core's environment and only the descriptors
	// that are not close-on-exec (platform starts its helpers this way).
	out, err := exec.Command(os.Args[0], "-test.run=^TestHelperActivationChild$").Output()
	if err != nil {
		r.Error = fmt.Sprintf("child: %v", err)
	} else if line, ok := strings.CutPrefix(strings.TrimSpace(strings.Split(string(out), "\n")[0]), "child "); ok {
		var c struct{ Env, FDs []string }
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			r.Error = fmt.Sprintf("child said %q", out)
		}
		r.ChildEnv, r.ChildFDs = c.Env, c.FDs
	} else {
		r.Error = fmt.Sprintf("child said %q", out)
	}
	writeReport()

	select {
	case <-e.a.Done():
	case <-time.After(60 * time.Second):
		t.Error("never asked to quit")
	}
	_ = e.a.Close()
	e.sys.mu.Lock()
	stops := e.sys.socketStops
	e.sys.mu.Unlock()
	if err := os.WriteFile(os.Getenv("CHIMERALINK_SA_STOPS"), []byte(strconv.Itoa(stops)), 0o600); err != nil {
		t.Error(err)
	}
}

// TestHelperActivationChild is a program that the core starts: it prints its LISTEN_*
// variables and descriptors.
func TestHelperActivationChild(t *testing.T) {
	if os.Getenv("CHIMERALINK_SA_REPORT") == "" || os.Getenv("CHIMERALINK_SA_DIR") == "" {
		t.Skip("helper process only")
	}
	data, _ := json.Marshal(struct{ Env, FDs []string }{listenVars(os.Environ()), openFDs()})
	fmt.Printf("child %s\n", data)
}

// activatedCore is a child core started with passed descriptors.
type activatedCore struct {
	dir      string
	stops    string
	output   *syncBuffer
	report   activationReport
	waitExit func(d time.Duration) error // the core's exit status, or an error after d
}

// startActivatedCore starts the core helper through the wrapper with files as
// descriptors 3, 4, … and LISTEN_FDS = len(files); names "-" leaves LISTEN_FDNAMES out,
// listenPID "" lets the wrapper use its own pid, uiPort 0 leaves the UI port to the
// settings (AnyPort in the test environment).
func startActivatedCore(t *testing.T, files []*os.File, names, listenPID string, uiPort int) *activatedCore {
	t.Helper()
	dir := t.TempDir()
	c := &activatedCore{dir: filepath.Join(dir, "config"), stops: filepath.Join(dir, "stops"), output: &syncBuffer{}}
	report := filepath.Join(dir, "report.json")
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperActivationWrapper$", "-test.v")
	cmd.Env = append(os.Environ(), "CHIMERALINK_SA_WRAP=1", "LISTEN_FDS="+strconv.Itoa(len(files)),
		"CHIMERALINK_SA_DIR="+c.dir, "CHIMERALINK_SA_REPORT="+report, "CHIMERALINK_SA_STOPS="+c.stops)
	if names != "-" {
		cmd.Env = append(cmd.Env, "LISTEN_FDNAMES="+names)
	}
	if listenPID != "" {
		cmd.Env = append(cmd.Env, "CHIMERALINK_SA_LISTEN_PID="+listenPID)
	}
	if uiPort != 0 {
		cmd.Env = append(cmd.Env, "CHIMERALINK_SA_UIPORT="+strconv.Itoa(uiPort))
	}
	cmd.ExtraFiles = files
	cmd.Stdout, cmd.Stderr = c.output, c.output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-exited
	})
	deadline := time.Now().Add(20 * time.Second)
	for {
		if data, err := os.ReadFile(report); err == nil {
			if err := json.Unmarshal(data, &c.report); err != nil {
				t.Fatal(err)
			}
			break
		}
		select {
		case err := <-exited:
			exited <- err
			t.Fatalf("the core exited before it reported: %v\n%s", err, c.output)
		case <-time.After(20 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the core didn't report\n%s", c.output)
		}
	}
	if c.report.Error != "" {
		t.Fatalf("core: %s\n%s", c.report.Error, c.output)
	}
	c.waitExit = func(d time.Duration) error {
		select {
		case err := <-exited:
			exited <- err
			return err
		case <-time.After(d):
			return errors.New("still running")
		}
	}
	return c
}

// call sends a request with the core's token (from runtime.json) to 127.0.0.1:port.
func (c *activatedCore) call(t *testing.T, method string, port int, path string) (int, string) {
	t.Helper()
	info, err := ReadRuntime(c.dir)
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(method, fmt.Sprintf("http://127.0.0.1:%d%s", port, path), nil)
	req.Header.Set(tokenHeader, info.Token)
	hc := &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatalf("%s %s on port %d: %v", method, path, port, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body)
}

// quit asks the core to quit and returns how often it stopped chimeralink.socket.
func (c *activatedCore) quit(t *testing.T, port int) int {
	t.Helper()
	if status, body := c.call(t, "POST", port, "/api/local/quit"); status != 200 {
		t.Fatalf("quit = %d %s", status, body)
	}
	if err := c.waitExit(15 * time.Second); err != nil {
		t.Fatalf("the core after quit: %v\n%s", err, c.output)
	}
	data, err := os.ReadFile(c.stops)
	if err != nil {
		t.Fatalf("no record of the core's shutdown: %v\n%s", err, c.output)
	}
	n, _ := strconv.Atoi(string(data))
	return n
}

func (c *activatedCore) logText() string {
	data, _ := os.ReadFile(filepath.Join(c.dir, logFileName))
	return string(data)
}

// fileOf returns a copy of x's descriptor as an *os.File (for ExtraFiles) and its
// socket inode.
func fileOf(t *testing.T, x interface{ File() (*os.File, error) }) (*os.File, uint64) {
	t.Helper()
	f, err := x.File()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f, inodeOf(t, f)
}

// checkNothingLeaks fails if a program that the core started saw LISTEN_* variables or
// holds one of the passed sockets.
func checkNothingLeaks(t *testing.T, r activationReport, passed ...uint64) {
	t.Helper()
	if len(r.CoreEnv) > 0 || len(r.ChildEnv) > 0 {
		t.Errorf("LISTEN_* left: core %v, its child %v", r.CoreEnv, r.ChildEnv)
	}
	for _, ino := range socketInodes(r.ChildFDs) {
		if slices.Contains(passed, ino) {
			t.Errorf("a program the core started holds a passed socket (inode %d): %v", ino, r.ChildFDs)
		}
	}
}

// The service's start with chimeralink.socket's descriptor (the second of two here): the
// core serves on it and its port is the UI port; nothing of the protocol reaches the
// programs the core starts; a requested quit stops chimeralink.socket first; once the core
// has exited, systemd's copy of the socket still accepts connections (the port stays
// taken, connections wait for the next start).
func TestSocketActivationChildCore(t *testing.T) {
	systemd, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	otherFile, otherIno := fileOf(t, other.(*net.TCPListener))
	uiFile, uiIno := fileOf(t, systemd.(*net.TCPListener))
	port := systemd.Addr().(*net.TCPAddr).Port
	configured := freePort(t)

	c := startActivatedCore(t, []*os.File{otherFile, uiFile}, "metrics:chimeralink-ui", "", configured)
	r := c.report
	if r.ListenPID != strconv.Itoa(r.PID) {
		t.Fatalf("the wrapper set LISTEN_PID=%s, the core runs as %d", r.ListenPID, r.PID)
	}
	if !r.Inherited || r.UIPort != port {
		t.Fatalf("UI port %d (inherited %v), want systemd's %d\n%s\n%s", r.UIPort, r.Inherited, port, c.logText(), c.output)
	}
	if !slices.Contains(r.CoreSockets, uiIno) {
		t.Errorf("the core doesn't hold the UI socket %d: %v", uiIno, r.CoreSockets)
	}
	checkNothingLeaks(t, r, uiIno, otherIno)
	if info, err := ReadRuntime(c.dir); err != nil || info.UIPort != port || info.PID != r.PID {
		t.Errorf("runtime.json %+v %v", info, err)
	}
	if status, body := c.call(t, "GET", port, "/api/local/ping"); status != 200 {
		t.Fatalf("ping on systemd's socket = %d %s", status, body)
	}
	if log := c.logText(); !strings.Contains(log, "UI port "+strconv.Itoa(port)+" (socket of systemd's chimeralink.socket)") ||
		!strings.Contains(log, fmt.Sprintf("holds port %d, so ChimeraLink uses it instead of port %d", port, configured)) {
		t.Errorf("log:\n%s", log)
	}
	if stops := c.quit(t, port); stops != 1 {
		t.Errorf("chimeralink.socket stopped %d times on a requested quit, want 1", stops)
	}
	stillAccepts(t, systemd)
}

// Without LISTEN_FDNAMES the first descriptor is used.
func TestSocketActivationChildCoreWithoutNames(t *testing.T) {
	systemd, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer systemd.Close()
	f, ino := fileOf(t, systemd.(*net.TCPListener))
	port := systemd.Addr().(*net.TCPAddr).Port
	c := startActivatedCore(t, []*os.File{f}, "-", "", 0)
	if !c.report.Inherited || c.report.UIPort != port {
		t.Fatalf("UI port %d (inherited %v), want %d\n%s", c.report.UIPort, c.report.Inherited, port, c.logText())
	}
	checkNothingLeaks(t, c.report, ino)
	if status, body := c.call(t, "GET", port, "/api/local/ping"); status != 200 {
		t.Fatalf("ping = %d %s", status, body)
	}
	if strings.Contains(c.logText(), "holds port") {
		t.Errorf("logged a port difference without a configured port:\n%s", c.logText())
	}
	if stops := c.quit(t, port); stops != 1 {
		t.Errorf("stops %d", stops)
	}
	stillAccepts(t, systemd)
}

// A passed socket named chimeralink-ui that isn't a listening TCP socket on 127.0.0.1 is
// refused: the core closes its copy, binds a port of its own and doesn't stop
// chimeralink.socket when it quits; the variables are gone all the same. Descriptors
// passed to another process (LISTEN_PID) aren't touched, the variables still go.
func TestSocketActivationChildCoreRefuses(t *testing.T) {
	type passedFile struct {
		f   *os.File
		ino uint64
	}
	for name, setup := range map[string]func(t *testing.T) passedFile{
		"tcp on all addresses": func(t *testing.T) passedFile {
			ln, err := net.Listen("tcp4", "0.0.0.0:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			f, ino := fileOf(t, ln.(*net.TCPListener))
			return passedFile{f, ino}
		},
		"unix listener": func(t *testing.T) passedFile {
			ln, err := net.Listen("unix", "@chimeralink-test-"+randomHex(8)) // abstract: no file
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })
			f, ino := fileOf(t, ln.(*net.UnixListener))
			return passedFile{f, ino}
		},
		"udp": func(t *testing.T) passedFile {
			conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { conn.Close() })
			f, ino := fileOf(t, conn)
			return passedFile{f, ino}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := setup(t)
			c := startActivatedCore(t, []*os.File{p.f}, "chimeralink-ui", "", 0)
			r := c.report
			if r.Inherited || r.UIPort == 0 {
				t.Fatalf("UI port %d, inherited %v\n%s", r.UIPort, r.Inherited, c.logText())
			}
			if slices.Contains(r.CoreSockets, p.ino) {
				t.Errorf("the core kept the refused socket %d: %v", p.ino, r.CoreSockets)
			}
			checkNothingLeaks(t, r, p.ino)
			if !strings.Contains(c.logText(), "not using the socket that systemd passed") {
				t.Errorf("log:\n%s", c.logText())
			}
			if status, body := c.call(t, "GET", r.UIPort, "/api/local/ping"); status != 200 {
				t.Fatalf("ping on the core's own port = %d %s", status, body)
			}
			if stops := c.quit(t, r.UIPort); stops != 0 {
				t.Errorf("chimeralink.socket stopped %d times by a core that didn't use it", stops)
			}
		})
	}

	t.Run("for another process", func(t *testing.T) {
		systemd, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer systemd.Close()
		f, _ := fileOf(t, systemd.(*net.TCPListener))
		c := startActivatedCore(t, []*os.File{f}, "chimeralink-ui", strconv.Itoa(os.Getpid()), 0)
		r := c.report
		if r.Inherited || r.UIPort == systemd.Addr().(*net.TCPAddr).Port {
			t.Fatalf("UI port %d, inherited %v", r.UIPort, r.Inherited)
		}
		if len(r.CoreEnv) > 0 || len(r.ChildEnv) > 0 {
			t.Errorf("LISTEN_* left: core %v, its child %v", r.CoreEnv, r.ChildEnv)
		}
		if stops := c.quit(t, r.UIPort); stops != 0 {
			t.Errorf("stops %d", stops)
		}
	})
}
