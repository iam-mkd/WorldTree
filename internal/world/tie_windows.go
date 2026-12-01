package world

import (
	"os/exec"
	"sync"
	gounsafe "unsafe"

	"golang.org/x/sys/windows"
)

var (
	jobOnce sync.Once
	job     windows.Handle
	jobErr  error
)

// startTied starts cmd inside a job object that kills its processes (docker and the compose
// plugin it starts) when the job's last handle closes, i.e. when worldtree exits or is killed.
// Best effort: if the job cannot be made, cmd still runs, untied.
func startTied(cmd *exec.Cmd) error {
	jobOnce.Do(func() {
		job, jobErr = windows.CreateJobObject(nil, nil)
		if jobErr != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
		}
		_, jobErr = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(gounsafe.Pointer(&info)), uint32(gounsafe.Sizeof(info)))
	})
	if err := cmd.Start(); err != nil {
		return err
	}
	if jobErr != nil {
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
	if err != nil {
		return nil
	}
	defer windows.CloseHandle(h)
	_ = windows.AssignProcessToJobObject(job, h)
	return nil
}
