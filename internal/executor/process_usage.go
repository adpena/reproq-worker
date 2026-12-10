package executor

import (
	"os"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var processCPUTime = promauto.NewHistogram(prometheus.HistogramOpts{
	Name:    "reproq_executor_process_cpu_seconds",
	Help:    "User and system CPU time reported by the OS when reaping each task subprocess.",
	Buckets: prometheus.DefBuckets,
})

func observeProcessUsage(state *os.ProcessState) {
	if state == nil {
		return
	}
	processCPUTime.Observe((state.UserTime() + state.SystemTime()).Seconds())
	observeProcessPeakRSS(state)
}
