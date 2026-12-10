package executor

import (
	"os"
	"syscall"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var processPeakRSS = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "reproq_executor_process_peak_rss_bytes",
	Help:    "Peak resident memory reported by Linux wait accounting for each reaped task subprocess.",
	Buckets: prometheus.ExponentialBuckets(4*1024*1024, 2, 9),
})

func observeProcessPeakRSS(state *os.ProcessState) {
	if usage, ok := state.SysUsage().(*syscall.Rusage); ok && usage != nil && usage.Maxrss > 0 {
		processPeakRSS.Observe(float64(usage.Maxrss) * 1024)
	}
}
