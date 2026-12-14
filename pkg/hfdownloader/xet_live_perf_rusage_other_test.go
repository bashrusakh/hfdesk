// Copyright 2026
// SPDX-License-Identifier: Apache-2.0

//go:build xet_live && !unix

package hfdownloader

// No getrusage on this platform: CPU and peak RSS are reported as unavailable
// instead of being silently recorded as zero.

const (
	perfRusageSelf     = 0
	perfRusageChildren = 0
)

func readRusage(int) rusageSample { return rusageSample{} }
