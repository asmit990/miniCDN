package metrics

import (
	"sync/atomic"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

var (
	CacheHits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_cache_hits_total",
		Help: "Total cache hits",
	})

	L2CacheHits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_l2_cache_hits_total",
		Help: "Total L2 disk cache hits",
	})

	StaleIfErrorHits = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_stale_if_error_total",
		Help: "Total responses served stale due to upstream origin errors",
	})

	ShieldFetches = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_shield_fetches_total",
		Help: "Total upstream fetches served via Origin Shield",
	})

	CacheMisses = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_cache_misses_total",
		Help: "Total cache misses",
	})

	Evictions = promauto.NewCounter(prometheus.CounterOpts{
		Name: "cdn_evictions_total",
		Help: "Total cache evictions",
	})

	CacheSizeBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cdn_cache_size_bytes",
		Help: "Current L1 cache size in bytes",
	})

	L2CacheSizeBytes = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cdn_l2_cache_size_bytes",
		Help: "Current L2 disk cache size in bytes",
	})

	CacheHitRate = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cdn_cache_hit_rate",
		Help: "Cache hit rate",
	})

	ActiveConnections = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "cdn_active_connections",
		Help: "Active connections",
	})

	OriginFetchDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "cdn_origin_fetch_duration_seconds",
		Help:    "Time taken to fetch from origin",
		Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1.0, 2.0},
	})

	RequestDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "cdn_request_duration_seconds",
		Help:    "Total request duration",
		Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1.0},
	})
)

var totalHits atomic.Uint64
var totalMisses atomic.Uint64

func RecordHit() {
	CacheHits.Inc()
	totalHits.Add(1)
	updateRate()
}

func RecordMiss() {
	CacheMisses.Inc()
	totalMisses.Add(1)
	updateRate()
}

func RecordEviction() {
	Evictions.Inc()
}

func RecordL2Hit() {
	L2CacheHits.Inc()
}

func RecordStaleIfError() {
	StaleIfErrorHits.Inc()
}

func RecordShieldFetch() {
	ShieldFetches.Inc()
}

func updateRate() {
	hits := totalHits.Load()
	misses := totalMisses.Load()
	total := hits + misses
	if total == 0 {
		return
	}
	CacheHitRate.Set(float64(hits) / float64(total))
}
