package main

import (
	"edge/cache"
	"edge/imaging"
	"edge/invalidation"
	"edge/metrics"
	"edge/origin"
	"edge/signing"
	"edge/tracing"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const negativeCacheTTL = 15 * time.Second

type Server struct {
	cache        *cache.Cache
	config       Config
	validator    *signing.Validator
	mux          *http.ServeMux
	revalidating sync.Map
}

func NewServer(cfg Config) *Server {
	c := cache.NewCache(cfg.CacheSize, cfg.CacheTTL, cfg.StaleDuration)
	c.SetOnEvict(metrics.RecordEviction)

	if cfg.L2CacheDir != "" && cfg.L2CacheSize > 0 {
		if disk, err := cache.NewDiskCache(cfg.L2CacheDir, cfg.L2CacheSize, cfg.CacheTTL, cfg.StaleDuration); err == nil {
			c.SetL2(disk)
			log.Printf("L2 disk cache enabled at %s (max %d MB)", cfg.L2CacheDir, cfg.L2CacheSize/(1024*1024))
		} else {
			log.Printf("L2 disk cache disabled (init failed: %v)", err)
		}
	}

	invalidation.StartSubscriber(cfg.RedisURL, c)

	var v *signing.Validator
	if cfg.SigningSecret != "" {
		v = signing.NewValidator(cfg.SigningSecret)
	}

	mux := http.NewServeMux()
	s := &Server{
		cache:     c,
		config:    cfg,
		validator: v,
		mux:       mux,
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("/file/", s.handleGetFile)
	s.mux.HandleFunc("/health", s.handleHealth)
	s.mux.Handle("/metrics", promhttp.Handler())
}

func (s *Server) Handler() http.Handler {
	return s.mux
}

func setCacheHeaders(w http.ResponseWriter, version string, etag string, stale bool) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	if version != "" {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		w.Header().Set("X-Version", version)
		return
	}
	if stale {
		w.Header().Set("Cache-Control", "public, max-age=3600, stale-while-revalidate=60")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	w.Header().Set("X-Version", "latest")
}

func (s *Server) finalizeTraceHeaders(w http.ResponseWriter, span *tracing.Span, start time.Time, status string, originTiming string) {
	span.Status = status
	span.End()
	elapsedMs := float64(time.Since(start).Microseconds()) / 1000.0
	w.Header().Set("X-Edge-Timing", fmt.Sprintf("%.2fms", elapsedMs))
	w.Header().Set("X-Edge-Status", status)
	if originTiming != "" {
		w.Header().Set("X-Origin-Timing", originTiming)
	}
}

func (s *Server) revalidateAsync(rawKey, version, cacheKey, variantKey string, imgParams *imaging.Params, traceID string) {
	dedupKey := cacheKey
	if variantKey != "" {
		dedupKey = variantKey
	}
	if _, alreadyRunning := s.revalidating.LoadOrStore(dedupKey, struct{}{}); alreadyRunning {
		return
	}

	go func() {
		defer s.revalidating.Delete(dedupKey)
		freshData, _, err := origin.FetchWithTrace(s.config.OriginURL, rawKey, version, traceID)
		if err != nil {
			log.Printf("REVALIDATION failed for %s: %v", dedupKey, err)
			return
		}

		s.cache.Set(cacheKey, freshData)
		if variantKey != "" && imgParams != nil && imaging.IsImage(http.DetectContentType(freshData)) {
			if optData, _, optErr := imaging.Optimize(freshData, imgParams); optErr == nil {
				s.cache.Set(variantKey, optData)
			}
		}
		metrics.CacheSizeBytes.Set(float64(s.cache.Used()))
		log.Printf("REVALIDATED %s successfully in background", dedupKey)
	}()
}

func (s *Server) updateCacheMetrics() {
	metrics.CacheSizeBytes.Set(float64(s.cache.Used()))
	if l2 := s.cache.L2(); l2 != nil {
		metrics.L2CacheSizeBytes.Set(float64(l2.Used()))
	}
}

func (s *Server) serveCachedItem(
	w http.ResponseWriter,
	r *http.Request,
	span *tracing.Span,
	start time.Time,
	data []byte,
	etag string,
	state cache.ItemState,
	tier cache.CacheTier,
	rawKey, version, cacheKey, variantKey string,
	imgParams *imaging.Params,
	traceID string,
	acceptsGzip bool,
	optimized bool,
) {
	status := "HIT"
	if state == cache.StateStale {
		status = "STALE"
		log.Printf("STALE %s [%s] | traceID=%s (triggering deduplicated background revalidation)", cacheKey, tier, traceID)
		w.Header().Set("X-Cache", "STALE")
		s.revalidateAsync(rawKey, version, cacheKey, variantKey, imgParams, traceID)
	} else {
		log.Printf("HIT  %s [%s] | traceID=%s", cacheKey, tier, traceID)
		w.Header().Set("X-Cache", "HIT")
	}
	if tier != cache.TierNone {
		w.Header().Set("X-Cache-Tier", string(tier))
	}
	if tier == cache.TierL2 {
		metrics.RecordL2Hit()
	}

	if optimized {
		w.Header().Set("X-Image-Optimized", "true")
	}

	metrics.RecordHit()
	s.updateCacheMetrics()
	setCacheHeaders(w, version, etag, state == cache.StateStale)
	s.finalizeTraceHeaders(w, span, start, status, "")

	// 304 Not Modified — client already has this version
	if etag != "" && r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	contentType := http.DetectContentType(data)
	writeRangeOrFull(w, r, data, contentType, acceptsGzip)
}

func (s *Server) handleGetFile(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	metrics.ActiveConnections.Inc()
	defer metrics.ActiveConnections.Dec()
	defer func() {
		metrics.RequestDuration.Observe(time.Since(start).Seconds())
	}()

	traceID := r.Header.Get("X-Trace-ID")
	if traceID == "" {
		traceID = r.Header.Get("X-Request-ID")
	}
	span := tracing.NewSpan(traceID, "edge")
	if traceID == "" {
		traceID = span.SpanID
		span.TraceID = traceID
	}
	w.Header().Set("X-Trace-ID", traceID)
	w.Header().Set("X-Request-ID", traceID)

	rawKey := strings.TrimPrefix(r.URL.Path, "/file/")
	if rawKey == "" {
		s.finalizeTraceHeaders(w, span, start, "ERROR", "")
		http.Error(w, "missing file key", http.StatusBadRequest)
		return
	}

	// Signed URL validation — only triggered when token query param is present
	tokenParam := r.URL.Query().Get("token")
	expiresParam := r.URL.Query().Get("expires")
	if tokenParam != "" {
		if s.validator == nil {
			s.finalizeTraceHeaders(w, span, start, "ERROR", "")
			http.Error(w, "token validation not configured", http.StatusForbidden)
			return
		}
		if !s.validator.Validate(rawKey, tokenParam, expiresParam) {
			s.finalizeTraceHeaders(w, span, start, "ERROR", "")
			http.Error(w, "invalid or expired signed URL", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Signed", "true")
		w.Header().Set("X-Signed-Expires", expiresParam)
	}

	version := r.URL.Query().Get("v")
	cacheKey := rawKey
	if version != "" {
		cacheKey = fmt.Sprintf("%s?v=%s", rawKey, version)
	}

	imgParams := imaging.ParseParams(r.URL.Query())
	imgSuffix := imaging.CacheKeySuffix(imgParams)
	isOptimized := imgParams != nil && imgSuffix != ""
	variantKey := ""
	if isOptimized {
		variantKey = cacheKey + imgSuffix
	}

	acceptsGzip := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")

	if isOptimized {
		if optData, optETag, optState, optTier := s.cache.GetWithTier(variantKey); optState != cache.StateMiss {
			s.serveCachedItem(w, r, span, start, optData, optETag, optState, optTier,
				rawKey, version, cacheKey, variantKey, imgParams, traceID, acceptsGzip, true)
			return
		}
	}

	if rawData, rawETag, rawState, rawTier := s.cache.GetWithTier(cacheKey); rawState != cache.StateMiss {
		if isOptimized && imaging.IsImage(http.DetectContentType(rawData)) {
			if optData, optCT, err := imaging.Optimize(rawData, imgParams); err == nil {
				s.cache.Set(variantKey, optData)
				_, optETag, _ := s.cache.Get(variantKey)
				metrics.RecordMiss()
				s.updateCacheMetrics()
				w.Header().Set("X-Cache", "MISS")
				w.Header().Set("X-Cache-Tier", string(rawTier))
				w.Header().Set("X-Image-Optimized", "true")
				setCacheHeaders(w, version, optETag, false)
				s.finalizeTraceHeaders(w, span, start, "MISS", "")
				writeRangeOrFull(w, r, optData, optCT, acceptsGzip)
				return
			} else {
				log.Printf("image optimization failed for %s: %v (serving original)", cacheKey, err)
			}
		}

		s.serveCachedItem(w, r, span, start, rawData, rawETag, rawState, rawTier,
			rawKey, version, cacheKey, "", nil, traceID, acceptsGzip, false)
		return
	}

	if s.cache.IsNotFound(cacheKey) {
		log.Printf("NEGATIVE HIT %s | traceID=%s", cacheKey, traceID)
		metrics.RecordMiss()
		w.Header().Set("X-Cache", "NEGATIVE-HIT")
		s.finalizeTraceHeaders(w, span, start, "MISS", "")
		http.Error(w, "file not found", http.StatusNotFound)
		return
	}

	log.Printf("MISS %s | traceID=%s", cacheKey, traceID)
	metrics.RecordMiss()

	fetchStart := time.Now()
	data, originTiming, err := origin.FetchWithTrace(s.config.OriginURL, rawKey, version, traceID)
	metrics.OriginFetchDuration.Observe(time.Since(fetchStart).Seconds())

	if err != nil {
		s.finalizeTraceHeaders(w, span, start, "ERROR", originTiming)
		if errors.Is(err, origin.ErrNotFound) {
			s.cache.SetNotFound(cacheKey, negativeCacheTTL)
			http.Error(w, err.Error(), http.StatusNotFound)
			return
		}
		if errors.Is(err, origin.ErrOpen) {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}

	s.cache.Set(cacheKey, data)

	serveData := data
	serveKey := cacheKey
	contentType := http.DetectContentType(data)

	if isOptimized && imaging.IsImage(contentType) {
		if optData, optCT, optErr := imaging.Optimize(data, imgParams); optErr == nil {
			s.cache.Set(variantKey, optData)
			serveData = optData
			serveKey = variantKey
			contentType = optCT
			w.Header().Set("X-Image-Optimized", "true")
		} else {
			log.Printf("image optimization failed for %s: %v (serving original)", cacheKey, optErr)
		}
	}

	s.updateCacheMetrics()
	_, etag, _ := s.cache.Get(serveKey)

	w.Header().Set("X-Cache", "MISS")
	w.Header().Set("X-Cache-Tier", "ORIGIN")
	setCacheHeaders(w, version, etag, false)
	s.finalizeTraceHeaders(w, span, start, "MISS", originTiming)

	writeRangeOrFull(w, r, serveData, contentType, acceptsGzip)
}

func writeResponse(w http.ResponseWriter, data []byte, contentType string, acceptsGzip bool) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Vary", "Accept-Encoding")

	if acceptsGzip && isCompressible(contentType) {
		compressed, err := gzipCompress(data)
		if err == nil {
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(compressed)
			return
		}
		log.Printf("gzip compression failed: %v", err)
	}

	w.Write(data)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(http.StatusOK)
	fmt.Fprintf(w, "ok")
}
