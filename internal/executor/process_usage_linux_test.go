package executor

import (
	"os/exec"
	"syscall"
	"testing"

	dto "github.com/prometheus/client_model/go"
)

func TestProcessPeakRSSUsesLinuxWaitAccounting(t *testing.T) {
	e := helperExecutor(t, "flags")
	cmd := exec.Command(e.PythonBin)
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	usage, ok := cmd.ProcessState.SysUsage().(*syscall.Rusage)
	if !ok || usage == nil || usage.Maxrss <= 0 {
		t.Fatal("Linux did not report peak RSS for the test subprocess")
	}
	read := func() *dto.Histogram {
		t.Helper()
		metric := &dto.Metric{}
		if err := processPeakRSS.Write(metric); err != nil {
			t.Fatal(err)
		}
		return metric.GetHistogram()
	}
	before := read()
	observeProcessUsage(cmd.ProcessState)
	after := read()
	if want := before.GetSampleCount() + 1; after.GetSampleCount() != want {
		t.Fatalf("RSS sample count: got %d, want %d", after.GetSampleCount(), want)
	}
	want := float64(usage.Maxrss) * 1024
	if got := after.GetSampleSum() - before.GetSampleSum(); got != want {
		t.Fatalf("RSS sample in bytes: got %g, want %g", got, want)
	}
}
