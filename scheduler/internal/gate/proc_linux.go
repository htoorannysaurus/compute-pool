package gate

import (
	"fmt"
	"os"
	"strings"
	"syscall"
)

func ownedBy(path string, uid int) bool {
	var st syscall.Stat_t
	return syscall.Stat(path, &st) == nil && int(st.Uid) == uid
}

func readSmall(path string, buf []byte) ([]byte, bool) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	defer syscall.Close(fd)
	total := 0
	for total < len(buf) {
		n, err := syscall.Read(fd, buf[total:])
		if n > 0 {
			total += n
		}
		if n == 0 || err != nil {
			break
		}
	}
	return buf[:total], true
}

func lockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
}

func unlockFile(f *os.File) {
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
}

// Tell puts a line in the output the agent reads. Only when error output is a pipe: a file may
// be the job's result. It never waits for a full pipe.
func Tell(pid int, text string) bool {
	fd := fmt.Sprintf("/proc/%d/fd/2", pid)
	if to, err := os.Readlink(fd); err != nil || !strings.HasPrefix(to, "pipe:") {
		return false
	}
	h, err := syscall.Open(fd, syscall.O_WRONLY|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
	if err != nil {
		return false
	}
	defer syscall.Close(h)
	_, err = syscall.Write(h, []byte("\n"+text+"\n"))
	return err == nil
}
