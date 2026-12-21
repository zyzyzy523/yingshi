//go:build windows

// Package sysproc starts helper processes without console windows and makes
// sure they cannot outlive the application.
//
// The application is a GUI (windowsgui) program with no console of its own, so
// every console-subsystem child (bundled node.exe, python.exe, ffmpeg) would
// otherwise get a freshly allocated console window. CREATE_NO_WINDOW prevents
// that while the child's stdio stays on the pipes configured by exec.Cmd.
//
// Children are also assigned to a job object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE: when the application exits, even after a
// crash, Windows terminates every process it started.
package sysproc

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"
)

const (
	createNoWindow           = 0x08000000
	processSetQuota          = 0x0100
	processTerminate         = 0x0001
	jobObjectExtendedLimit   = 9
	jobObjectLimitKillOnExit = 0x2000
)

var (
	shellKernel                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = shellKernel.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = shellKernel.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = shellKernel.NewProc("AssignProcessToJobObject")
	procOpenProcess              = shellKernel.NewProc("OpenProcess")
	procCloseHandle              = shellKernel.NewProc("CloseHandle")
	jobOnce                      sync.Once
	jobHandle                    uintptr
	jobErr                       error
)

type jobBasicLimitInformation struct {
	perProcessUserTimeLimit int64
	perJobUserTimeLimit     int64
	limitFlags              uint32
	minimumWorkingSetSize   uintptr
	maximumWorkingSetSize   uintptr
	activeProcessLimit      uint32
	affinity                uintptr
	priorityClass           uint32
	schedulingClass         uint32
}

type jobIOCounters struct {
	readOperationCount  uint64
	writeOperationCount uint64
	otherOperationCount uint64
	readTransferCount   uint64
	writeTransferCount  uint64
	otherTransferCount  uint64
}

type jobExtendedLimitInformation struct {
	basicLimitInformation jobBasicLimitInformation
	ioInfo                jobIOCounters
	processMemoryLimit    uintptr
	jobMemoryLimit        uintptr
	peakProcessMemoryUsed uintptr
	peakJobMemoryUsed     uintptr
}

func job() (uintptr, error) {
	jobOnce.Do(func() {
		handle, _, err := procCreateJobObjectW.Call(0, 0)
		if handle == 0 {
			jobErr = err
			return
		}
		info := jobExtendedLimitInformation{}
		info.basicLimitInformation.limitFlags = jobObjectLimitKillOnExit
		if result, _, err := procSetInformationJobObject.Call(handle, jobObjectExtendedLimit,
			uintptr(unsafe.Pointer(&info)), unsafe.Sizeof(info)); result == 0 {
			jobErr = err
			procCloseHandle.Call(handle)
			return
		}
		jobHandle = handle
	})
	return jobHandle, jobErr
}

// Hide runs cmd without a visible console window.
func Hide(cmd *exec.Cmd) {
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.HideWindow = true
	cmd.SysProcAttr.CreationFlags |= createNoWindow
}

// Start runs cmd hidden and joins it to the application's job object.
func Start(cmd *exec.Cmd) error {
	Hide(cmd)
	if err := cmd.Start(); err != nil {
		return err
	}
	handle, err := job()
	if err != nil || handle == 0 || cmd.Process == nil {
		return nil
	}
	process, _, openErr := procOpenProcess.Call(processSetQuota|processTerminate, 0, uintptr(cmd.Process.Pid))
	if process == 0 {
		_ = openErr
		return nil
	}
	procAssignProcessToJobObject.Call(handle, process)
	procCloseHandle.Call(process)
	return nil
}
