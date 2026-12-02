//go:build !windows && !linux

package main

import "errors"

func tryLock(dir string) (func(), error) {
	return nil, errors.New("worker scheduling supports Windows and Linux")
}
