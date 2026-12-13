package main

import (
	"os"
	"strconv"
	"time"
)

type Config struct {
	Port                 string
	CacheSize            int64
	L2CacheDir           string
	L2CacheSize          int64
	OriginURL            string
	ShieldURL            string
	RedisURL             string
	CacheTTL             time.Duration
	StaleDuration        time.Duration
	StaleIfErrorDuration time.Duration
	SigningSecret        string
}

func DefaultConfig() Config {
	port := os.Getenv("PORT")
	if port == "" {
		port = ":8081"
	}

	originURL := os.Getenv("ORIGIN_URL")
	if originURL == "" {
		originURL = "http://localhost:3000"
	}

	redisURL := os.Getenv("REDIS_URL")
	if redisURL == "" {
		redisURL = "localhost:6379"
	}

	ttlSeconds := 300 // 5 minutes default
	if v := os.Getenv("CACHE_TTL_SECONDS"); v != "" {
		if s, err := strconv.Atoi(v); err == nil && s > 0 {
			ttlSeconds = s
		}
	}

	staleSeconds := 60 // 1 minute default
	if v := os.Getenv("CACHE_STALE_SECONDS"); v != "" {
		if s, err := strconv.Atoi(v); err == nil && s >= 0 {
			staleSeconds = s
		}
	}

	staleIfErrorSeconds := 86400 // 24 hours default for RFC 5861 stale-if-error
	if v := os.Getenv("CACHE_STALE_IF_ERROR_SECONDS"); v != "" {
		if s, err := strconv.Atoi(v); err == nil && s >= 0 {
			staleIfErrorSeconds = s
		}
	}

	shieldURL := os.Getenv("SHIELD_URL")

	cacheSizeMB := int64(500)
	if v := os.Getenv("CACHE_SIZE_MB"); v != "" {
		if s, err := strconv.ParseInt(v, 10, 64); err == nil && s > 0 {
			cacheSizeMB = s
		}
	}

	l2Dir, l2Set := os.LookupEnv("L2_CACHE_DIR")
	if !l2Set {
		l2Dir = "/tmp/mini-cdn-l2"
	}

	l2SizeMB := int64(2048) 
	if v := os.Getenv("L2_CACHE_SIZE_MB"); v != "" {
		if s, err := strconv.ParseInt(v, 10, 64); err == nil && s >= 0 {
			l2SizeMB = s
		}
	}

	signingSecret := os.Getenv("CDN_SIGNING_SECRET")

	return Config{
		Port:                 port,
		CacheSize:            cacheSizeMB * 1024 * 1024,
		L2CacheDir:           l2Dir,
		L2CacheSize:          l2SizeMB * 1024 * 1024,
		OriginURL:            originURL,
		ShieldURL:            shieldURL,
		RedisURL:             redisURL,
		CacheTTL:             time.Duration(ttlSeconds) * time.Second,
		StaleDuration:        time.Duration(staleSeconds) * time.Second,
		StaleIfErrorDuration: time.Duration(staleIfErrorSeconds) * time.Second,
		SigningSecret:        signingSecret,
	}
}
