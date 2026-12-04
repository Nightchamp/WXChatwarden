//go:build !linux

package cw

import "errors"

func newInotify() (inotifyHandle, error) {
	return nil, errors.New("inotify is only available on Linux")
}
