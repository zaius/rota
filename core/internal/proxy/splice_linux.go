//go:build linux

package proxy

import (
	"cmp"
	"net"

	"golang.org/x/sys/unix"
)

// trySplice attempts zero-copy transfer using Linux splice(2) syscall.
// Returns (true, bytesMoved, err) if splice was used, (false, 0, nil) if caller
// should fall back to io.Copy (e.g. non-TCP connections). onTraffic, when
// non-nil, runs after each chunk read from src.
func trySplice(dst, src net.Conn, onTraffic func()) (bool, int64, error) {
	// Both connections must be raw TCP to get file descriptors.
	srcTCP, ok := src.(*net.TCPConn)
	if !ok {
		return false, 0, nil
	}
	dstTCP, ok := dst.(*net.TCPConn)
	if !ok {
		return false, 0, nil
	}

	// Get raw file descriptors via SyscallConn (no dup, keeps non-blocking mode).
	srcRC, err := srcTCP.SyscallConn()
	if err != nil {
		return false, 0, nil
	}
	dstRC, err := dstTCP.SyscallConn()
	if err != nil {
		return false, 0, nil
	}

	// Create a kernel pipe as the intermediate buffer for splice.
	pipeFDs := make([]int, 2)
	if err := unix.Pipe2(pipeFDs, unix.O_NONBLOCK|unix.O_CLOEXEC); err != nil {
		return false, 0, nil
	}
	pipeR := pipeFDs[0]
	pipeW := pipeFDs[1]
	defer unix.Close(pipeR)
	defer unix.Close(pipeW)

	// Increase pipe buffer to 64KB for better throughput.
	// Use raw IoctlSetInt instead of Fcntl which may not be available on all archs.
	unix.IoctlSetInt(pipeR, unix.F_SETPIPE_SZ, 65536) //nolint:errcheck

	const flags = unix.SPLICE_F_MOVE | unix.SPLICE_F_NONBLOCK
	var moved int64
	for {
		var n int64
		var spliceErr error
		// Returning false on EAGAIN parks the goroutine in the netpoller. Blocking
		// in poll(2) instead would hold an OS thread for the tunnel's lifetime.
		err := srcRC.Read(func(fd uintptr) bool {
			n, spliceErr = unix.Splice(int(fd), nil, pipeW, nil, 65536, flags)
			return spliceErr != unix.EAGAIN
		})
		if err = cmp.Or(err, spliceErr); err != nil || n == 0 {
			return true, moved, err
		}
		if onTraffic != nil {
			onTraffic()
		}

		// Drain the pipe into the dst socket.
		for n > 0 {
			var w int64
			err := dstRC.Write(func(fd uintptr) bool {
				w, spliceErr = unix.Splice(pipeR, nil, int(fd), nil, int(n), flags)
				return spliceErr != unix.EAGAIN
			})
			if err = cmp.Or(err, spliceErr); err != nil {
				return true, moved, err
			}
			n -= w
			moved += w
		}
	}
}
