package main

import "golang.org/x/sys/windows"

func platformUptime() int64 { return int64(windows.DurationSinceBoot().Seconds()) }
