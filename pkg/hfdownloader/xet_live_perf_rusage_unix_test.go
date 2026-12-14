// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live && unix

package hfdownloader

import (
	"syscall"
	"time"
)

// getrusage selectors for the Go process and its reaped children (the Xet
// helper is a child process, so its CPU lands in the children sample).
const (
	perfRusageSelf     = syscall.RUSAGE_SELF
	perfRusageChildren = syscall.RUSAGE_CHILDREN
)

// readRusage samples CPU (user+sys) and the platform peak-RSS value for who.
func readRusage(who int) rusageSample {
	var ru syscall.Rusage
	if err := syscall.Getrusage(who, &ru); err != nil {
		return rusageSample{}
	}
	return rusageSample{
		cpu:    time.Duration(ru.Utime.Nano() + ru.Stime.Nano()),
		maxRSS: int64(ru.Maxrss),
		ok:     true,
	}
}
