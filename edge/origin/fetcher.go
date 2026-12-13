package origin

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"golang.org/x/sync/singleflight"
)

var (
	group       singleflight.Group
	shieldGroup singleflight.Group
	cb          = New(5, 30*time.Second)
	shieldCB    = New(3, 15*time.Second)
	httpClient  = &http.Client{Timeout: 10 * time.Second}
)

var ErrNotFound = errors.New("file not found")

type fetchResult struct {
	data         []byte
	originTiming string
}

func Fetch(originURL string, key string, version string) ([]byte, error) {
	data, _, err := FetchWithTrace(originURL, key, version, "")
	return data, err
}

// FetchFromShield requests an asset from an upstream Origin Shield edge node,
// attaching X-Shield-Hop to prevent routing loops.
func FetchFromShield(shieldURL, key, version, traceID string) ([]byte, string, error) {
	fetchKey := key
	if version != "" {
		fetchKey = fmt.Sprintf("%s?v=%s", key, version)
	}

	targetURL := fmt.Sprintf("%s/file/%s", shieldURL, key)
	if version != "" {
		targetURL = fmt.Sprintf("%s/file/%s?v=%s", shieldURL, key, version)
	}

	return doCoalescedFetch(&shieldGroup, shieldCB, fetchKey, targetURL, key, version, traceID, map[string]string{
		"X-Shield-Hop": "1",
	})
}

func FetchWithTrace(originURL string, key string, version string, traceId string) ([]byte, string, error) {
	fetchKey := key
	if version != "" {
		fetchKey = fmt.Sprintf("%s?v=%s", key, version)
	}

	targetURL := fmt.Sprintf("%s/origin/%s", originURL, key)
	if version != "" {
		targetURL = fmt.Sprintf("%s/origin/%s?v=%s", originURL, key, version)
	}

	return doCoalescedFetch(&group, cb, fetchKey, targetURL, key, version, traceId, nil)
}

func doCoalescedFetch(
	sfGroup *singleflight.Group,
	breaker *CircuitBreaker,
	fetchKey, targetURL, key, version, traceID string,
	extraHeaders map[string]string,
) ([]byte, string, error) {
	result, err, _ := sfGroup.Do(fetchKey, func() (interface{}, error) {
		var fetchedBytes []byte
		var notFound bool
		var originTiming string

		cbErr := breaker.Call(func() error {
			req, err := http.NewRequest(http.MethodGet, targetURL, nil)
			if err != nil {
				return err
			}
			if traceID != "" {
				req.Header.Set("X-Trace-ID", traceID)
			}
			for k, v := range extraHeaders {
				req.Header.Set(k, v)
			}

			resp, err := httpClient.Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()

			originTiming = resp.Header.Get("X-Origin-Timing")

			if resp.StatusCode == http.StatusNotFound {
				notFound = true
				return nil
			}

			if resp.StatusCode >= 500 {
				return fmt.Errorf("upstream server error: %d", resp.StatusCode)
			}

			if resp.StatusCode >= 400 {
				return fmt.Errorf("upstream returned status %d", resp.StatusCode)
			}

			bytes, err := io.ReadAll(resp.Body)
			if err != nil {
				return err
			}

			fetchedBytes = bytes
			return nil
		})

		if cbErr != nil {
			return nil, cbErr
		}

		if notFound {
			if version != "" {
				return nil, fmt.Errorf("%w: %s (version %s)", ErrNotFound, key, version)
			}
			return nil, fmt.Errorf("%w: %s", ErrNotFound, key)
		}

		return fetchResult{
			data:         fetchedBytes,
			originTiming: originTiming,
		}, nil
	})

	if err != nil {
		return nil, "", err
	}

	res := result.(fetchResult)
	return res.data, res.originTiming, nil
}
