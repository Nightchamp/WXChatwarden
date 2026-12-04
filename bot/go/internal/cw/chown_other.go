//go:build !unix

package cw

import "os"

func chownLike(string, os.FileInfo) error { return nil }
