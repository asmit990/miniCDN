package origin

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"golang.org/x/sync/singleflight"
)

var group singleflight.Group
var cb = New(5, 30*time.Second)
var httpClient = &http.Client{Timeout: 10 * time.Second}

var ErrNotFound = errors.New("file not found")

type fetchResult struct {
	data         []byte
	originTiming string
}

func Fetch(originURL string, key string, version string) ([]byte, error) {
	data, _, err := FetchWithTrace(originURL, key, version, "")
	return data, err
}

func FetchWithTrace(originURL string, key string, version string, traceID string) ([]byte, string, error) {
	fetchKey := key
	if version != "" {
		fetchKey = fmt.Sprintf("%s?v=%s", key, version)
	}

	result, err, _ := group.Do(fetchKey, func() (interface{}, error) {
		var fetchedBytes []byte
		var notFound bool
		var originTiming string

		cbErr := cb.Call(func() error {
			url := fmt.Sprintf("%s/origin/%s", originURL, key)
			if version != "" {
				url = fmt.Sprintf("%s/origin/%s?v=%s", originURL, key, version)
			}

			req, err := http.NewRequest(http.MethodGet, url, nil)
			if err != nil {
				return err
			}
			if traceID != "" {
				req.Header.Set("X-Trace-ID", traceID)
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
				return fmt.Errorf("origin server error: %d", resp.StatusCode)
			}

			if resp.StatusCode >= 400 {
				return fmt.Errorf("origin returned status %d", resp.StatusCode)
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
