//go:build !windows

package fslock

import (
	"os"
	"sync"
	"syscall"
)

func acquire(path string, blocking bool) (Unlock, error) {
	// 锁文件没有内容；只需读权限，便于和 OpenResty 共用。
	f, err := os.OpenFile(path, os.O_RDONLY|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_EX
	if !blocking {
		how |= syscall.LOCK_NB
	}
	for {
		err = syscall.Flock(int(f.Fd()), how)
		if err == syscall.EINTR {
			continue
		}
		break
	}
	if err != nil {
		f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
			return nil, ErrNotAcquired
		}
		return nil, err
	}
	var once sync.Once
	var unlockErr error
	return func() error {
		once.Do(func() {
			for {
				unlockErr = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
				if unlockErr != syscall.EINTR {
					break
				}
			}
			if cerr := f.Close(); unlockErr == nil {
				unlockErr = cerr
			}
		})
		return unlockErr
	}, nil
}
