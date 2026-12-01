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

// startTied starts cmd so that it dies with worldtree. worldtree puts itself into a job object
// that kills its processes when the job's last handle (held only by worldtree) closes, i.e.
// when worldtree exits or is killed. Children inherit the job when they are created, so docker
// and the compose plugin it starts are in it from their first instruction: no window in which
// a child could escape. Best effort: if the job cannot be made, cmd still runs, untied.
func startTied(cmd *exec.Cmd) error {
	jobOnce.Do(func() {
		job, jobErr = windows.CreateJobObject(nil, nil)
		if jobErr != nil {
			return
		}
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{
			BasicLimitInformation: windows.JOBOBJECT_BASIC_LIMIT_INFORMATION{LimitFlags: windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE},
		}
		if _, jobErr = windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation,
			uintptr(gounsafe.Pointer(&info)), uint32(gounsafe.Sizeof(info))); jobErr != nil {
			return
		}
		jobErr = windows.AssignProcessToJobObject(job, windows.CurrentProcess())
	})
	return cmd.Start()
}
