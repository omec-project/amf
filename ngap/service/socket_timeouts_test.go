// Copyright (C) 2026 Intel Corporation
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"bytes"
	"errors"
	"net"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/ishidawataru/sctp"
)

// getsockoptTimeval reads the timeval socket option opt of fd.
func getsockoptTimeval(t *testing.T, fd uintptr, opt int) syscall.Timeval {
	t.Helper()

	var tv syscall.Timeval
	size := uint32(unsafe.Sizeof(tv))
	if _, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, syscall.SOL_SOCKET, uintptr(opt),
		uintptr(unsafe.Pointer(&tv)), uintptr(unsafe.Pointer(&size)), 0); errno != 0 {
		t.Fatalf("getsockopt(%d): %v", opt, errno)
	}
	return tv
}

// An accepted association gets a send timeout as well as a read timeout, so that a write to a
// peer that has stopped draining its receive buffer fails rather than waiting for ever. A TCP
// socket stands in for the SCTP one: both options are SOL_SOCKET options.
func TestSetSocketTimeoutsSetsTheSendTimeout(t *testing.T) {
	listenConfig := net.ListenConfig{}
	listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback TCP listener: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	dialer := net.Dialer{}
	conn, err := dialer.DialContext(t.Context(), "tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rawConn, err := conn.(*net.TCPConn).SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}

	if err := setSocketTimeouts(rawConn); err != nil {
		t.Fatalf("setSocketTimeouts: %v", err)
	}

	var rcv, snd syscall.Timeval
	if err := rawConn.Control(func(fd uintptr) {
		rcv = getsockoptTimeval(t, fd, syscall.SO_RCVTIMEO)
		snd = getsockoptTimeval(t, fd, syscall.SO_SNDTIMEO)
	}); err != nil {
		t.Fatalf("Control: %v", err)
	}
	if rcv != readTimeout {
		t.Errorf("SO_RCVTIMEO = %+v, want %+v", rcv, readTimeout)
	}
	if snd != writeTimeout {
		t.Errorf("SO_SNDTIMEO = %+v, want %+v", snd, writeTimeout)
	}
}

// sendTimeoutChild names the environment variable under which this test binary, run again by
// TestAWriteToAnSctpPeerThatStoppedReadingTimesOut, makes the SCTP association itself.
const sendTimeoutChild = "AMF_SCTP_SEND_TIMEOUT_CHILD"

// On a real SCTP association, a write to a peer that has stopped reading fails once its send
// buffer has had no room for writeTimeout, rather than waiting for ever: what bounds a Path Switch
// Request Acknowledge sent to such a gNB while holding its RanUe. Each write before then is
// accepted whole.
//
// The association is made in a fresh run of this test binary. In this one, the accept loop of a
// Run another test made cannot be stopped: it keeps accepting on the descriptor number of the
// listener Stop closed, which a new listener here can be given, and would take its association.
// writeTimeout is left as it is for the same reason: that loop reads it.
func TestAWriteToAnSctpPeerThatStoppedReadingTimesOut(t *testing.T) {
	if os.Getenv(sendTimeoutChild) == "" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), sendTimeoutChild+"=1")
		out, err := cmd.CombinedOutput()
		switch {
		case err != nil:
			t.Fatalf("the SCTP association's run failed: %v\n%s", err, out)
		case bytes.Contains(out, []byte("--- SKIP")):
			t.Skipf("the SCTP association's run skipped:\n%s", out)
		}
		return
	}

	listener, err := sctp.ListenSCTP("sctp", &sctp.SCTPAddr{IPAddrs: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}})
	if err != nil {
		t.Skipf("no SCTP support in this kernel: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	addr, ok := listener.Addr().(*sctp.SCTPAddr)
	if !ok {
		t.Fatalf("listener address is %T, want *sctp.SCTPAddr", listener.Addr())
	}

	// The gNB: it connects, and then reads nothing.
	peer, err := sctp.DialSCTP("sctp", nil, &sctp.SCTPAddr{
		IPAddrs: []net.IPAddr{{IP: net.ParseIP("127.0.0.1")}}, Port: addr.Port,
	})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = peer.Close() })
	conn, err := listener.AcceptSCTP()
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	rawConn, err := conn.SyscallConn()
	if err != nil {
		t.Fatalf("SyscallConn: %v", err)
	}
	if err := setSocketTimeouts(rawConn); err != nil {
		t.Fatalf("setSocketTimeouts: %v", err)
	}

	type outcome struct {
		err     error
		blocked time.Duration
	}
	done := make(chan outcome, 1)
	go func() {
		message := make([]byte, 4096)
		for {
			start := time.Now()
			n, err := conn.Write(message)
			if err != nil {
				done <- outcome{err, time.Since(start)}
				return
			}
			if n != len(message) {
				done <- outcome{errors.New("a write was accepted in part"), 0}
				return
			}
		}
	}()

	select {
	case got := <-done:
		if !errors.Is(got.err, syscall.EAGAIN) {
			t.Fatalf("the write failed with %v, want EAGAIN: its send timeout", got.err)
		}
		if want := time.Duration(writeTimeout.Nano()) * 3 / 4; got.blocked < want {
			t.Errorf("the failing write waited %v, want about the send timeout, %v", got.blocked,
				time.Duration(writeTimeout.Nano()))
		}
	case <-time.After(5*time.Duration(writeTimeout.Nano()) + 5*time.Second):
		_ = conn.Close() // ends the writing goroutine
		t.Fatal("a write to a peer that stopped reading was still waiting")
	}
}
