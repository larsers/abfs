// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package login

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"
)

// maxAddressSize is more than browsers and login services use for an address.
const maxAddressSize = 64 << 10

// listen opens the port on both loopback addresses, because localhost can be either. If another program has
// one of them, the answer could go there, so listen opens none.
func listen(port int) ([]net.Listener, error) {
	var listeners []net.Listener
	var firstErr error
	for _, host := range []string{"127.0.0.1", "::1"} {
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			listeners = append(listeners, l)
			continue
		}
		if errors.Is(err, syscall.EADDRINUSE) {
			for _, l := range listeners {
				_ = l.Close()
			}
			return nil, err
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	if len(listeners) == 0 {
		return nil, firstErr
	}
	// The machine can be without IPv6.
	return listeners, nil
}

func openBrowser(url string) bool {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		// xdg-open could start a browser in this terminal.
		return false
	}
	if os.Getenv("SSH_CONNECTION") != "" {
		return false
	}
	cmd := exec.Command("xdg-open", url)
	// Ctrl+C must not close the browser.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return false
	}
	go func() { _ = cmd.Wait() }()
	return true
}

type terminal struct {
	input   io.Reader
	restore func()
}

// newTerminal turns off line mode, in which a terminal cuts a line at 4096 characters. The address after a
// login can be longer.
func newTerminal(tty *os.File) (*terminal, error) {
	fd := int(tty.Fd())
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	mode := *old
	// Without line mode, ECHOCTL shows the Enter key as ^J.
	mode.Lflag &^= unix.ICANON | unix.ECHOCTL
	mode.Cc[unix.VMIN] = 1
	mode.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &mode); err != nil {
		return nil, err
	}
	return &terminal{input: tty, restore: func() { _ = unix.IoctlSetTermios(fd, unix.TCSETS, old) }}, nil
}

// readLines sends the lines of a terminal that is not in line mode, and closes the channel at the end of the
// input. It stops when ctx is done, but only after the next input.
func readLines(ctx context.Context, input io.Reader) <-chan string {
	const ctrlD, ctrlU, backspace, del = 0x04, 0x15, 0x08, 0x7f
	lines := make(chan string)
	go func() {
		defer close(lines)
		r := bufio.NewReader(input)
		var line []byte
		for {
			b, err := r.ReadByte()
			end := err != nil || b == ctrlD
			switch {
			case end || b == '\n' || b == '\r':
				if text := strings.TrimSpace(string(line)); text != "" {
					select {
					case lines <- text:
					case <-ctx.Done():
						return
					}
				}
				line = line[:0]
			case b == backspace || b == del:
				line = line[:max(len(line)-1, 0)]
			case b == ctrlU:
				line = line[:0]
			case len(line) < maxAddressSize:
				line = append(line, b)
			}
			if end {
				return
			}
		}
	}()
	return lines
}
