//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func init() {
	attachSidecarJob = assignSidecarJob
	isControlPIDAlive = checkControlPID
}

func configureSidecarProcess(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
}

// explorerCommand opens dir in Explorer. Explorer splits its command line at
// commas, and Go quotes an argument only when it holds a space, so a folder
// such as D:\Apps,2 needs explicit quotes. A Windows path cannot contain one.
func explorerCommand(dir string) *exec.Cmd {
	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe "` + dir + `"`}
	return cmd
}

// assignSidecarJob binds the started receiver child to a Job Object configured
// with JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so a hard parent crash terminates
// the receiver and any descendant processes it spawned. The returned function
// is idempotent and terminates the job before closing its handle.
func assignSidecarJob(cmd *exec.Cmd) func() {
	if cmd == nil || cmd.Process == nil {
		return func() {}
	}
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return func() {}
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return func() {}
	}
	proc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		_ = windows.CloseHandle(job)
		return func() {}
	}
	assignErr := windows.AssignProcessToJobObject(job, proc)
	_ = windows.CloseHandle(proc)
	if assignErr != nil {
		_ = windows.CloseHandle(job)
		return func() {}
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = windows.TerminateJobObject(job, 1)
			_ = windows.CloseHandle(job)
		})
	}
}

// checkControlPID verifies that pid refers to a live process matching this
// executable's basename, preventing a stale control.json from sending its
// bearer token to an unrelated process that reused the PID.
func checkControlPID(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err == windows.ERROR_ACCESS_DENIED {
		return true
	}
	if err != nil {
		return false
	}
	defer windows.CloseHandle(h)
	if wait, err := windows.WaitForSingleObject(h, 0); err == nil && wait == windows.WAIT_OBJECT_0 {
		return false
	}
	buf := make([]uint16, 1024)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil {
		return true
	}
	procPath := windows.UTF16ToString(buf[:size])
	self, err := os.Executable()
	if err != nil {
		return true
	}
	return strings.EqualFold(filepath.Base(procPath), filepath.Base(self))
}
