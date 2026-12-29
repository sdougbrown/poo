//go:build windows

package bash

import (
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"
)

// The Windows process creation flags and job object constants the executor
// uses. The syscall package exports the process creation group flag but not
// the job object APIs.
const (
	createNewProcessGroup          = 0x00000200
	fileFlagOpenReparsePoint       = 0x00200000
	processSetQuota                = 0x0100
	processQueryLimitedInformation = 0x1000
	stillActive                    = 259
	jobObjectBasicAccountingInfo   = 1
	jobObjectExtendedLimitInfo     = 9
	jobObjectLimitKillOnJobClose   = 0x2000
)

// serviceExecPrefix is empty on Windows: Git Bash's exec emulation starts a
// new process and exits the shell, so the shell would leave before the
// service started. The shell stays as the service leader instead.
const serviceExecPrefix = ""

var (
	modKernel32                   = syscall.NewLazyDLL("kernel32.dll")
	procCreateJobObjectW          = modKernel32.NewProc("CreateJobObjectW")
	procSetInformationJobObject   = modKernel32.NewProc("SetInformationJobObject")
	procAssignProcessToJobObject  = modKernel32.NewProc("AssignProcessToJobObject")
	procTerminateJobObject        = modKernel32.NewProc("TerminateJobObject")
	procQueryInformationJobObject = modKernel32.NewProc("QueryInformationJobObject")
)

// jobObjectBasicLimitInformation mirrors JOBOBJECT_BASIC_LIMIT_INFORMATION.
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

// ioCounters mirrors IO_COUNTERS.
type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

// jobObjectExtendedLimitInformation mirrors JOBOBJECT_EXTENDED_LIMIT_INFORMATION.
type jobObjectExtendedLimitInformation struct {
	BasicLimitInformation jobObjectBasicLimitInformation
	IoInfo                ioCounters
	ProcessMemoryLimit    uintptr
	JobMemoryLimit        uintptr
	PeakProcessMemoryUsed uintptr
	PeakJobMemoryUsed     uintptr
}

// jobObjectBasicAccountingInformation mirrors JOBOBJECT_BASIC_ACCOUNTING_INFORMATION.
type jobObjectBasicAccountingInformation struct {
	TotalUserTime             int64
	TotalKernelTime           int64
	ThisPeriodTotalUserTime   int64
	ThisPeriodTotalKernelTime int64
	TotalPageFaultCount       uint32
	TotalProcesses            uint32
	ActiveProcesses           uint32
	TotalTerminatedProcesses  uint32
}

// processGuard contains a process and every descendant it starts in a Windows
// job object.
type processGuard struct {
	mu     sync.Mutex
	job    syscall.Handle
	closed bool
}

// newProcessGuard assigns pid to a fresh job object. A local command's job
// kills its processes when the last handle closes; a service's job does not,
// so closing the handle on Detach lets the service outlive poo.
func newProcessGuard(pid int, killOnClose bool) (*processGuard, error) {
	job, err := createJobObject(killOnClose)
	if err != nil {
		if !processAlive(pid) {
			return &processGuard{closed: true}, nil
		}
		return nil, err
	}
	if err := assignProcessToJob(job, pid); err != nil {
		_ = syscall.CloseHandle(job)
		if !processAlive(pid) {
			return &processGuard{closed: true}, nil
		}
		return nil, err
	}
	return &processGuard{job: job}, nil
}

func createJobObject(killOnClose bool) (syscall.Handle, error) {
	result, _, callErr := procCreateJobObjectW.Call(0, 0)
	if result == 0 {
		return 0, callErr
	}
	job := syscall.Handle(result)
	if killOnClose {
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
	}
	return job, nil
}

func assignProcessToJob(job syscall.Handle, pid int) error {
	proc, err := syscall.OpenProcess(processSetQuota|syscall.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer syscall.CloseHandle(proc)
	ok, _, callErr := procAssignProcessToJobObject.Call(uintptr(job), uintptr(proc))
	if ok == 0 {
		return callErr
	}
	return nil
}

// terminate kills the job atomically and waits, bounded by the grace period,
// for every process in it to exit.
func (g *processGuard) terminate() {
	g.signal()
	deadline := time.Now().Add(KillGrace)
	for time.Now().Before(deadline) {
		if !g.alive() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	g.signal()
	deadline = time.Now().Add(KillGrace)
	for time.Now().Before(deadline) {
		if !g.alive() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// kill terminates the job without waiting.
func (g *processGuard) kill() { g.signal() }

func (g *processGuard) signal() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	_, _, _ = procTerminateJobObject.Call(uintptr(g.job), 1)
}

// alive reports whether the job still holds an active process.
func (g *processGuard) alive() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	var info jobObjectBasicAccountingInformation
	ok, _, _ := procQueryInformationJobObject.Call(
		uintptr(g.job),
		jobObjectBasicAccountingInfo,
		uintptr(unsafe.Pointer(&info)),
		unsafe.Sizeof(info),
		0,
	)
	if ok == 0 {
		return false
	}
	return info.ActiveProcesses > 0
}

// close releases the job handle. A job without kill-on-close keeps its
// processes running.
func (g *processGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return
	}
	g.closed = true
	_ = syscall.CloseHandle(g.job)
}

// setProcessGroup puts the command in its own process group.
func setProcessGroup(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// setDetachedProcessGroup starts the command in a new process group of its
// own.
func setDetachedProcessGroup(cmd *osexec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewProcessGroup}
}

// openServiceStdoutFile opens the service's log for append, sharing deletion
// so a log can be replaced or removed while the service holds it open, the
// way Unix lets a removed log stay writable by its writer.
func openServiceStdoutFile(path string) (*os.File, error) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	// MSYS2/Git Bash requires FILE_WRITE_DATA (part of GENERIC_WRITE) on
	// inherited stdout/stderr handles; FILE_APPEND_DATA alone causes bash
	// writes to fail with exit status 1. Seek to EOF after opening so existing
	// logs are appended to rather than overwritten, and refuse reparse points
	// on the opened handle.
	sa := &syscall.SecurityAttributes{
		Length:        uint32(unsafe.Sizeof(syscall.SecurityAttributes{})),
		InheritHandle: 1,
	}
	h, err := syscall.CreateFile(
		p,
		syscall.GENERIC_WRITE,
		syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE,
		sa,
		syscall.OPEN_ALWAYS,
		syscall.FILE_ATTRIBUTE_NORMAL|fileFlagOpenReparsePoint,
		0,
	)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	var info syscall.ByHandleFileInformation
	if err := syscall.GetFileInformationByHandle(h, &info); err != nil {
		_ = syscall.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	if info.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		_ = syscall.CloseHandle(h)
		return nil, &os.PathError{Op: "open", Path: path, Err: errors.New("service log is a symlink or reparse point")}
	}
	f := os.NewFile(uintptr(h), path)
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return f, nil
}

// openServiceLogReadOnly opens a service log beneath the working directory,
// refusing a link, directory, or other reparse point.
func openServiceLogReadOnly(root *os.Root, path string) (*os.File, error) {
	info, err := root.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("bash: service log is not a regular file")
	}
	return root.OpenFile(path, os.O_RDONLY, 0)
}

// processAlive reports whether a pid names a live process.
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	handle, err := syscall.OpenProcess(processQueryLimitedInformation, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(handle)
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		return false
	}
	return code == stillActive
}

// stoppedExitCode reports no exit code for a command the executor stopped: a
// Windows process terminated by the job object reports a positive code.
func stoppedExitCode(code int, stopped bool) int {
	if stopped && code >= 0 {
		return -1
	}
	return code
}
