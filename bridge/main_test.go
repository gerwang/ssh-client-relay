package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"os"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

func TestSessionRequest(t *testing.T) {
	subsystem := func(name string) []byte {
		return ssh.Marshal(struct{ Name string }{name})
	}
	for _, test := range []struct {
		name      string
		req       ssh.Request
		want      bool // without --allow
		wantShell bool // with --allow shell
	}{
		{"exec", ssh.Request{Type: "exec"}, true, true},
		{"sftp", ssh.Request{Type: "subsystem", Payload: subsystem("sftp")}, true, true},
		{"other subsystem", ssh.Request{Type: "subsystem", Payload: subsystem("netconf")}, false, false},
		{"malformed subsystem", ssh.Request{Type: "subsystem", Payload: []byte("sftp")}, false, false},
		{"interactive shell", ssh.Request{Type: "shell"}, false, true},
		{"terminal", ssh.Request{Type: "pty-req"}, false, true},
		{"window change", ssh.Request{Type: "window-change"}, false, true},
		{"signal", ssh.Request{Type: "signal"}, false, false},
		{"environment", ssh.Request{Type: "env"}, false, true},
		{"X11 forwarding", ssh.Request{Type: "x11-req"}, false, false},
		{"agent forwarding", ssh.Request{Type: "auth-agent-req@openssh.com"}, false, false},
		{"exit status from client", ssh.Request{Type: "exit-status"}, false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := (policy{tcp: true}).sessionRequest(&test.req); got != test.want {
				t.Errorf("without shell: got %t, want %t", got, test.want)
			}
			if got := (policy{shell: true}).sessionRequest(&test.req); got != test.wantShell {
				t.Errorf("with shell: got %t, want %t", got, test.wantShell)
			}
		})
	}
}

func TestParseArgs(t *testing.T) {
	for _, test := range []struct {
		args  string
		want  policy
		valid bool
	}{
		{"compute", policy{}, true},
		{"--allow shell compute", policy{shell: true}, true},
		{"--allow shell,tcp compute", policy{shell: true, tcp: true}, true},
		{"--allow remote compute", policy{}, false},
		{"--allow shell", policy{}, false},
		{"--allow shell -oProxyCommand=x", policy{}, false},
		{"-oProxyCommand=x", policy{}, false},
		{"compute extra", policy{}, false},
		{"", policy{}, false},
	} {
		target, got, err := parseArgs(strings.Fields(test.args))
		if (err == nil) != test.valid || got != test.want || (test.valid && target != "compute") {
			t.Errorf("%q: got %q, %+v, %v", test.args, target, got, err)
		}
	}
}

func TestParseClientKeys(t *testing.T) {
	first := string(ssh.MarshalAuthorizedKey(newSigner(t).PublicKey()))
	second := string(ssh.MarshalAuthorizedKey(newSigner(t).PublicKey()))
	for _, test := range []struct {
		name, data string
		want       int // 0 means an error
	}{
		{"one", first, 1},
		{"two with comment and blank line", "# clients\n" + first + "\n" + second, 2},
		{"empty", "\n", 0},
		{"options", "restrict " + first, 0},
		{"trailing garbage line", first + "garbage\n", 0},
	} {
		keys, err := parseClientKeys([]byte(test.data))
		if len(keys) != test.want || (err == nil) != (test.want > 0) {
			t.Errorf("%s: got %d keys, %v", test.name, len(keys), err)
		}
	}
}

func TestDefaultPolicyRefusesShellAndTCP(t *testing.T) {
	client, master := startBridge(t, policy{}, "echo ran; exit 3")
	session := newSession(t, client)
	if err := session.RequestPty("xterm", 24, 80, nil); err == nil {
		t.Error("terminal was accepted")
	}
	if err := session.Shell(); err == nil {
		t.Error("shell was accepted")
	}
	if conn, err := client.Dial("tcp", "service.example:80"); err == nil {
		conn.Close()
		t.Error("TCP connection was accepted")
	}
	if len(master.forwards) != 0 {
		t.Error("the login received a TCP request")
	}
	output, err := newSession(t, client).Output("command")
	if exit, ok := err.(*ssh.ExitError); !ok || exit.ExitStatus() != 3 || string(output) != "ran\n" {
		t.Errorf("exec: got %q, %v", output, err)
	}
}

func TestSessionCommandLine(t *testing.T) {
	client, _ := startBridge(t, policy{shell: true}, `for arg; do printf '%s\n' "$arg"; done`)
	session := newSession(t, client)
	if err := session.Setenv("LANG", "C.UTF-8"); err != nil {
		t.Error(err)
	}
	if err := session.Setenv("LANG", "C -oProxyCommand=x"); err == nil {
		t.Error("unsafe environment value was accepted")
	}
	output, err := session.Output(`printf '%s' "a  b" -v`)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSuffix(string(output), "\n"), "\n")
	tail := []string{"-T", "--", "target", `printf '%s' "a  b" -v`}
	if !slices.Equal(args[max(0, len(args)-4):], tail) {
		t.Errorf("got arguments %q", args)
	}
	for _, want := range []string{"ControlMaster=no", "ProxyCommand=false", "BatchMode=yes", "SetEnv=LANG=C.UTF-8"} {
		if !slices.Contains(args, want) {
			t.Errorf("missing %s in %q", want, args)
		}
	}
}

func TestSessionStreams(t *testing.T) {
	client, _ := startBridge(t, policy{}, "echo error >&2; cat")
	session := newSession(t, client)
	sent := randomBytes(5 << 20)
	var output, errors bytes.Buffer
	session.Stdin, session.Stdout, session.Stderr = bytes.NewReader(sent), &output, &errors
	if err := session.Run("command"); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(output.Bytes(), sent) || errors.String() != "error\n" {
		t.Errorf("got %d bytes and stderr %q", output.Len(), errors.String())
	}
}

func TestInteractiveSession(t *testing.T) {
	client, _ := startBridge(t, policy{shell: true}, `
		echo "$TERM $(stty size)"
		stty -a | grep -o -- '-ixany\|erase = ^H'
		trap 'stty size' WINCH
		stty -icanon -echo
		while ! read -r line; do :; done
		echo "got $line"
		exit 7`)
	session := newSession(t, client)
	input, _ := session.StdinPipe()
	output, _ := session.StdoutPipe()
	modes := ssh.TerminalModes{ssh.VERASE: 8, ssh.IXANY: 0}
	if err := session.RequestPty("vt220", 31, 97, modes); err != nil {
		t.Fatal(err)
	}
	if err := session.Shell(); err != nil {
		t.Fatal(err)
	}
	var seen strings.Builder
	expect := func(text string) {
		t.Helper()
		buffer := make([]byte, 1024)
		for !strings.Contains(seen.String(), text) {
			n, err := output.Read(buffer)
			seen.Write(buffer[:n])
			if err != nil {
				t.Fatalf("no %q in %q", text, seen.String())
			}
		}
	}
	expect("vt220 31 97\r\n")
	expect("-ixany")
	expect("erase = ^H")
	time.Sleep(50 * time.Millisecond) // let the script install its trap
	if err := session.WindowChange(42, 120); err != nil {
		t.Error(err)
	}
	expect("42 120")
	io.WriteString(input, "hello\n")
	expect("got hello")
	err := session.Wait()
	if exit, ok := err.(*ssh.ExitError); !ok || exit.ExitStatus() != 7 {
		t.Errorf("got %v, want exit status 7", err)
	}
}

func TestClosingSessionEndsProcess(t *testing.T) {
	file := t.TempDir() + "/ended"
	client, _ := startBridge(t, policy{}, "trap 'echo >"+file+"; exit' TERM; echo ready; while :; do sleep 0.05; done")
	session := newSession(t, client)
	output, _ := session.StdoutPipe()
	if err := session.Start("command"); err != nil {
		t.Fatal(err)
	}
	io.ReadFull(output, make([]byte, 6))
	session.Close()
	for range 100 {
		if _, err := os.Stat(file); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Error("the ssh process still runs")
}

func TestForwardKeepsDataSentBeforeClose(t *testing.T) {
	client, master := startBridge(t, policy{tcp: true}, "")
	conn, err := client.Dial("tcp", "service.example:80")
	if err != nil {
		t.Fatal(err)
	}
	far := <-master.forwards
	if far.host != "service.example" || far.port != 80 {
		t.Errorf("got %s port %d", far.host, far.port)
	}
	// Smaller than one channel window, so that Close follows at once while
	// the slow target has read nothing.
	sent := randomBytes(1 << 20)
	if _, err := conn.Write(sent); err != nil {
		t.Fatal(err)
	}
	conn.Close()
	time.Sleep(200 * time.Millisecond)
	// A real ControlMaster stops reading when the bridge closes its request.
	got := make([]byte, len(sent))
	n, _ := io.ReadFull(far.in, got)
	// Collected connections are closed, which means "the target has closed".
	runtime.KeepAlive(far)
	if !bytes.Equal(got[:n], sent) {
		t.Errorf("target received %d of %d bytes", n, len(sent))
	}
}

func TestForwardTargetClosesFirst(t *testing.T) {
	client, master := startBridge(t, policy{}, "")
	conn, err := client.Dial("unix", "/run/service.sock")
	if err != nil {
		t.Fatal(err)
	}
	far := <-master.forwards
	if far.host != "/run/service.sock" || far.port != muxPortUnixSocket {
		t.Errorf("got %s port %d", far.host, far.port)
	}
	sent := randomBytes(3 << 20)
	go func() {
		far.out.Write(sent)
		far.close()
	}()
	got, err := io.ReadAll(conn)
	if err != nil || !bytes.Equal(got, sent) {
		t.Errorf("received %d of %d bytes, %v", len(got), len(sent), err)
	}
}

func TestRefusedForward(t *testing.T) {
	client, _ := startBridge(t, policy{tcp: true}, "")
	conn, err := client.Dial("tcp", "refused.example:80")
	if err == nil {
		conn.Close()
		t.Fatal("connection was accepted")
	}
	if !strings.Contains(err.Error(), errRefused.Error()) {
		t.Errorf("got %v", err)
	}
}

func TestLoginEndsLater(t *testing.T) {
	client, master := startBridge(t, policy{tcp: true}, "echo ran")
	master.listener.Close()
	session := newSession(t, client)
	var errors bytes.Buffer
	session.Stderr = &errors
	err := session.Run("command")
	if exit, ok := err.(*ssh.ExitError); !ok || exit.ExitStatus() != 255 ||
		!strings.Contains(errors.String(), "no live login to target") {
		t.Errorf("got %v, %q", err, errors.String())
	}
	if _, err := client.Dial("tcp", "service.example:80"); err == nil ||
		!strings.Contains(err.Error(), "no live login to target") {
		t.Errorf("got %v", err)
	}
}

func TestGlobalRequestsStayOnBridge(t *testing.T) {
	client, _ := startBridge(t, policy{shell: true, tcp: true}, "")
	if listener, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		listener.Close()
		t.Error("remote forwarding was accepted")
	}
	if ok, _, err := client.SendRequest("keepalive@openssh.com", true, nil); !ok || err != nil {
		t.Errorf("keepalive: got %t, %v", ok, err)
	}
}

func TestRefuseExplainsReason(t *testing.T) {
	near, far := connPair(t)
	key := newSigner(t)
	config := newServerConfig(newSigner(t), []ssh.PublicKey{key.PublicKey()})
	go func() {
		refuse(far, config, errors.New("no live login"))
		far.Close()
	}()
	var banner string
	_, _, _, err := ssh.NewClientConn(near, "", &ssh.ClientConfig{
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		BannerCallback:  func(message string) error { banner = message; return nil },
	})
	if err == nil {
		t.Error("connection without a target was accepted")
	}
	if banner != "ssh-client-relay: no live login\n" {
		t.Errorf("got banner %q", banner)
	}
}

// fakeMaster answers the multiplexing requests of the bridge.
type fakeMaster struct {
	listener net.Listener
	forwards chan *farForward
}

type farForward struct {
	host    string
	port    uint32
	in, out *os.File
	mux     net.Conn
}

func (far *farForward) close() {
	far.in.Close()
	far.out.Close()
	far.mux.Close()
}

func (master *fakeMaster) serve(conn *net.UnixConn) {
	hello, err := readMuxPacket(conn)
	if err != nil {
		return
	}
	writeMuxPacket(conn, hello)
	packet, err := readMuxPacket(conn)
	if err != nil {
		conn.Close()
		return
	}
	var request struct {
		Type, Request  uint32
		Reserved, Host string
		Port           uint32
	}
	if err := ssh.Unmarshal(packet, &request); err != nil || request.Type != muxNewStdioFwd {
		conn.Close()
		return
	}
	var files []*os.File
	for range 2 {
		control := make([]byte, 64)
		_, n, _, _, err := conn.ReadMsgUnix(make([]byte, 1), control)
		if err != nil {
			return
		}
		messages, _ := unix.ParseSocketControlMessage(control[:n])
		fds, _ := unix.ParseUnixRights(&messages[0])
		files = append(files, os.NewFile(uintptr(fds[0]), "passed"))
	}
	if request.Host == "refused.example" {
		writeMuxPacket(conn, ssh.Marshal(struct {
			Type, Request uint32
			Message       string
		}{muxFailure, request.Request, "refused"}))
		return
	}
	master.forwards <- &farForward{request.Host, request.Port, files[0], files[1], conn}
	writeMuxPacket(conn, ssh.Marshal(struct{ Type, Request, Session uint32 }{muxSessionOpened, request.Request, 1}))
}

// startBridge connects a client to a bridge whose ssh program is the given
// shell script.
func startBridge(t *testing.T, allow policy, script string) (*ssh.Client, *fakeMaster) {
	t.Helper()
	directory := t.TempDir()
	target := login{name: "target", socket: directory + "/master", sshProgram: directory + "/ssh"}
	if err := os.WriteFile(target.sshProgram, []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", target.socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	master := &fakeMaster{listener: listener, forwards: make(chan *farForward, 10)}
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go master.serve(conn.(*net.UnixConn))
		}
	}()

	near, far := connPair(t)
	clientKey := newSigner(t)
	config := newServerConfig(newSigner(t), []ssh.PublicKey{newSigner(t).PublicKey(), clientKey.PublicKey()})
	go serve(far, config, target, allow)
	return newClient(t, near, clientKey), master
}

func newSession(t *testing.T, client *ssh.Client) *ssh.Session {
	t.Helper()
	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func randomBytes(size int) []byte {
	data := make([]byte, size)
	rand.Read(data)
	return data
}

func newClient(t *testing.T, conn net.Conn, key ssh.Signer) *ssh.Client {
	t.Helper()
	config := &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()}
	if key != nil {
		config.Auth = []ssh.AuthMethod{ssh.PublicKeys(key)}
	}
	client, channels, requests, err := ssh.NewClientConn(conn, "", config)
	if err != nil {
		t.Fatal(err)
	}
	result := ssh.NewClient(client, channels, requests)
	t.Cleanup(func() { result.Close() })
	return result
}

func newSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return signer
}

func connPair(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	near, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	far, err := listener.Accept()
	if err != nil {
		t.Fatal(err)
	}
	return near, far
}
