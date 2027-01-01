package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
)

// pty is a terminal on the relay. ssh copies its size and modes to the target.
type pty struct {
	term string
	near *os.File
	far  *os.File

	mu     sync.Mutex
	closed bool
}

type windowSize struct{ Columns, Rows, Width, Height uint32 }

func openPty(payload []byte) (*pty, error) {
	var request struct {
		Term                         string
		Columns, Rows, Width, Height uint32
		Modes                        string
	}
	if err := ssh.Unmarshal(payload, &request); err != nil {
		return nil, err
	}
	if strings.ContainsRune(request.Term, 0) {
		return nil, fmt.Errorf("invalid terminal name")
	}
	near, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return nil, err
	}
	terminal := &pty{term: request.Term, near: near}
	number := 0
	err = terminal.control(func(fd int) (err error) {
		if err = unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err == nil {
			number, err = unix.IoctlGetInt(fd, unix.TIOCGPTN)
		}
		return err
	})
	if err == nil {
		terminal.far, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", number), os.O_RDWR|unix.O_NOCTTY, 0)
	}
	if err == nil {
		err = terminal.setSize(windowSize{request.Columns, request.Rows, request.Width, request.Height})
	}
	if err == nil {
		err = terminal.control(func(fd int) error {
			modes, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			if err != nil {
				return err
			}
			applyModes(modes, []byte(request.Modes))
			return unix.IoctlSetTermios(fd, unix.TCSETS, modes)
		})
	}
	if err != nil {
		terminal.Close()
		return nil, err
	}
	return terminal, nil
}

func (terminal *pty) Close() {
	terminal.mu.Lock()
	defer terminal.mu.Unlock()
	if terminal.closed {
		return
	}
	terminal.closed = true
	terminal.near.Close()
	if terminal.far != nil {
		terminal.far.Close()
	}
}

// control keeps the file in nonblocking mode, unlike File.Fd. A blocked read
// could otherwise not be interrupted by Close.
func (terminal *pty) control(call func(fd int) error) error {
	raw, err := terminal.near.SyscallConn()
	if err != nil {
		return err
	}
	var result error
	if err := raw.Control(func(fd uintptr) { result = call(int(fd)) }); err != nil {
		return err
	}
	return result
}

func (terminal *pty) resize(payload []byte) error {
	var size windowSize
	if err := ssh.Unmarshal(payload, &size); err != nil {
		return err
	}
	return terminal.setSize(size)
}

func (terminal *pty) setSize(size windowSize) error {
	return terminal.control(func(fd int) error {
		return unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{
			Row: uint16(size.Rows), Col: uint16(size.Columns),
			Xpixel: uint16(size.Width), Ypixel: uint16(size.Height),
		})
	})
}

func (terminal *pty) waitRaw(stop <-chan struct{}) {
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); {
		raw := false
		err := terminal.control(func(fd int) error {
			modes, err := unix.IoctlGetTermios(fd, unix.TCGETS)
			raw = err == nil && modes.Lflag&unix.ICANON == 0
			return err
		})
		if raw || err != nil {
			return
		}
		select {
		case <-stop:
			return
		case <-time.After(2 * time.Millisecond):
		}
	}
}

// Terminal mode numbers of RFC 4254, section 8, and RFC 8160.
var (
	controlModes = map[byte]int{
		1: unix.VINTR, 2: unix.VQUIT, 3: unix.VERASE, 4: unix.VKILL, 5: unix.VEOF,
		6: unix.VEOL, 7: unix.VEOL2, 8: unix.VSTART, 9: unix.VSTOP, 10: unix.VSUSP,
		12: unix.VREPRINT, 13: unix.VWERASE, 14: unix.VLNEXT, 18: unix.VDISCARD,
	}
	inputModes = map[byte]uint32{
		30: unix.IGNPAR, 31: unix.PARMRK, 32: unix.INPCK, 33: unix.ISTRIP,
		34: unix.INLCR, 35: unix.IGNCR, 36: unix.ICRNL, 37: unix.IUCLC,
		38: unix.IXON, 39: unix.IXANY, 40: unix.IXOFF, 41: unix.IMAXBEL, 42: unix.IUTF8,
	}
	localModes = map[byte]uint32{
		50: unix.ISIG, 51: unix.ICANON, 52: unix.XCASE, 53: unix.ECHO,
		54: unix.ECHOE, 55: unix.ECHOK, 56: unix.ECHONL, 57: unix.NOFLSH,
		58: unix.TOSTOP, 59: unix.IEXTEN, 60: unix.ECHOCTL, 61: unix.ECHOKE, 62: unix.PENDIN,
	}
	outputModes = map[byte]uint32{
		70: unix.OPOST, 71: unix.OLCUC, 72: unix.ONLCR, 73: unix.OCRNL,
		74: unix.ONOCR, 75: unix.ONLRET,
	}
)

func applyModes(modes *unix.Termios, encoded []byte) {
	// Opcodes from 160 on have no defined argument and end the list, as 0 does.
	for len(encoded) >= 5 && encoded[0] != 0 && encoded[0] < 160 {
		code, value := encoded[0], binary.BigEndian.Uint32(encoded[1:5])
		encoded = encoded[5:]
		if index, ok := controlModes[code]; ok {
			if value == 255 { // disabled
				value = 0
			}
			modes.Cc[index] = uint8(value)
		}
		for _, group := range []struct {
			flags *uint32
			bits  uint32
		}{
			{&modes.Iflag, inputModes[code]},
			{&modes.Lflag, localModes[code]},
			{&modes.Oflag, outputModes[code]},
		} {
			if value != 0 {
				*group.flags |= group.bits
			} else {
				*group.flags &^= group.bits
			}
		}
	}
}
