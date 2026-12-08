//go:build windows

package capture

import (
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// FFmpeg processes must not outlive the host. Windows does not end a child
// when its parent dies, so a host that was stopped or crashed used to leave
// its encoders running: each kept capturing the screen and held one of the
// GPU's hardware encoder sessions (a GeForce has a dozen), until new
// encoders could not start. Every FFmpeg goes into a job that Windows ends
// when the host's handle to it closes, which happens however the host ends.

var (
	jobOnce sync.Once
	job     windows.Handle
)

func killOnCloseJob() windows.Handle {
	jobOnce.Do(func() {
		h, err := windows.CreateJobObject(nil, nil)
		if err != nil {
			return
		}
		var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(h, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
			windows.CloseHandle(h)
			return
		}
		job = h // kept open for the host's whole life
	})
	return job
}

// bindToUs puts a started process in the host's kill-on-close job.
func bindToUs(pid int) {
	j := killOnCloseJob()
	if j == 0 {
		return
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return
	}
	_ = windows.AssignProcessToJobObject(j, h)
	windows.CloseHandle(h)
}

// isOurs tells an encoder this package started (by any host) from other
// FFmpeg runs on the PC.
func isOurs(cmdline string) bool {
	return (strings.Contains(cmdline, "gfxcapture=hmonitor=") || strings.Contains(cmdline, "ddagrab=output_idx=")) &&
		strings.Contains(cmdline, "udp://127.0.0.1:") && strings.Contains(cmdline, "-payload_type 102")
}

// EndLeftovers ends encoders a previous host left running (from before
// they were bound to the host, or after a crash in between), and says how
// many. Call it before starting any encoder.
func EndLeftovers() int {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(snap)
	self := uint32(windows.GetCurrentProcessId())
	n := 0
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(snap, &pe); err == nil; err = windows.Process32Next(snap, &pe) {
		if !strings.EqualFold(windows.UTF16ToString(pe.ExeFile[:]), "ffmpeg.exe") || pe.ParentProcessID == self {
			continue
		}
		h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, pe.ProcessID)
		if err != nil {
			continue
		}
		if isOurs(commandLine(h)) && windows.TerminateProcess(h, 1) == nil {
			n++
		}
		windows.CloseHandle(h)
	}
	return n
}

// commandLine reads a process's command line (Windows 8.1 and later).
func commandLine(h windows.Handle) string {
	const processCommandLineInformation = 60
	buf := make([]byte, 64<<10)
	var n uint32
	if err := windows.NtQueryInformationProcess(h, processCommandLineInformation, unsafe.Pointer(&buf[0]), uint32(len(buf)), &n); err != nil {
		return ""
	}
	us := (*windows.NTUnicodeString)(unsafe.Pointer(&buf[0]))
	if us.Buffer == nil || us.Length == 0 {
		return ""
	}
	return windows.UTF16ToString(unsafe.Slice(us.Buffer, us.Length/2))
}
