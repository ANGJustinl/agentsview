//go:build !windows

package main

func platformUptime() int64 { return 0 }
