package telemetry

import (
	"os"
	"runtime"
	"runtime/metrics"
	"time"
)

// processStart approximates the process start time: package initialisation runs
// within milliseconds of the exec.
var processStart = time.Now()

// heapSamples are the runtime/metrics read for gossip_go_memory_heap_bytes:
// heap objects plus heap spans not in use, as go_memstats_heap_inuse_bytes.
var heapSamples = []string{"/memory/classes/heap/objects:bytes", "/memory/classes/heap/unused:bytes"}

// ObserveProcess sets the process and runtime gauges (gossip_process_*,
// gossip_go_*) at every collection, so that they reach the OTLP reader, which
// does not see the Prometheus go_* and process_* collectors. A figure the
// platform cannot provide (open file descriptors outside Linux) has no series.
// Only the first call registers; a nil m does nothing.
func (m *Metrics) ObserveProcess() {
	if m == nil {
		return
	}
	first := false
	m.processOnce.Do(func() { first = true })
	if !first {
		return
	}
	samples := make([]metrics.Sample, len(heapSamples))
	for i, name := range heapSamples {
		samples[i].Name = name
	}
	m.set(mProcessStartTime, float64(processStart.UnixNano())/1e9, ConsumerNone)
	// Each series has the one label consumer=none: build the sets once, not per collection.
	openSet, maxSet := attrs(mProcessOpenFDs, []string{ConsumerNone}), attrs(mProcessMaxFDs, []string{ConsumerNone})
	goroutineSet, heapSet := attrs(mGoGoroutines, []string{ConsumerNone}), attrs(mGoMemoryHeap, []string{ConsumerNone})
	m.OnCollect(func() {
		if n, ok := openFDs(); ok {
			m.gauges[mProcessOpenFDs].set(openSet, float64(n))
		}
		if n, ok := maxFDs(); ok {
			m.gauges[mProcessMaxFDs].set(maxSet, float64(n))
		}
		m.gauges[mGoGoroutines].set(goroutineSet, float64(runtime.NumGoroutine()))
		metrics.Read(samples)
		var heap uint64
		for _, s := range samples {
			if s.Value.Kind() == metrics.KindUint64 {
				heap += s.Value.Uint64()
			}
		}
		m.gauges[mGoMemoryHeap].set(heapSet, float64(heap))
	})
}

// openFDs counts the entries of /proc/self/fd (Linux only).
func openFDs() (int, bool) {
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return 0, false
	}
	defer func() { _ = d.Close() }()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return 0, false
	}
	return len(names), true
}
