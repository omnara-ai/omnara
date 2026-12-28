package webpdf

import (
	"runtime"

	seccomp "github.com/elastic/go-seccomp-bpf"
	"golang.org/x/sys/unix"
)

func limitProcess() error {
	limits := map[int]uint64{unix.RLIMIT_CPU: 12, unix.RLIMIT_DATA: 640 * 1024 * 1024, unix.RLIMIT_CORE: 0}
	for kind, limit := range limits {
		if err := unix.Setrlimit(kind, &unix.Rlimit{Cur: limit, Max: limit}); err != nil {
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
