package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

const streamLocal = "direct-streamlocal@openssh.com"

var hostAlias = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func main() {
	log.SetPrefix("ssh-client-relay-stdio: ")
	log.SetFlags(0)
	if len(os.Args) != 2 || !hostAlias.MatchString(os.Args[1]) {
		log.Fatal("expected a configured SSH host alias")
	}
	if err := run(os.Args[1]); err != nil {
		log.Fatal(err)
	}
}

func run(target string) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	config, err := serverConfig(executable)
	if err != nil {
		return err
	}
	path, err := controlPath(target)
	if err != nil {
		return err
	}
	mux, err := net.DialTimeout("unix", path, 5*time.Second)
	if err != nil {
		return fmt.Errorf("target ControlMaster unavailable: %w", err)
	}
	defer mux.Close()
	if err := mux.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	conn, channels, requests, err := ssh.NewControlClientConn(mux)
	if err != nil {
		return fmt.Errorf("target ControlMaster rejected proxy mode: %w", err)
	}
	if err := mux.SetDeadline(time.Time{}); err != nil {
		return err
	}
	targetClient := ssh.NewClient(conn, channels, requests)
	defer targetClient.Close()

	front := stdioConn{in: os.Stdin, out: os.Stdout}
	return serve(front, config, targetClient)
}

func controlPath(target string) (string, error) {
	// -G prints the effective config without opening a connection.
	config, err := exec.Command("/usr/bin/ssh", "-G", target).Output()
	if err != nil {
		return "", fmt.Errorf("read SSH configuration: %w", err)
	}
	for _, line := range strings.Split(string(config), "\n") {
		if path, ok := strings.CutPrefix(line, "controlpath "); ok && filepath.IsAbs(path) {
			return path, nil
		}
	}
	return "", errors.New("target must have an absolute OpenSSH ControlPath")
}

func serverConfig(executable string) (*ssh.ServerConfig, error) {
	hostKey, err := os.ReadFile(executable + ".host-key")
	if err != nil {
		return nil, err
	}
	signer, err := ssh.ParsePrivateKey(hostKey)
	if err != nil {
		return nil, fmt.Errorf("parse bridge host key: %w", err)
	}
	authorized, err := os.ReadFile(executable + ".authorized-key")
	if err != nil {
		return nil, err
	}
	userKey, _, options, rest, err := ssh.ParseAuthorizedKey(authorized)
	if err != nil || len(options) != 0 || len(bytes.TrimSpace(rest)) != 0 {
		return nil, errors.New("expected one plain bridge client public key")
	}

	config := &ssh.ServerConfig{
		// ssh2's strict vendor check requires an OpenSSH identification
		// before it will use the streamlocal channel we implement.
		ServerVersion: "SSH-2.0-OpenSSH_9.9_ssh-client-relay",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if !bytes.Equal(userKey.Marshal(), key.Marshal()) {
				return nil, errors.New("unrecognized bridge client key")
			}
			return nil, nil
		},
	}
	config.AddHostKey(signer)
	return config, nil
}

func serve(front net.Conn, config *ssh.ServerConfig, target ssh.Conn) error {
	server, channels, requests, err := ssh.NewServerConn(front, config)
	if err != nil {
		return fmt.Errorf("bridge SSH handshake: %w", err)
	}
	defer server.Close()
	go func() {
		target.Wait()
		server.Close()
	}()
	go func() {
		for request := range requests {
			// Keepalive is local to the bridge. Global requests must not
			// change state on the shared Delta connection.
			request.Reply(request.Type == "keepalive@openssh.com", nil)
		}
	}()
	for channel := range channels {
		go forwardChannel(target, channel)
	}
	return nil
}

func forwardChannel(target ssh.Conn, request ssh.NewChannel) {
	kind := request.ChannelType()
	if kind != "session" && kind != streamLocal {
		request.Reject(ssh.UnknownChannelType, "unsupported bridge channel")
		return
	}
	backend, backendRequests, err := target.OpenChannel(kind, request.ExtraData())
	if err != nil {
		reason := ssh.ConnectionFailed
		var rejected *ssh.OpenChannelError
		if errors.As(err, &rejected) {
			reason = rejected.Reason
		}
		request.Reject(reason, "target rejected bridge channel")
		return
	}
	defer backend.Close()
	frontend, frontendRequests, err := request.Accept()
	if err != nil {
		return
	}
	defer frontend.Close()

	frontendDone := make(chan struct{})
	backendDone := make(chan struct{})
	go forwardRequests(frontendRequests, backend, frontendDone, func(req *ssh.Request) bool {
		return kind == "session" && sessionRequestAllowed(req)
	})
	go forwardRequests(backendRequests, frontend, backendDone, func(req *ssh.Request) bool {
		return req.Type == "exit-status" || req.Type == "exit-signal"
	})
	go copyDirection(backend, frontend)
	outputDone := make(chan struct{})
	go func() {
		defer close(outputDone)
		copyDirection(frontend, backend)
	}()
	select {
	case <-frontendDone:
	case <-backendDone:
		// Forward exit status and drain remaining output before sending CLOSE.
		<-outputDone
	}
}

func sessionRequestAllowed(request *ssh.Request) bool {
	switch request.Type {
	case "exec":
		return true
	case "subsystem":
		var subsystem struct{ Name string }
		return ssh.Unmarshal(request.Payload, &subsystem) == nil && subsystem.Name == "sftp"
	default:
		return false
	}
}

func forwardRequests(requests <-chan *ssh.Request, dest ssh.Channel, done chan<- struct{}, allowed func(*ssh.Request) bool) {
	defer close(done)
	for request := range requests {
		ok := false
		if allowed(request) {
			var err error
			ok, err = dest.SendRequest(request.Type, request.WantReply, request.Payload)
			ok = ok && err == nil
		}
		request.Reply(ok, nil)
	}
}

func copyDirection(dst, src ssh.Channel) {
	var streams sync.WaitGroup
	streams.Go(func() { io.Copy(dst.Stderr(), src.Stderr()) })
	io.Copy(dst, src)
	streams.Wait()
	dst.CloseWrite()
}

// SSH uses stdin/stdout from the already authenticated outer SSH session.
type stdioConn struct{ in, out *os.File }

func (c stdioConn) Read(p []byte) (int, error)        { return c.in.Read(p) }
func (c stdioConn) Write(p []byte) (int, error)       { return c.out.Write(p) }
func (c stdioConn) Close() error                      { return errors.Join(c.in.Close(), c.out.Close()) }
func (c stdioConn) LocalAddr() net.Addr               { return &net.UnixAddr{Name: "stdio", Net: "unix"} }
func (c stdioConn) RemoteAddr() net.Addr              { return c.LocalAddr() }
func (c stdioConn) SetReadDeadline(t time.Time) error { return c.in.SetReadDeadline(t) }
func (c stdioConn) SetWriteDeadline(t time.Time) error {
	return c.out.SetWriteDeadline(t)
}
func (c stdioConn) SetDeadline(t time.Time) error {
	return errors.Join(c.SetReadDeadline(t), c.SetWriteDeadline(t))
}
