package main

import (
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

const (
	// maxReadRetries excludes the initial GET.
	maxReadRetries = 2
	// initialRetryDelay is the minimum backoff before jitter.
	initialRetryDelay = 250 * time.Millisecond
	// Limit Retry-After seconds so conversion to time.Duration cannot overflow.
	retryAfterBitSize = 32
)

// The client's timeout covers all attempts and backoff. Never replay a write
// after an ambiguous response, especially a request to start a build.
type retryReads struct{ next http.RoundTripper }

func (t retryReads) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodGet || req.Body != nil {
		return t.next.RoundTrip(req)
	}
	for attempt := 0; ; attempt++ {
		resp, err := t.next.RoundTrip(req)
		if attempt >= maxReadRetries || req.Context().Err() != nil {
			return resp, err
		}
		delay := initialRetryDelay << attempt
		delay += rand.N(delay) // #nosec G404 -- Randomness only spreads GET retries over time.
		if err == nil {
			switch resp.StatusCode {
			case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
			default:
				return resp, nil
			}
			if hint := resp.Header.Get("Retry-After"); hint != "" {
				if seconds, e := strconv.ParseUint(hint, decimalBase, retryAfterBitSize); e == nil {
					delay = max(delay, time.Duration(seconds)*time.Second)
				} else if date, e := http.ParseTime(hint); e == nil {
					delay = max(delay, time.Until(date))
				}
			}
			if deadline, ok := req.Context().Deadline(); ok && delay >= time.Until(deadline) {
				return resp, nil
			}
			_ = resp.Body.Close()
		}
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(delay):
		}
	}
}
