package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/crypto/ssh"
)

// Only plain names and values can be written into an ssh option without
// quoting. That covers locale and terminal variables.
var (
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	envValue = regexp.MustCompile(`^[A-Za-z0-9_.,:/@+=-]*$`)
)

type sessionStart struct {
	args    []string // ssh arguments before the target
	command []string // remote command, if any
}

// serveSession runs one client session as an ssh process that shares the held
// login.
func serveSession(target login, channel ssh.Channel, requests <-chan *ssh.Request, allow policy) {
	defer channel.Close()
	var terminal *pty
	var environment []string
	var started bool
	stop := make(chan struct{})
	var running sync.WaitGroup
	defer running.Wait()
	defer close(stop)

	for request := range requests {
		ok := false
		if allow.sessionRequest(request) {
			switch request.Type {
			case "env":
				var variable struct{ Name, Value string }
				if !started && ssh.Unmarshal(request.Payload, &variable) == nil &&
					envName.MatchString(variable.Name) && envValue.MatchString(variable.Value) {
					environment = append(environment, variable.Name+"="+variable.Value)
					ok = true
				}
			case "pty-req":
				if !started && terminal == nil {
					var err error
					terminal, err = openPty(request.Payload)
					ok = err == nil
					if terminal != nil {
						defer terminal.Close()
					}
				}
			case "window-change":
				ok = terminal != nil && terminal.resize(request.Payload) == nil
			default:
				if started {
					break
				}
				start, err := parseStart(request)
				if err != nil {
					break
				}
				started, ok = true, true
				// The reply must precede output and exit status.
				request.Reply(true, nil)
				request.WantReply = false
				running.Go(func() {
					status := runSession(target, channel, start, terminal, environment, stop)
					channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(status)}))
					// The client answers with its own close, which ends the
					// request loop.
					channel.Close()
				})
			}
		}
		if request.WantReply {
			request.Reply(ok, nil)
		}
	}
}

func parseStart(request *ssh.Request) (sessionStart, error) {
	var value struct{ Value string }
	switch request.Type {
	case "shell":
		return sessionStart{}, nil
	case "exec":
		err := ssh.Unmarshal(request.Payload, &value)
		return sessionStart{command: []string{value.Value}}, err
	case "subsystem":
		err := ssh.Unmarshal(request.Payload, &value)
		return sessionStart{args: []string{"-s"}, command: []string{value.Value}}, err
	}
	return sessionStart{}, errors.New("not a session start")
}

// runSession returns the exit status for the client. Like ssh itself it uses
// 255 for a failed connection and for a command that was ended by a signal.
func runSession(target login, channel ssh.Channel, start sessionStart, terminal *pty, environment []string, stop <-chan struct{}) int {
	fail := func(err error) int {
		fmt.Fprintf(channel.Stderr(), "ssh-client-relay: %v\r\n", err)
		return 255
	}
	if err := target.check(); err != nil {
		return fail(err)
	}

	args := []string{
		"-S", target.socket, "-x", "-a", "-e", "none",
		// Use the held login or fail. Without these, ssh would try to log in
		// again, which could ask the user for a second factor.
		"-o", "ControlMaster=no", "-o", "ProxyCommand=false", "-o", "BatchMode=yes",
		"-o", "ClearAllForwardings=yes", "-o", "RemoteCommand=none",
		"-o", "PermitLocalCommand=no", "-o", "LogLevel=ERROR",
	}
	if len(environment) > 0 {
		args = append(args, "-o", "SetEnv="+strings.Join(environment, " "))
	}
	if terminal != nil {
		args = append(args, "-tt")
	} else {
		args = append(args, "-T")
	}
	args = append(args, start.args...)
	args = append(args, "--", target.name)
	cmd := exec.Command(target.sshProgram, append(args, start.command...)...)
	// The process must not outlive the bridge.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGTERM}

	// ssh hands its standard streams to the ControlMaster, which may still
	// write after ssh has exited. So read them until they end.
	var nearFiles, farFiles []*os.File
	closeAll := func(files []*os.File) {
		for _, file := range files {
			file.Close()
		}
	}
	defer func() { closeAll(nearFiles) }()
	pipe := func() (*os.File, *os.File) {
		r, w, err := os.Pipe()
		if err != nil {
			return nil, nil
		}
		return r, w
	}
	var input io.WriteCloser
	var output io.Reader
	errOut, farErr := pipe()
	if errOut == nil {
		return fail(errors.New("out of file descriptors"))
	}
	nearFiles, farFiles = append(nearFiles, errOut), append(farFiles, farErr)
	cmd.Stderr = farErr
	if terminal != nil {
		cmd.Stdin, cmd.Stdout = terminal.far, terminal.far
		// With a controlling terminal the kernel tells ssh about size changes.
		cmd.SysProcAttr.Setctty = true
		cmd.Env = append(os.Environ(), "TERM="+terminal.term)
		farFiles = append(farFiles, terminal.far)
		output = terminal.near
	} else {
		farIn, in := pipe()
		out, farOut := pipe()
		if farIn == nil || out == nil {
			closeAll(farFiles)
			return fail(errors.New("out of file descriptors"))
		}
		nearFiles, farFiles = append(nearFiles, in, out), append(farFiles, farIn, farOut)
		cmd.Stdin, cmd.Stdout = farIn, farOut
		input, output = in, out
	}
	err := cmd.Start()
	closeAll(farFiles)
	if err != nil {
		return fail(err)
	}

	go func() {
		if terminal != nil {
			// Input must wait until ssh has put the terminal into raw mode.
			// Otherwise this terminal would echo and interpret it. The end of
			// input is not passed on: a terminal has no such state.
			terminal.waitRaw(stop)
			io.Copy(terminal.near, channel)
			return
		}
		io.Copy(input, channel)
		input.Close()
	}()
	var outputs sync.WaitGroup
	outputs.Go(func() { io.Copy(channel, output) })
	outputs.Go(func() { io.Copy(channel.Stderr(), errOut) })

	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-stop:
			cmd.Process.Signal(syscall.SIGTERM)
			closeAll(nearFiles) // nobody reads the output any more
		case <-finished:
		}
	}()
	err = cmd.Wait()
	outputs.Wait()
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit) && exit.ExitCode() >= 0:
		return exit.ExitCode()
	}
	return 255
}
