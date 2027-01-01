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

const (
	sshProgram = "/usr/bin/ssh"

	streamLocal = "direct-streamlocal@openssh.com"
	directTCP   = "direct-tcpip"

	// How long buffered client data may take to reach the target after the
	// client has closed a channel.
	drainTimeout = 30 * time.Second
)

var hostAlias = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func main() {
	log.SetPrefix("ssh-client-relay-stdio: ")
	log.SetFlags(0)
	target, allow, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatal(err)
	}
	if err := run(target, allow); err != nil {
		log.Fatal(err)
	}
}

// policy lists what the bridge forwards beyond exec, SFTP and Unix sockets.
type policy struct {
	shell bool // interactive sessions: terminal, shell, environment
	tcp   bool // client-to-target TCP connections (-L, -D, -W)
}

func parseArgs(args []string) (string, policy, error) {
	var allow policy
	if len(args) == 3 && args[0] == "--allow" {
		for _, feature := range strings.Split(args[1], ",") {
			switch feature {
			case "shell":
				allow.shell = true
			case "tcp":
				allow.tcp = true
			default:
				return "", policy{}, fmt.Errorf("unknown --allow feature %q; expected shell or tcp", feature)
			}
		}
		args = args[2:]
	}
	if len(args) != 1 || !hostAlias.MatchString(args[0]) {
		return "", policy{}, errors.New("expected [--allow shell,tcp] and a configured SSH host alias")
	}
	return args[0], allow, nil
}

func run(target string, allow policy) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	config, err := serverConfig(executable)
	if err != nil {
		return err
	}
	front := stdioConn{in: os.Stdin, out: os.Stdout}
	held := login{name: target, sshProgram: sshProgram}
	if held.socket, err = controlPath(target); err == nil {
		err = held.check()
	}
	if err != nil {
		refuse(front, config, err)
		return err
	}
	return serve(front, config, held, allow)
}

// refuse tells the client why there is no session. OpenSSH discards the stderr
// of a ProxyCommand when ControlPersist is set, so the reason is sent as an
// authentication banner. Authentication then fails, which also keeps the client
// from holding a useless connection open.
func refuse(front net.Conn, config *ssh.ServerConfig, reason error) {
	config.BannerCallback = func(ssh.ConnMetadata) string {
		return "ssh-client-relay: " + reason.Error() + "\n"
	}
	config.PublicKeyCallback = func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
		return nil, reason
	}
	ssh.NewServerConn(front, config)
}

func controlPath(target string) (string, error) {
	// -G prints the effective config without opening a connection.
	config, err := exec.Command(sshProgram, "-G", target).Output()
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
	userKeys, err := parseClientKeys(authorized)
	if err != nil {
		return nil, err
	}
	return newServerConfig(signer, userKeys), nil
}

func newServerConfig(hostKey ssh.Signer, userKeys []ssh.PublicKey) *ssh.ServerConfig {
	config := &ssh.ServerConfig{
		// ssh2's strict vendor check requires an OpenSSH identification
		// before it will use the streamlocal channel we implement.
		ServerVersion: "SSH-2.0-OpenSSH_9.9_ssh-client-relay",
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			for _, userKey := range userKeys {
				if bytes.Equal(userKey.Marshal(), key.Marshal()) {
					return nil, nil
				}
			}
			return nil, errors.New("unrecognized bridge client key")
		},
	}
	config.AddHostKey(hostKey)
	return config
}

// parseClientKeys accepts one plain public key per line. Options are refused
// because the bridge would not enforce them.
func parseClientKeys(data []byte) ([]ssh.PublicKey, error) {
	var keys []ssh.PublicKey
	for _, line := range bytes.Split(data, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		key, _, options, _, err := ssh.ParseAuthorizedKey(line)
		if err != nil || len(options) != 0 {
			return nil, errors.New("expected plain bridge client public keys, one per line")
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, errors.New("no bridge client public key")
	}
	return keys, nil
}

func serve(front net.Conn, config *ssh.ServerConfig, target login, allow policy) error {
	server, channels, requests, err := ssh.NewServerConn(front, config)
	if err != nil {
		return fmt.Errorf("bridge SSH handshake: %w", err)
	}
	defer server.Close()
	go func() {
		for request := range requests {
			// Keepalive is local to the bridge. Global requests must not
			// change state on the shared target connection.
			request.Reply(request.Type == "keepalive@openssh.com", nil)
		}
	}()
	gone := make(chan struct{})
	var active sync.WaitGroup
	for channel := range channels {
		active.Go(func() { serveChannel(target, channel, allow, gone) })
	}
	close(gone)
	active.Wait()
	return nil
}

func serveChannel(target login, request ssh.NewChannel, allow policy, gone <-chan struct{}) {
	var host string
	var port uint32
	kind := request.ChannelType()
	switch {
	case kind == "session":
		channel, requests, err := request.Accept()
		if err == nil {
			serveSession(target, channel, requests, allow)
		}
		return
	case kind == streamLocal:
		var open struct {
			Path, Reserved string
			ReservedPort   uint32
		}
		if ssh.Unmarshal(request.ExtraData(), &open) != nil || open.Path == "" {
			request.Reject(ssh.ConnectionFailed, "malformed request")
			return
		}
		host, port = open.Path, muxPortUnixSocket
	case kind == directTCP && allow.tcp:
		var open struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if ssh.Unmarshal(request.ExtraData(), &open) != nil || open.Host == "" || open.Port > 65535 {
			request.Reject(ssh.ConnectionFailed, "malformed request")
			return
		}
		host, port = open.Host, open.Port
	default:
		request.Reject(ssh.UnknownChannelType, "unsupported bridge channel")
		return
	}

	connection, err := target.openForward(host, port, gone)
	if err != nil {
		request.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	defer connection.Close()
	channel, requests, err := request.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	relay(channel, requests, connection)
}

// relay copies data until the client or the target closes the connection. Each
// side may end its own direction first.
func relay(channel ssh.Channel, requests <-chan *ssh.Request, connection *forward) {
	done := func(work func()) <-chan struct{} {
		finished := make(chan struct{})
		go func() {
			defer close(finished)
			work()
		}()
		return finished
	}
	clientClosed := done(func() { ssh.DiscardRequests(requests) })
	// The ControlMaster closes this connection when the target has closed.
	targetClosed := done(func() { io.Copy(io.Discard, connection.mux) })
	inputDone := done(func() {
		io.Copy(connection.in, channel)
		// The ControlMaster drops what it has not read when the forward ends.
		connection.drain(time.Now().Add(drainTimeout))
		connection.in.Close()
	})
	outputDone := done(func() {
		io.Copy(channel, connection.out)
		channel.CloseWrite()
	})
	select {
	case <-clientClosed:
		// A client may close right after its last byte, so let buffered input
		// reach the target first. The limit covers a target that stopped
		// reading.
		select {
		case <-inputDone:
		case <-targetClosed:
		case <-time.After(drainTimeout):
		}
	case <-targetClosed:
		<-outputDone
	}
}

// sessionRequest never allows X11 or agent forwarding: both would let the
// target open channels towards the shared login.
func (allow policy) sessionRequest(request *ssh.Request) bool {
	switch request.Type {
	case "exec":
		return true
	case "subsystem":
		var subsystem struct{ Name string }
		return ssh.Unmarshal(request.Payload, &subsystem) == nil && subsystem.Name == "sftp"
	case "pty-req", "shell", "window-change", "env":
		return allow.shell
	default:
		return false
	}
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
