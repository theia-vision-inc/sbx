package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
)

// initProcess runs as PID 1: it starts this binary again as the agent and supervises it.
func initProcess() int {
	self, err := os.Executable()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sbx-agent:", err)
		return 1
	}
	return supervise(append([]string{self}, os.Args[1:]...))
}

// supervise starts argv, forwards termination signals to it, reaps every child that ends and exits as argv does.
func supervise(argv []string) int {
	signals := make(chan os.Signal, 64)
	signal.Notify(signals, syscall.SIGCHLD, syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	child, err := os.StartProcess(argv[0], argv, &os.ProcAttr{Files: []*os.File{os.Stdin, os.Stdout, os.Stderr}})
	if err != nil {
		fmt.Fprintln(os.Stderr, "sbx-agent:", err)
		return 1
	}
	for sig := range signals {
		if sig != syscall.SIGCHLD {
			_ = child.Signal(sig)
			continue
		}
		for {
			var status syscall.WaitStatus
			pid, err := syscall.Wait4(-1, &status, syscall.WNOHANG, nil)
			if err == syscall.EINTR {
				continue
			}
			if err != nil || pid <= 0 {
				break
			}
			if pid == child.Pid {
				if status.Signaled() {
					return 128 + int(status.Signal())
				}
				return status.ExitStatus()
			}
		}
	}
	return 1
}
