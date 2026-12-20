package storage

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// Usage is a storage snapshot for the capacity alert.
type Usage struct {
	Files int
	Bytes int64
}

// Prometheus gauges. Registered lazily (and tolerantly) because both binaries
// import this package and a duplicate registration must not panic the process.
var (
	registerOnce sync.Once
	usageBytes   = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "storage_usage_bytes",
		Help: "Bytes held in the local object store (spec §5.6: alert at 80% of the volume).",
	})
	usageFiles = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "storage_usage_files",
		Help: "Number of objects in the local object store.",
	})
)

// CollectUsage walks the store and publishes the gauges.
func CollectUsage(s Store) (Usage, error) {
	registerOnce.Do(func() {
		for _, c := range []prometheus.Collector{usageBytes, usageFiles} {
			if err := prometheus.Register(c); err != nil {
				// Already registered by the other binary in the same process
				// (tests) or by a previous call: keep the existing collector.
				if _, ok := err.(prometheus.AlreadyRegisteredError); !ok {
					panic(err)
				}
			}
		}
	})

	files, bytes, err := s.Usage()
	if err != nil {
		return Usage{}, err
	}
	usageFiles.Set(float64(files))
	usageBytes.Set(float64(bytes))
	return Usage{Files: files, Bytes: bytes}, nil
}

// CapacityAlert returns a human-readable warning when the store passes the
// fraction of the given volume size. The threshold is a percentage so the
// caller decides what "80%" means on its filesystem.
func CapacityAlert(used, volumeBytes int64, thresholdPct float64) (string, bool) {
	if volumeBytes <= 0 {
		return "", false
	}
	pct := float64(used) / float64(volumeBytes) * 100
	if pct < thresholdPct {
		return "", false
	}
	return "storage usage at " + formatPct(pct) + " of capacity", true
}

func formatPct(v float64) string {
	whole := int(v)
	frac := int((v - float64(whole)) * 10)
	return itoa(whole) + "." + itoa(frac) + "%"
}

func itoa(v int) string {
	if v == 0 {
		return "0"
	}
	var b []byte
	for v > 0 {
		b = append([]byte{byte('0' + v%10)}, b...)
		v /= 10
	}
	return string(b)
}
