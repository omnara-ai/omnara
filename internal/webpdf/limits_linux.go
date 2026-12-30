package webpdf

import (
	"os"
	"runtime"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"golang.org/x/sys/unix"
)

var cpuLimitSignal os.Signal = unix.SIGXCPU

func setProcessLimits() error {
	const dataLimit = 640 * 1024 * 1024
	limits := map[int]unix.Rlimit{
		unix.RLIMIT_CPU:  {Cur: maxCPUSeconds, Max: maxCPUSeconds + 1},
		unix.RLIMIT_DATA: {Cur: dataLimit, Max: dataLimit},
		unix.RLIMIT_CORE: {},
	}
	for kind, limit := range limits {
		var r unix.Rlimit
		if err := unix.Getrlimit(kind, &r); err != nil {
			return err
		}
		r.Cur, r.Max = min(r.Cur, limit.Cur), min(r.Max, limit.Max)
		if err := unix.Setrlimit(kind, &r); err != nil {
			return err
		}
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	return seccomp.LoadFilter(seccomp.Filter{NoNewPrivs: true, Flag: seccomp.FilterFlagTSync, Policy: seccomp.Policy{
		DefaultAction: seccomp.ActionAllow,
		Syscalls:      []seccomp.SyscallGroup{{Names: []string{"socket", "connect"}, Action: seccomp.ActionErrno}},
	}})
}
