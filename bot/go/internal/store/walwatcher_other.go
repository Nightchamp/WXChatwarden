//go:build !linux

package store

import "errors"

func newInotify() (inotifyHandle, error) {
	return nil, errors.New("inotify is only available on Linux")
}
