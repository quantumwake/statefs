//go:build unix && !darwin && !linux

package procsession

// startTime is not read on this OS: the pid alone stands for the owner,
// so a reused pid could be taken for an earlier owner.
func startTime(int) (string, bool) { return "", false }

func ttyName(int) string { return "" }

// platformMachineID is not read on this OS: the hostname stands in.
func platformMachineID() string { return "" }

// pid1Name is not read on this OS: pid 1 is taken for an init.
func pid1Name() string { return "" }
