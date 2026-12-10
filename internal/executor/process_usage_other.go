//go:build !linux

package executor

import "os"

func observeProcessPeakRSS(*os.ProcessState) {}
