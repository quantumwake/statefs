//go:build darwin

package procsession

import (
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// startTime is the process's start as seconds.microseconds, from
// sysctl kern.proc.pid.
func startTime(pid int) (string, bool) {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || int(k.Proc.P_pid) != pid {
		return "", false
	}

	t := k.Proc.P_starttime
	return fmt.Sprintf("%d.%06d", t.Sec, t.Usec), true
}

// ttyName is the device name of the process's controlling terminal
// (ttys003), found by its device number among /dev/ttys*.
func ttyName(pid int) string {
	k, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || k.Eproc.Tdev == -1 {
		return ""
	}

	entries, _ := os.ReadDir("/dev")
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "ttys") {
			continue
		}

		var st unix.Stat_t
		if unix.Stat("/dev/"+e.Name(), &st) == nil && st.Rdev == k.Eproc.Tdev {
			return e.Name()
		}
	}

	return ""
}

// sysGethostuuid is gethostuuid(2), which answers the hardware UUID
// (IOPlatformUUID) without IOKit.
const sysGethostuuid = 142

// platformMachineID is this Mac's IOPlatformUUID.
func platformMachineID() string {
	var b [16]byte
	wait := unix.Timespec{Sec: 1}
	_, _, errno := syscall.Syscall(sysGethostuuid, uintptr(unsafe.Pointer(&b[0])), uintptr(unsafe.Pointer(&wait)), 0)
	if errno != 0 || b == [16]byte{} {
		return ""
	}

	return hex.EncodeToString(b[:])
}

// pid1Name is launchd on every Mac.
func pid1Name() string { return "launchd" }
