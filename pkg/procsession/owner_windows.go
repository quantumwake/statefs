//go:build windows

package procsession

import (
	"errors"
	"os"
	"strconv"
	"unsafe"

	"golang.org/x/sys/windows"
)

// owner is the parent process: the console's shell for a command typed
// in it, the task's runner for a scheduled task. Windows has no session
// leader to ask.
func owner() Owner {
	o := Owner{PID: os.Getppid(), How: HowParent}
	if o.PID <= 0 {
		o = Owner{PID: os.Getpid(), How: HowSelf}
	}

	o.Start, _ = startTime(o.PID)
	return o
}

// startTime is the process's creation time in 100 ns units
// (GetProcessTimes).
func startTime(pid int) (string, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return "", false
	}
	defer windows.CloseHandle(h)

	var created, exited, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &created, &exited, &kernel, &user); err != nil {
		return "", false
	}

	return strconv.FormatInt(created.Nanoseconds()/100, 10), true
}

// stillActive is GetExitCodeProcess's answer for a running process.
const stillActive = 259

// pidAlive says a process with this pid exists. One this user may not
// open (another user's, a protected one) exists, as EPERM does on Unix.
func pidAlive(pid int) bool {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return true
	}

	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)

	var code uint32
	return windows.GetExitCodeProcess(h, &code) == nil && code == stillActive
}

func ttyName(int) string { return "" }

// platformMachineID is the MachineGuid Windows keeps in the registry.
func platformMachineID() string {
	key, err := windows.UTF16PtrFromString(`SOFTWARE\Microsoft\Cryptography`)
	if err != nil {
		return ""
	}

	var h windows.Handle
	if windows.RegOpenKeyEx(windows.HKEY_LOCAL_MACHINE, key, 0, windows.KEY_READ|windows.KEY_WOW64_64KEY, &h) != nil {
		return ""
	}
	defer windows.RegCloseKey(h)

	name, _ := windows.UTF16PtrFromString("MachineGuid")
	buf := make([]uint16, 128)
	n := uint32(len(buf) * 2)
	var typ uint32
	if windows.RegQueryValueEx(h, name, nil, &typ, (*byte)(unsafe.Pointer(&buf[0])), &n) != nil || typ != windows.REG_SZ {
		return ""
	}

	return windows.UTF16ToString(buf[:n/2])
}
