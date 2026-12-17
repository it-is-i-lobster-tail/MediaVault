package audiocore

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type fileStamp struct {
	dev, ino                                       uint64
	changeSec, changeNS, modifySec, modifyNS, size int64
}

func stamp(f *os.File) (fileStamp, bool) {
	var s unix.Stat_t
	if unix.Fstat(int(f.Fd()), &s) != nil {
		return fileStamp{}, false
	}
	return fileStamp{uint64(s.Dev), s.Ino, s.Ctim.Sec, s.Ctim.Nsec, s.Mtim.Sec, s.Mtim.Nsec, s.Size}, true
}

// newest is the later of the inode change and modification times.
func (s fileStamp) newest() time.Time {
	c, m := time.Unix(s.changeSec, s.changeNS), time.Unix(s.modifySec, s.modifyNS)
	if m.After(c) {
		return m
	}
	return c
}
