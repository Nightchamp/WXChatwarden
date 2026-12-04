//go:build linux

package store

import (
	"bytes"
	"errors"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

type linuxInotify struct{ fd int }

func newInotify() (inotifyHandle, error) {
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return &linuxInotify{fd: fd}, nil
}

func (l *linuxInotify) addWatch(dir string, mask uint32) (int, error) {
	wd, err := unix.InotifyAddWatch(l.fd, dir, mask)
	if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.ENOTDIR) {
		return -1, nil
	}
	return wd, err
}

func (l *linuxInotify) poll(timeout time.Duration) (bool, error) {
	fds := []unix.PollFd{{Fd: int32(l.fd), Events: unix.POLLIN}}
	for {
		n, err := unix.Poll(fds, int(timeout/time.Millisecond))
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return false, err
		}
		if n == 0 {
			return false, nil
		}
		if fds[0].Revents&(unix.POLLERR|unix.POLLHUP|unix.POLLNVAL) != 0 {
			return false, errors.New("inotify poll failed")
		}
		return true, nil
	}
}

func (l *linuxInotify) read() ([]inotifyEvent, error) {
	buf := make([]byte, 65536)
	n, err := unix.Read(l.fd, buf)
	if errors.Is(err, unix.EAGAIN) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []inotifyEvent
	for off := 0; off+unix.SizeofInotifyEvent <= n; {
		raw := (*unix.InotifyEvent)(unsafe.Pointer(&buf[off]))
		off += unix.SizeofInotifyEvent
		nameLen := int(raw.Len)
		name := buf[off:min(off+nameLen, n)]
		if i := bytes.IndexByte(name, 0); i >= 0 {
			name = name[:i]
		}
		off += nameLen
		out = append(out, inotifyEvent{wd: int(raw.Wd), mask: raw.Mask, name: string(name)})
	}
	return out, nil
}

func (l *linuxInotify) close() { unix.Close(l.fd) }
