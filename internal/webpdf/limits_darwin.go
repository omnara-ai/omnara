package webpdf

import (
	"os"

	"golang.org/x/sys/unix"
)

var cpuLimitSignal os.Signal = unix.SIGXCPU

func setProcessLimits() error {
	var r unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_CPU, &r); err != nil {
		return err
	}
	r.Cur, r.Max = min(r.Cur, maxCPUSeconds), min(r.Max, maxCPUSeconds)
	return unix.Setrlimit(unix.RLIMIT_CPU, &r)
}
