package main

import (
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
)

// parseRange parses a single HTTP Range header ("bytes=start-end", "bytes=start-", or "bytes=-suffix").
// Multi-range requests fall back to serving the full 200 response (isRange=false).
func parseRange(rangeHeader string, totalSize int64) (start int64, end int64, isRange bool, unsatisfiable bool) {
	if rangeHeader == "" {
		return 0, 0, false, false
	}

	if !strings.HasPrefix(rangeHeader, "bytes=") {
		return 0, 0, false, false
	}

	spec := strings.TrimSpace(strings.TrimPrefix(rangeHeader, "bytes="))
	if spec == "" {
		return 0, 0, false, true
	}

	// Fall back to full response for multi-range headers
	if strings.Contains(spec, ",") {
		return 0, 0, false, false
	}

	parts := strings.SplitN(spec, "-", 2)
	if len(parts) != 2 {
		return 0, 0, false, true
	}

	if totalSize <= 0 {
		return 0, 0, false, true
	}

	startStr := strings.TrimSpace(parts[0])
	endStr := strings.TrimSpace(parts[1])

	if startStr == "" {
		// Suffix byte range: bytes=-N
		suffix, err := strconv.ParseInt(endStr, 10, 64)
		if err != nil || suffix <= 0 {
			return 0, 0, false, true
		}
		if suffix >= totalSize {
			start = 0
		} else {
			start = totalSize - suffix
		}
		end = totalSize - 1
		return start, end, true, false
	}

	parsedStart, err := strconv.ParseInt(startStr, 10, 64)
	if err != nil || parsedStart < 0 || parsedStart >= totalSize {
		return 0, 0, false, true
	}
	start = parsedStart

	if endStr == "" {
		// Open-ended range: bytes=N-
		end = totalSize - 1
		return start, end, true, false
	}

	parsedEnd, err := strconv.ParseInt(endStr, 10, 64)
	if err != nil || parsedEnd < start {
		return 0, 0, false, true
	}
	if parsedEnd >= totalSize {
		parsedEnd = totalSize - 1
	}
	return start, parsedEnd, true, false
}

// writeRangeOrFull writes either a 206 Partial Content slice or the full response.
func writeRangeOrFull(w http.ResponseWriter, r *http.Request, data []byte, contentType string, acceptsGzip bool) {
	w.Header().Set("Accept-Ranges", "bytes")

	start, end, isRange, unsatisfiable := parseRange(r.Header.Get("Range"), int64(len(data)))
	if unsatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(data)))
		http.Error(w, "requested range not satisfiable", http.StatusRequestedRangeNotSatisfiable)
		return
	}

	if isRange {
		slice := data[start : end+1]
		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(len(slice)))
		w.WriteHeader(http.StatusPartialContent)
		if _, err := w.Write(slice); err != nil {
			log.Printf("failed writing range response: %v", err)
		}
		return
	}

	writeResponse(w, data, contentType, acceptsGzip)
}
