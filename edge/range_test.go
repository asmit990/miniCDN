package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseRange(t *testing.T) {
	tests := []struct {
		name          string
		header        string
		total         int64
		wantStart     int64
		wantEnd       int64
		wantIsRange   bool
		wantUnsatisfy bool
	}{
		{"empty", "", 100, 0, 0, false, false},
		{"explicit", "bytes=0-9", 100, 0, 9, true, false},
		{"middle", "bytes=10-19", 100, 10, 19, true, false},
		{"open-end", "bytes=90-", 100, 90, 99, true, false},
		{"suffix", "bytes=-15", 100, 85, 99, true, false},
		{"clamp-end", "bytes=90-500", 100, 90, 99, true, false},
		{"out-of-bounds", "bytes=100-110", 100, 0, 0, false, true},
		{"inverted", "bytes=20-10", 100, 0, 0, false, true},
		{"multi-range-fallback", "bytes=0-1,5-6", 100, 0, 0, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, e, isR, unsat := parseRange(tt.header, tt.total)
			if s != tt.wantStart || e != tt.wantEnd || isR != tt.wantIsRange || unsat != tt.wantUnsatisfy {
				t.Fatalf("got (%d, %d, %v, %v), want (%d, %d, %v, %v)",
					s, e, isR, unsat, tt.wantStart, tt.wantEnd, tt.wantIsRange, tt.wantUnsatisfy)
			}
		})
	}
}

func TestWriteRangeOrFull_PartialContent(t *testing.T) {
	payload := []byte("0123456789abcdef")
	req := httptest.NewRequest(http.MethodGet, "/file/video.mp4", nil)
	req.Header.Set("Range", "bytes=4-9")
	rec := httptest.NewRecorder()

	writeRangeOrFull(rec, req, payload, "video/mp4", false)

	if rec.Code != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes 4-9/16" {
		t.Fatalf("unexpected Content-Range: %q", got)
	}
	if got := rec.Header().Get("Accept-Ranges"); got != "bytes" {
		t.Fatalf("expected Accept-Ranges: bytes, got %q", got)
	}
	if !bytes.Equal(rec.Body.Bytes(), []byte("456789")) {
		t.Fatalf("unexpected body: %q", rec.Body.String())
	}
}

func TestWriteRangeOrFull_Unsatisfiable(t *testing.T) {
	payload := []byte("0123456789")
	req := httptest.NewRequest(http.MethodGet, "/file/video.mp4", nil)
	req.Header.Set("Range", "bytes=50-60")
	rec := httptest.NewRecorder()

	writeRangeOrFull(rec, req, payload, "video/mp4", false)

	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("expected 416, got %d", rec.Code)
	}
	if got := rec.Header().Get("Content-Range"); got != "bytes */10" {
		t.Fatalf("unexpected Content-Range: %q", got)
	}
}
