//go:build unix

package procsession

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

// owner picks the process that owns this run (package doc).
func owner() Owner {
	if hasControllingTTY() {
		if sid, err := unix.Getsid(0); err == nil && canOwn(sid) {
			return withStart(Owner{PID: sid, How: HowTTY, TTY: ttyName(sid)})
		}
	}

	if ppid := os.Getppid(); canOwn(ppid) {
		return withStart(Owner{PID: ppid, How: HowParent})
	}

	return withStart(Owner{PID: os.Getpid(), How: HowSelf})
}

// canOwn says pid may own a run. Pid 1 is everyone's parent when it is
// the system's init (launchd, systemd, a container's tini or dumb-init),
// so it owns nothing: unrelated jobs would share one id. In a container
// whose pid 1 is a shell or an entrypoint script (`docker run -it alpine
// sh`), pid 1 is that run, and owns it.
func canOwn(pid int) bool {
	if pid > 1 {
		return true
	}

	return pid == 1 && !isInit(pid1Name())
}

// initNames are the pid 1 programs that are a system's or a container's
// init, not a run of their own.
var initNames = map[string]bool{
	"init": true, "systemd": true, "launchd": true, "upstart": true, "openrc-init": true,
	"tini": true, "docker-init": true, "dumb-init": true, "catatonit": true,
	"s6-svscan": true, "runit": true, "runsvdir": true, "sinit": true, "pause": true,
}

// isInit says name is an init's. An unknown pid 1 (it could not be read)
// is taken for one: sharing nothing is the safe side.
func isInit(name string) bool { return name == "" || initNames[name] }

func withStart(o Owner) Owner {
	o.Start, _ = startTime(o.PID)
	return o
}

// hasControllingTTY says this process has a controlling terminal: only
// then does /dev/tty open.
func hasControllingTTY() bool {
	fd, err := unix.Open("/dev/tty", unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false
	}

	_ = unix.Close(fd)
	return true
}

// pidAlive says a process with this pid exists, ours to signal or not.
func pidAlive(pid int) bool {
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}
