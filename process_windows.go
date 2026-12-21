//go:build windows

package goandbypasscloudflare

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

const (
	processSuspendResume    = 0x0800
	processQueryLimitedInfo = 0x1000
	processStillActive      = 259
)

var (
	ntdll                = syscall.NewLazyDLL("ntdll.dll")
	procNtSuspendProcess = ntdll.NewProc("NtSuspendProcess")
	procNtResumeProcess  = ntdll.NewProc("NtResumeProcess")
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
}

func processChildren() map[int][]int {
	children := map[int][]int{}
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return children
	}
	defer syscall.CloseHandle(snapshot)
	var entry syscall.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))
	if err := syscall.Process32First(snapshot, &entry); err != nil {
		return children
	}
	for {
		if entry.ParentProcessID > 0 {
			children[int(entry.ParentProcessID)] = append(children[int(entry.ParentProcessID)], int(entry.ProcessID))
		}
		if err := syscall.Process32Next(snapshot, &entry); err != nil {
			break
		}
	}
	return children
}

func suspendProcess(pid int) error {
	return callProcessControl(procNtSuspendProcess, pid)
}

func resumeProcess(pid int) error {
	return callProcessControl(procNtResumeProcess, pid)
}

func callProcessControl(proc *syscall.LazyProc, pid int) error {
	handle, err := syscall.OpenProcess(processSuspendResume, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	status, _, _ := proc.Call(uintptr(handle))
	if status != 0 {
		return syscall.Errno(status)
	}
	return nil
}

func terminateProcess(pid int) error {
	return terminateProcessGroup(pid)
}

func terminateProcessGroup(pid int) error {
	cmd := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	if err := cmd.Run(); err == nil {
		return nil
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	return proc.Kill()
}

func processAlive(pid int) bool {
	handle, err := syscall.OpenProcess(processQueryLimitedInfo, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(handle)
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == processStillActive
}
