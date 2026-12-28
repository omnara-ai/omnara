package webpdf

import "golang.org/x/sys/unix"

func limitProcess() error {
	return unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: 12, Max: 12})
}
