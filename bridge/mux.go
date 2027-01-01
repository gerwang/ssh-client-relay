package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// This file speaks the multiplexing protocol of an OpenSSH ControlMaster
// (PROTOCOL.mux in the OpenSSH source).
//
// It deliberately does not use the protocol's proxy mode ("ssh -O proxy"). In
// that mode OpenSSH up to at least 10.6 keeps a channel whose opening was
// refused, and aborts the whole master when the proxy client disconnects. One
// refused connection would therefore end the shared login.
const (
	muxHello         = 0x00000001
	muxNewStdioFwd   = 0x10000008
	muxDenied        = 0x80000002
	muxFailure       = 0x80000003
	muxSessionOpened = 0x80000006

	muxVersion        = 4
	muxPortUnixSocket = 0xfffffffe // the host field holds a socket path
	muxTimeout        = 5 * time.Second
)

// login is a live OpenSSH ControlMaster on the relay, and the ssh program that
// opens sessions over it.
type login struct {
	name       string
	socket     string
	sshProgram string
}

// dial connects to the ControlMaster. It can only reach a running one and
// never starts a new login.
func (target login) dial() (*net.UnixConn, error) {
	conn, err := net.DialTimeout("unix", target.socket, muxTimeout)
	if err != nil {
		return nil, fmt.Errorf("no live login to %s on the relay; log in to it there once, then retry (%w)", target.name, err)
	}
	mux := conn.(*net.UnixConn)
	mux.SetDeadline(time.Now().Add(muxTimeout))
	hello := ssh.Marshal(struct{ Type, Version uint32 }{muxHello, muxVersion})
	err = writeMuxPacket(mux, hello)
	var reply []byte
	if err == nil {
		reply, err = readMuxPacket(mux)
	}
	if err == nil && (len(reply) < 8 || string(reply[:8]) != string(hello)) {
		err = errors.New("unsupported multiplexing protocol")
	}
	if err != nil {
		mux.Close()
		return nil, fmt.Errorf("the login to %s on the relay does not respond: %w", target.name, err)
	}
	mux.SetDeadline(time.Time{})
	return mux, nil
}

func (target login) check() error {
	mux, err := target.dial()
	if err == nil {
		mux.Close()
	}
	return err
}

// errRefused means that the target itself refused the connection.
var errRefused = errors.New("the target refused the connection")

// forward is one TCP or Unix socket connection made by the target.
type forward struct {
	mux net.Conn // the connection ends when this closes
	in  *os.File // data to the target
	out *os.File // data from the target
}

// drain waits until the ControlMaster has read everything written to in.
func (f *forward) drain(deadline time.Time) {
	raw, err := f.in.SyscallConn()
	if err != nil {
		return
	}
	for time.Now().Before(deadline) {
		unread := 0
		err := raw.Control(func(fd uintptr) {
			unread, _ = unix.IoctlGetInt(int(fd), unix.TIOCINQ)
		})
		if err != nil || unread == 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (f *forward) Close() {
	f.in.Close()
	f.out.Close()
	f.mux.Close()
}

// openForward asks the ControlMaster to connect to host and port from the
// target, like "ssh -W". It returns when the target has answered, or when
// cancel is closed.
func (target login) openForward(host string, port uint32, cancel <-chan struct{}) (*forward, error) {
	mux, err := target.dial()
	if err != nil {
		return nil, err
	}
	answered := make(chan struct{})
	defer close(answered)
	go func() {
		select {
		case <-cancel:
			mux.Close()
		case <-answered:
		}
	}()

	// The master takes the far ends of two pipes as its input and output.
	farIn, in, err := os.Pipe()
	if err != nil {
		mux.Close()
		return nil, err
	}
	defer farIn.Close()
	out, farOut, err := os.Pipe()
	if err != nil {
		in.Close()
		mux.Close()
		return nil, err
	}
	defer farOut.Close()
	result := &forward{mux: mux, in: in, out: out}

	err = writeMuxPacket(mux, ssh.Marshal(struct {
		Type, Request  uint32
		Reserved, Host string
		Port           uint32
	}{muxNewStdioFwd, 1, "", host, port}))
	for _, file := range []*os.File{farIn, farOut} {
		if err == nil {
			_, _, err = mux.WriteMsgUnix([]byte{0}, unix.UnixRights(int(file.Fd())), nil)
		}
	}
	var reply []byte
	if err == nil {
		reply, err = readMuxPacket(mux)
	}
	if err == nil {
		switch kind := binary.BigEndian.Uint32(reply); kind {
		case muxSessionOpened:
			return result, nil
		case muxFailure, muxDenied:
			err = errRefused
		default:
			err = fmt.Errorf("unexpected multiplexing reply %#x", kind)
		}
	}
	result.Close()
	return nil, err
}

func writeMuxPacket(w io.Writer, body []byte) error {
	_, err := w.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body))), body...))
	return err
}

func readMuxPacket(r io.Reader) ([]byte, error) {
	var size [4]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(size[:])
	if length < 4 || length > 256*1024 {
		return nil, fmt.Errorf("invalid multiplexing packet length %d", length)
	}
	body := make([]byte, length)
	_, err := io.ReadFull(r, body)
	return body, err
}
