//go:build linux

package ui

import (
	"os"
	"syscall"
	"unsafe"
)

func enableCbreak(f *os.File) (func(), error) {
	fd := f.Fd()
	var orig syscall.Termios
	if _, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TCGETS),
		uintptr(unsafe.Pointer(&orig)),
		0, 0, 0,
	); errno != 0 {
		return nil, errno
	}

	raw := orig
	// Disable canonical line buffering, input echo, and signal chars (so Ctrl+C
	// is read cleanly as 0x03 and terminal state is always restored before exit).
	// Keep OPOST output processing enabled so '\n' renders cleanly.
	raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG
	raw.Iflag |= syscall.ICRNL
	raw.Cc[syscall.VMIN] = 1
	raw.Cc[syscall.VTIME] = 0

	if _, _, errno := syscall.Syscall6(
		syscall.SYS_IOCTL,
		fd,
		uintptr(syscall.TCSETS),
		uintptr(unsafe.Pointer(&raw)),
		0, 0, 0,
	); errno != 0 {
		return nil, errno
	}

	var restored bool
	return func() {
		if restored {
			return
		}
		restored = true
		_, _, _ = syscall.Syscall6(
			syscall.SYS_IOCTL,
			fd,
			uintptr(syscall.TCSETS),
			uintptr(unsafe.Pointer(&orig)),
			0, 0, 0,
		)
	}, nil
}
