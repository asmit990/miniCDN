package main

import (
	"bytes"
	"edge/cache"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newTestServer(originURL string, ttl, stale time.Duration) *Server {
	c := cache.NewCache(10*1024*1024, ttl, stale)
	mux := http.NewServeMux()
	s := &Server{
		cache: c,
		config: Config{
			OriginURL:     originURL,
			CacheSize:     10 * 1024 * 1024,
			CacheTTL:      ttl,
			StaleDuration: stale,
		},
		mux: mux,
	}
	s.routes()
	return s
}

func makeTestPNGBytes(w, h int) []byte {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.NRGBA{R: 120, G: 200, B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	_ = png.Encode(&buf, img)
	return buf.Bytes()
}

func TestHandleGetFile_RangeAndTracing(t *testing.T) {
	payload := []byte("abcdefghijklmnopqrstuvwxyz")
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Trace-ID") == "" {
			t.Error("expected X-Trace-ID forwarded to origin")
		}
		w.Header().Set("X-Origin-Timing", "12.5ms")
		_, _ = w.Write(payload)
	}))
	defer originSrv.Close()

	srv := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)

	// 1. Cold miss with Range request
	req := httptest.NewRequest(http.MethodGet, "/file/sample.bin", nil)
	req.Header.Set("Range", "bytes=0-4")
	req.Header.Set("X-Trace-ID", "trace-123")
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec.Code)
	}
	if rec.Body.String() != "abcde" {
		t.Fatalf("expected 'abcde', got %q", rec.Body.String())
	}
	if rec.Header().Get("Content-Range") != "bytes 0-4/26" {
		t.Fatalf("unexpected Content-Range: %q", rec.Header().Get("Content-Range"))
	}
	if rec.Header().Get("X-Trace-ID") != "trace-123" {
		t.Fatalf("expected X-Trace-ID trace-123, got %q", rec.Header().Get("X-Trace-ID"))
	}
	if rec.Header().Get("X-Origin-Timing") != "12.5ms" {
		t.Fatalf("expected X-Origin-Timing 12.5ms, got %q", rec.Header().Get("X-Origin-Timing"))
	}
	if rec.Header().Get("X-Edge-Timing") == "" {
		t.Fatal("expected X-Edge-Timing header")
	}

	// 2. Subsequent Range request is served as cache HIT
	req2 := httptest.NewRequest(http.MethodGet, "/file/sample.bin", nil)
	req2.Header.Set("Range", "bytes=23-")
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)

	if rec2.Code != http.StatusPartialContent {
		t.Fatalf("expected 206 on cache hit, got %d", rec2.Code)
	}
	if rec2.Body.String() != "xyz" {
		t.Fatalf("expected 'xyz', got %q", rec2.Body.String())
	}
	if rec2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected X-Cache HIT, got %q", rec2.Header().Get("X-Cache"))
	}
}

func TestHandleGetFile_ImageOptimization(t *testing.T) {
	pngBytes := makeTestPNGBytes(200, 100)
	var originCalls atomic.Int32
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		_, _ = w.Write(pngBytes)
	}))
	defer originSrv.Close()

	srv := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)

	// 1. Optimized request -> MISS, caches both raw and resized variant
	req := httptest.NewRequest(http.MethodGet, "/file/pic.png?w=50", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Header().Get("X-Image-Optimized") != "true" {
		t.Fatalf("expected X-Image-Optimized=true, got %q", rec.Header().Get("X-Image-Optimized"))
	}
	img, _, err := image.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("failed to decode optimized response: %v", err)
	}
	if img.Bounds().Dx() != 50 || img.Bounds().Dy() != 25 {
		t.Fatalf("expected 50x25, got %dx%d", img.Bounds().Dx(), img.Bounds().Dy())
	}

	// 2. Same optimized request -> HIT from variant cache
	req2 := httptest.NewRequest(http.MethodGet, "/file/pic.png?w=50", nil)
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, req2)
	if rec2.Header().Get("X-Cache") != "HIT" || rec2.Header().Get("X-Image-Optimized") != "true" {
		t.Fatalf("expected HIT + optimized, got cache=%q opt=%q", rec2.Header().Get("X-Cache"), rec2.Header().Get("X-Image-Optimized"))
	}
	if originCalls.Load() != 1 {
		t.Fatalf("expected 1 origin call total, got %d", originCalls.Load())
	}
}

func TestHandleGetFile_NegativeCacheAndRevalidationDedup(t *testing.T) {
	var missingCalls atomic.Int32
	var staleCalls atomic.Int32
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/origin/does-not-exist.txt" {
			missingCalls.Add(1)
			http.NotFound(w, r)
			return
		}
		staleCalls.Add(1)
		time.Sleep(40 * time.Millisecond)
		_, _ = w.Write([]byte("refreshed"))
	}))
	defer originSrv.Close()

	srv := newTestServer(originSrv.URL, 30*time.Millisecond, 200*time.Millisecond)

	// Negative cache test
	for i := 0; i < 3; i++ {
		req := httptest.NewRequest(http.MethodGet, "/file/does-not-exist.txt", nil)
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("expected 404, got %d", rec.Code)
		}
	}
	if missingCalls.Load() != 1 {
		t.Fatalf("expected negative cache to limit origin 404 calls to 1, got %d", missingCalls.Load())
	}

	// Stale revalidation deduplication test
	srv.cache.Set("stale.txt", []byte("initial"))
	time.Sleep(45 * time.Millisecond) // now in stale window

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodGet, "/file/stale.txt", nil)
			rec := httptest.NewRecorder()
			srv.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Errorf("expected 200 for stale hit, got %d", rec.Code)
			}
		}()
	}
	wg.Wait()
	time.Sleep(80 * time.Millisecond) // allow background goroutine to finish

	if staleCalls.Load() != 1 {
		t.Fatalf("expected deduplicated background revalidation (1 origin call), got %d", staleCalls.Load())
	}
}

func TestHandleGetFile_TieredL1L2Cache(t *testing.T) {
	var originCalls atomic.Int32
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		switch r.URL.Path {
		case "/origin/first.bin":
			_, _ = w.Write([]byte("123456"))
		case "/origin/second.bin":
			_, _ = w.Write([]byte("abcdef"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer originSrv.Close()

	l2, err := cache.NewDiskCache(t.TempDir(), 4096, 5*time.Second, 5*time.Second)
	if err != nil {
		t.Fatalf("NewDiskCache failed: %v", err)
	}
	// Tiny L1 (8 bytes) so second.bin evicts first.bin into L2 disk
	c := cache.NewCache(8, 5*time.Second, 5*time.Second)
	c.SetL2(l2)
	mux := http.NewServeMux()
	srv := &Server{
		cache:  c,
		config: Config{OriginURL: originSrv.URL, CacheSize: 8, CacheTTL: 5 * time.Second, StaleDuration: 5 * time.Second},
		mux:    mux,
	}
	srv.routes()

	// 1. Fetch first.bin -> ORIGIN MISS
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/file/first.bin", nil))
	if rec1.Header().Get("X-Cache") != "MISS" || rec1.Header().Get("X-Cache-Tier") != "ORIGIN" {
		t.Fatalf("expected MISS/ORIGIN, got %q/%q", rec1.Header().Get("X-Cache"), rec1.Header().Get("X-Cache-Tier"))
	}

	// 2. Fetch second.bin -> ORIGIN MISS, evicts first.bin to L2 disk
	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/file/second.bin", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec2.Code)
	}

	// 3. Fetch first.bin again -> HIT from L2 disk (no extra origin call!)
	rec3 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/file/first.bin", nil))
	if rec3.Header().Get("X-Cache") != "HIT" || rec3.Header().Get("X-Cache-Tier") != "L2" {
		t.Fatalf("expected HIT/L2, got %q/%q", rec3.Header().Get("X-Cache"), rec3.Header().Get("X-Cache-Tier"))
	}
	if rec3.Body.String() != "123456" {
		t.Fatalf("unexpected body from L2: %q", rec3.Body.String())
	}
	if originCalls.Load() != 2 {
		t.Fatalf("expected 2 total origin calls, got %d", originCalls.Load())
	}
}

func TestHandleGetFile_StaleIfError(t *testing.T) {
	var failOrigin atomic.Bool
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failOrigin.Load() {
			http.Error(w, "origin down", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("cached-before-outage"))
	}))
	defer originSrv.Close()

	srv := newTestServer(originSrv.URL, 25*time.Millisecond, 25*time.Millisecond)
	srv.cache.SetStaleIfError(500 * time.Millisecond)

	// 1. Prime cache
	rec1 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/file/outage-asset.txt", nil))
	if rec1.Code != http.StatusOK || rec1.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected initial 200 MISS, got %d %q", rec1.Code, rec1.Header().Get("X-Cache"))
	}

	// 2. Expire past TTL + Stale, and simulate Origin outage
	time.Sleep(70 * time.Millisecond)
	failOrigin.Store(true)

	rec2 := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/file/outage-asset.txt", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("expected 200 via stale-if-error, got %d", rec2.Code)
	}
	if rec2.Header().Get("X-Cache") != "STALE-IF-ERROR" {
		t.Fatalf("expected X-Cache=STALE-IF-ERROR, got %q", rec2.Header().Get("X-Cache"))
	}
	if rec2.Header().Get("Warning") == "" {
		t.Fatal("expected Warning header on stale-if-error response")
	}
	if rec2.Body.String() != "cached-before-outage" {
		t.Fatalf("unexpected body: %q", rec2.Body.String())
	}
}

func TestHandleGetFile_OriginShield(t *testing.T) {
	var originCalls atomic.Int32
	originSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originCalls.Add(1)
		_, _ = w.Write([]byte("shielded-payload"))
	}))
	defer originSrv.Close()

	// Start a Shield edge node backed by Origin
	shieldEdge := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)
	shieldHTTP := httptest.NewServer(shieldEdge.Handler())
	defer shieldHTTP.Close()

	// Two regional edges pointing to the same Shield
	mumbai := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)
	mumbai.config.ShieldURL = shieldHTTP.URL

	nyc := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)
	nyc.config.ShieldURL = shieldHTTP.URL

	// 1. Mumbai misses locally -> fetches through Shield -> hits Origin once
	rec1 := httptest.NewRecorder()
	mumbai.Handler().ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/file/shared.bin", nil))
	if rec1.Code != http.StatusOK || rec1.Body.String() != "shielded-payload" {
		t.Fatalf("expected 200 shielded-payload from mumbai, got %d %q", rec1.Code, rec1.Body.String())
	}
	if rec1.Header().Get("X-Origin-Source") != "SHIELD" {
		t.Fatalf("expected X-Origin-Source=SHIELD, got %q", rec1.Header().Get("X-Origin-Source"))
	}

	// 2. NYC misses locally -> hits warm Shield -> 0 extra Origin calls!
	rec2 := httptest.NewRecorder()
	nyc.Handler().ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/file/shared.bin", nil))
	if rec2.Code != http.StatusOK || rec2.Body.String() != "shielded-payload" {
		t.Fatalf("expected 200 shielded-payload from nyc, got %d %q", rec2.Code, rec2.Body.String())
	}
	if originCalls.Load() != 1 {
		t.Fatalf("expected Origin Shield to coalesce PoP misses to 1 origin call, got %d", originCalls.Load())
	}

	// 3. Shield fallback when Shield is down -> falls back directly to Origin
	brokenShield := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "shield unavailable", http.StatusBadGateway)
	}))
	defer brokenShield.Close()

	london := newTestServer(originSrv.URL, 5*time.Second, 5*time.Second)
	london.config.ShieldURL = brokenShield.URL

	rec3 := httptest.NewRecorder()
	london.Handler().ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/file/fallback.bin", nil))
	if rec3.Code != http.StatusOK || rec3.Header().Get("X-Origin-Source") != "ORIGIN" {
		t.Fatalf("expected direct ORIGIN fallback on shield error, got %d source=%q", rec3.Code, rec3.Header().Get("X-Origin-Source"))
	}
}
