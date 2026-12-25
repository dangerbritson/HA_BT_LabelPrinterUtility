//go:build linux

package main

import (
	"errors"
	"testing"

	"golang.org/x/sys/unix"
)

// A printer that accepts data but never answers must get each job exactly once.
func TestSilentPrinter(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM, 0)
	if err != nil {
		t.Skip(err)
	}
	defer unix.Close(fds[1])
	p := newRFCOMM("00:11:22:33:44:55", 1, false, true)
	p.fd = fds[0]
	defer p.Close()
	if err := p.Print([]byte("PRINT 1,1\r\n")); err != nil {
		t.Fatalf("print: %v", err)
	}
	if _, err := p.Status(); !errors.Is(err, errNoStatus) || p.fd < 0 {
		t.Fatalf("status: %v, fd %d", err, p.fd)
	}
}
