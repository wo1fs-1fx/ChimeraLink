// Command fakesystemd plays systemd's part of socket activation for tests on machines
// without systemd (Docker): it listens where chimeralink.socket would and starts a program
// the way systemd starts chimeralink.service (docs/SPEC.md §8.1):
//
//	fakesystemd [-listen 127.0.0.1:47475] [-name chimeralink-ui] [-restart no|on-failure|always]
//	            [-restart-sec 3s] -- PROGRAM [ARGS...]
//
// The listening socket is fd 3 of PROGRAM, with LISTEN_FDS=1, LISTEN_FDNAMES=<name> and
// LISTEN_PID=<PROGRAM's own PID> (a shell exports $$ and execs PROGRAM, which keeps the
// PID). fakesystemd keeps its own copy of the socket for as long as it runs, like
// systemd: while PROGRAM is down (crashed, restarting) the port stays bound and new
// connections wait in the backlog. With -restart, PROGRAM is started again after
// -restart-sec when it exits (on-failure: only after a non-zero exit or a signal).
// SIGINT and SIGTERM are passed on to PROGRAM; fakesystemd exits when PROGRAM has
// exited and isn't restarted, with PROGRAM's exit status.
//
// It lives under testdata so that `go build ./...` and the product never include it.
// Build it explicitly, e.g.:
//
//	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /tmp/fakesystemd ./internal/platform/testdata/fakesystemd
package main

import (
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:47475", "TCP address to listen on (ListenStream=)")
	name := flag.String("name", "chimeralink-ui", "LISTEN_FDNAMES value (FileDescriptorName=); empty: unset")
	restart := flag.String("restart", "no", "restart PROGRAM when it exits: no, on-failure or always")
	restartSec := flag.Duration("restart-sec", 3*time.Second, "delay before a restart (RestartSec=)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: fakesystemd [flags] -- PROGRAM [ARGS...]")
		flag.PrintDefaults()
	}
	flag.Parse()
	argv := flag.Args()
	if len(argv) == 0 || (*restart != "no" && *restart != "on-failure" && *restart != "always") {
		flag.Usage()
		os.Exit(2)
	}

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakesystemd: %v\n", err)
		os.Exit(1)
	}
	sock, err := l.(*net.TCPListener).File()
	if err != nil {
		fmt.Fprintf(os.Stderr, "fakesystemd: %v\n", err)
		os.Exit(1)
	}
	logf("listening on %s", l.Addr())

	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	for {
		cmd := exec.Command("/bin/sh", append([]string{"-c", `LISTEN_PID=$$; export LISTEN_PID; exec "$@"`, "sh"}, argv...)...)
		env := []string{}
		for _, kv := range os.Environ() {
			if k, _, _ := strings.Cut(kv, "="); k != "LISTEN_PID" && k != "LISTEN_FDS" && k != "LISTEN_FDNAMES" {
				env = append(env, kv)
			}
		}
		env = append(env, "LISTEN_FDS=1")
		if *name != "" {
			env = append(env, "LISTEN_FDNAMES="+*name)
		}
		cmd.Env = env
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.ExtraFiles = []*os.File{sock}
		if err := cmd.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "fakesystemd: %v\n", err)
			os.Exit(1)
		}
		logf("started %s (pid %d)", argv[0], cmd.Process.Pid)
		done := make(chan error, 1)
		go func() { done <- cmd.Wait() }()
		stopping := false
		var werr error
	wait:
		for {
			select {
			case s := <-sigs:
				stopping = true
				logf("passing %v on to pid %d", s, cmd.Process.Pid)
				_ = cmd.Process.Signal(s)
			case werr = <-done:
				break wait
			}
		}
		code := 0
		var ee *exec.ExitError
		if errors.As(werr, &ee) {
			code = ee.ExitCode() // -1 for a signal
		} else if werr != nil {
			code = 1
		}
		logf("pid %d exited: %v", cmd.Process.Pid, describe(werr))
		failed := code != 0
		if stopping || *restart == "no" || (*restart == "on-failure" && !failed) {
			if code < 0 {
				code = 1
			}
			os.Exit(code)
		}
		logf("restarting in %v; %s stays bound meanwhile", *restartSec, l.Addr())
		select {
		case <-time.After(*restartSec):
		case s := <-sigs:
			logf("got %v while restarting; exiting", s)
			os.Exit(0)
		}
	}
}

func describe(err error) string {
	if err == nil {
		return "exit status 0"
	}
	return err.Error()
}

func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "fakesystemd: "+format+"\n", args...)
}
