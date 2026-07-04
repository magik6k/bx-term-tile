package main

import (
	"fmt"
	"os"
	"syscall"
	"unsafe"
)

// Linux ioctl numbers (asm-generic/ioctls.h), stable across arches:
//   TIOCGPTN  = 0x80045430  — get pty number
//   TIOCSPTLCK = 0x40045431  — lock/unlock pty
//   TIOCSWINSZ = 0x5414      — set window size
const (
	ioctlGetPTN  = 0x80045430
	ioctlSetLock = 0x40045431
	ioctlSetWin  = 0x5414
)

type winsize struct {
	Row, Col, Xpixel, Ypixel uint16
}

// ptyOpen opens a new master/slave pseudo-terminal pair.
func ptyOpen() (master, slave *os.File, name string, err error) {
	mfd, e := syscall.Open("/dev/ptmx", syscall.O_RDWR|syscall.O_NOCTTY, 0)
	if e != nil {
		return nil, nil, "", fmt.Errorf("open /dev/ptmx: %w", e)
	}
	master = os.NewFile(uintptr(mfd), "/dev/ptmx")

	var unlock int32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), uintptr(ioctlSetLock), uintptr(unsafe.Pointer(&unlock))); errno != 0 {
		master.Close()
		return nil, nil, "", fmt.Errorf("unlockpt: %w", errno)
	}

	var n uint32
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), uintptr(ioctlGetPTN), uintptr(unsafe.Pointer(&n))); errno != 0 {
		master.Close()
		return nil, nil, "", fmt.Errorf("ptsname: %w", errno)
	}
	name = fmt.Sprintf("/dev/pts/%d", n)

	slave, e = os.OpenFile(name, os.O_RDWR|syscall.O_NOCTTY, 0)
	if e != nil {
		master.Close()
		return nil, nil, "", fmt.Errorf("open %s: %w", name, e)
	}
	return master, slave, name, nil
}

// ptySetSize updates the pty window size (best effort).
func ptySetSize(fd uintptr, cols, rows uint16) {
	if cols == 0 || rows == 0 {
		return
	}
	ws := winsize{Row: rows, Col: cols}
	_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, fd, uintptr(ioctlSetWin), uintptr(unsafe.Pointer(&ws)))
}
