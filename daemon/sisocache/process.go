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

package sisocache

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/credentials"
)

// process is a running process. Unlike a process ID, it never stands for another process later.
type process struct {
	pid int
	fd  *os.File
}

func openProcess(pid int) (*process, error) {
	fd, err := unix.PidfdOpen(pid, unix.PIDFD_NONBLOCK)
	if err != nil {
		return nil, fmt.Errorf("failed to open process %d: %w", pid, err)
	}
	return &process{pid: pid, fd: os.NewFile(uintptr(fd), fmt.Sprintf("process %d", pid))}, nil
}

// exited also returns true after close.
func (p *process) exited() bool {
	conn, err := p.fd.SyscallConn()
	if err != nil {
		return true
	}
	exited := true
	_ = conn.Control(func(fd uintptr) { exited = hasEvent(fd, unix.POLLIN) })
	return exited
}

// wait returns when the process has exited, or after close.
func (p *process) wait() {
	conn, err := p.fd.SyscallConn()
	if err != nil {
		return
	}
	_ = conn.Read(func(fd uintptr) bool { return hasEvent(fd, unix.POLLIN) })
}

func (p *process) close() {
	_ = p.fd.Close()
}

// parentPID returns the ID of the parent of a running process.
func parentPID(pid int) (int, error) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	// The second field is the name of the program in parentheses, which can hold any character. The parent is the
	// second field after it.
	i := bytes.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, fmt.Errorf("unexpected status of process %d", pid)
	}
	fields := bytes.Fields(stat[i+1:])
	if len(fields) < 2 {
		return 0, fmt.Errorf("unexpected status of process %d", pid)
	}
	return strconv.Atoi(string(fields[1]))
}

// hasEvent reports whether one of the events, a hangup or an error is pending. It does not wait.
func hasEvent(fd uintptr, events int16) bool {
	fds := []unix.PollFd{{Fd: int32(fd), Events: events}}
	for {
		n, err := unix.Poll(fds, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return err != nil || n > 0
	}
}

// peerProcess returns the process at the other end of a Unix socket.
func peerProcess(conn net.Conn) (*process, error) {
	unixConn, ok := conn.(*net.UnixConn)
	if !ok {
		return nil, fmt.Errorf("unsupported connection %T", conn)
	}
	raw, err := unixConn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return nil, err
	}
	if credErr != nil {
		return nil, fmt.Errorf("failed to read the process ID of the client: %w", credErr)
	}
	p, err := openProcess(int(cred.Pid))
	if err != nil {
		return nil, err
	}
	// If the client had ended before, another process could have its ID now.
	closed := true
	if err := raw.Control(func(fd uintptr) { closed = hasEvent(fd, unix.POLLRDHUP) }); err != nil || closed {
		p.close()
		return nil, fmt.Errorf("process %d closed the connection", cred.Pid)
	}
	return p, nil
}

// peerCredentials joins each connection with the session of its process.
type peerCredentials struct {
	sessions *sessions
}

var _ credentials.TransportCredentials = (*peerCredentials)(nil)

type peerInfo struct {
	credentials.CommonAuthInfo
	session *session
}

// AuthType implements credentials.AuthInfo.
func (i *peerInfo) AuthType() string {
	return "unix"
}

// ServerHandshake implements credentials.TransportCredentials.
func (c *peerCredentials) ServerHandshake(conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	session, err := c.sessions.connect(conn)
	if err != nil {
		return nil, nil, err
	}
	return conn, &peerInfo{
		CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.NoSecurity},
		session:        session,
	}, nil
}

// ClientHandshake implements credentials.TransportCredentials.
func (c *peerCredentials) ClientHandshake(context.Context, string, net.Conn) (net.Conn, credentials.AuthInfo, error) {
	return nil, nil, errors.New("not implemented")
}

// Info implements credentials.TransportCredentials.
func (c *peerCredentials) Info() credentials.ProtocolInfo {
	return credentials.ProtocolInfo{SecurityProtocol: "unix"}
}

// Clone implements credentials.TransportCredentials.
func (c *peerCredentials) Clone() credentials.TransportCredentials {
	return &peerCredentials{sessions: c.sessions}
}

// OverrideServerName implements credentials.TransportCredentials.
func (c *peerCredentials) OverrideServerName(string) error {
	return nil
}
