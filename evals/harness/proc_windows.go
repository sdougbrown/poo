//go:build windows

package harness

import (
	"os/exec"
	"sync"
	"syscall"
	"unsafe"

	pooexec "github.com/sdougbrown/poo/safety/exec"
)

const (
	createNewProcessGroup        = 0x00000200
	processSetQuota              = 0x0100
	jobObjectExtendedLimitInfo   = 9
	jobObjectLimitKillOnJobClose = 0x2000
)

var (
	modKernel32                  = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW         = modKernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject  = modKernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject = modKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject       = modKernel32.NewProc("TerminateJobObject")
)

type jobObjectBasicLimitInformation struct {
	PerProcessUserTimeLimit int64
	PerJobUserTimeLimit     int64
	LimitFlags              uint32
	MinimumWorkingSetSize   uintptr
	MaximumWorkingSetSize   uintptr
	ActiveProcessLimit      uint32
	Affinity                uintptr
	PriorityClass           uint32
	SchedulingClass         uint32
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// runInProcessGroup runs cmd inside a kill-on-close Windows job object so
// cancelling or completing cmd tears down the leader and every descendant.
func runInProcessGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
	cmd.WaitDelay = KillWaitDelay

	var (
		mu         sync.Mutex
		job        syscall.Handle
		terminated bool
	)

	cmd.Cancel = func() error {
		mu.Lock()
		terminated = true
		h := job
		if h != 0 {
			err := terminateJobObject(h)
			mu.Unlock()
			if err == nil {
				return nil
			}
		} else {
			mu.Unlock()
		}
		if cmd.Process != nil {
			return terminateProcess(cmd.Process.Pid)
		}
		return nil
	}

	if err := cmd.Start(); err != nil {
		return err
	}

	h, err := createKillOnCloseJob()
	if err == nil {
		if assignErr := assignProcessToJob(h, cmd.Process.Pid); assignErr != nil {
			_ = syscall.CloseHandle(h)
			h = 0
		}
	}
	if h != 0 {
		mu.Lock()
		alreadyTerminated := terminated
		if !alreadyTerminated {
			job = h
		}
		mu.Unlock()
		if alreadyTerminated {
			_ = terminateJobObject(h)
			_ = syscall.CloseHandle(h)
		} else {
			defer func() {
				mu.Lock()
				hToClose := job
				job = 0
				if hToClose != 0 {
					_ = syscall.CloseHandle(hToClose)
				}
				mu.Unlock()
			}()
		}
	}

	return cmd.Wait()
}

func createKillOnCloseJob() (syscall.Handle, error) {
	result, _, callErr := procCreateJobObjectW.Call(0, 0)
	if result == 0 {
		return 0, callErr
	}
	job := syscall.Handle(result)
	var info jobObjectExtendedLimitInformation
	info.BasicLimitInformation.LimitFlags = jobObjectLimitKillOnJobClose
	ok, _, setErr := procSetInformationJobObject.Call(
		uintptr(job),
		jobObjectExtendedLimitInfo,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
	)
	if ok == 0 {
		_ = syscall.CloseHandle(job)
		return 0, setErr
	}
	return job, nil
}

func assignProcessToJob(job syscall.Handle, pid int) error {
	handle, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	ok, _, callErr := procAssignProcessToJobObject.Call(uintptr(job), uintptr(handle))
	if ok == 0 {
		return callErr
	}
	return nil
}

func terminateJobObject(job syscall.Handle) error {
	ok, _, callErr := procTerminateJobObject.Call(uintptr(job), 1)
	if ok == 0 {
		return callErr
	}
	return nil
}

func terminateProcess(pid int) error {
	if pid <= 0 {
		return nil
	}
	handle, err := syscall.OpenProcess(syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(handle)
	return syscall.TerminateProcess(handle, 1)
}

// checkShellPath returns the shell the check script runs with.
func checkShellPath() string { return pooexec.BashPath() }
