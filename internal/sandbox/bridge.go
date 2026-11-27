package sandbox

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"syscall"
)

// needsBridge is true where the sandbox gives a command a network of its
// own, so that this machine's loopback address, and with it the proxy for
// "network: hosts", is out of its reach.
var needsBridge = runtime.GOOS == "linux"

// bridgeArgv returns the start of the command line that runs argv behind a
// bridge to the proxy: this program, started again inside the sandbox. It
// is a variable so that tests, whose program is not uta, can stand in.
var bridgeArgv = func(port int, socket string) ([]string, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("sandbox: cannot find this program to start the bridge to the proxy: %w", err)
	}
	return []string{exe, "sandbox", "bridge", strconv.Itoa(port), socket, "--"}, nil
}

// Bridge runs a command behind a bridge to the proxy for "network: hosts".
// It is what `uta sandbox bridge` does, inside the sandbox.
//
// A sandbox with a network of its own cannot reach the proxy on this
// machine's loopback address. What it shares with the machine is files, and
// the proxy also listens on a socket that is one. Bridge listens on the
// sandbox's own loopback address, on the port the command was told, passes
// every connection on to the socket, and runs the command. It exits with
// the command's exit code.
//
// args are: the port, the socket, "--", the command.
func Bridge(args []string, stderr io.Writer) int {
	if len(args) < 4 || args[2] != "--" {
		fmt.Fprintln(stderr, "uta sandbox bridge: this is started by uta, inside the sandbox, as: bridge <port> <socket> -- <command>")
		return 2
	}
	port, socket, argv := args[0], args[1], args[3:]
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		fmt.Fprintf(stderr, "uta sandbox: the bridge to the proxy cannot listen: %v\n", err)
		return 126
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go pass(conn, socket)
		}
	}()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprintf(stderr, "uta sandbox: %v\n", err)
		return 127
	}
	// What is sent to the bridge is meant for the command.
	signals := make(chan os.Signal, 4)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		for sig := range signals {
			cmd.Process.Signal(sig)
		}
	}()
	err = cmd.Wait()
	signal.Stop(signals)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		if code := exit.ExitCode(); code >= 0 {
			return code
		}
		// Ended by a signal: what a shell would report.
		if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			return 128 + int(status.Signal())
		}
	}
	return 1
}

// pass connects one connection to the proxy's socket and copies both ways.
func pass(conn net.Conn, socket string) {
	defer conn.Close()
	upstream, err := net.Dial("unix", socket)
	if err != nil {
		return
	}
	defer upstream.Close()
	done := make(chan struct{}, 2)
	go func() { io.Copy(upstream, conn); closeWrite(upstream); done <- struct{}{} }()
	go func() { io.Copy(conn, upstream); closeWrite(conn); done <- struct{}{} }()
	<-done
	<-done
}
