// Copyright 2026 Northern.tech AS
//
//    Licensed under the Apache License, Version 2.0 (the "License");
//    you may not use this file except in compliance with the License.
//    You may obtain a copy of the License at
//
//        http://www.apache.org/licenses/LICENSE-2.0
//
//    Unless required by applicable law or agreed to in writing, software
//    distributed under the License is distributed on an "AS IS" BASIS,
//    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
//    See the License for the specific language governing permissions and
//    limitations under the License.

// With --download, the client fetches the artifact during the "downloading" step.
// A deployment then loads the server's download path (ingress, API gateway, deployments
// service and object storage) the way real devices do. The bytes are thrown away.

package client

import (
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

const (
	// downloadAttempts is how often a download is tried before the device reports failure.
	downloadAttempts = 6
	// downloadStall aborts an attempt that received no data for this long.
	downloadStall = 120 * time.Second
	// statsInterval is the time between two "dlstats" log lines.
	statsInterval = 10 * time.Second
)

// Counters over all clients of the process, logged as one "dlstats" line.
var (
	statStarted atomic.Int64 // deployments received
	statActive  atomic.Int64 // downloads in progress
	statDone    atomic.Int64 // downloads completed
	statFailed  atomic.Int64 // downloads given up after all attempts
	statBytes   atomic.Int64 // artifact bytes received
	statRetry   atomic.Int64 // download attempts retried
	stat429     atomic.Int64 // 429 answers to download requests
	statStall   atomic.Int64 // attempts aborted after downloadStall without data
	statsOnce   sync.Once
)

// downloadClient opens a new connection for every download, as separate devices would.
var downloadClient = &http.Client{
	Transport: &http.Transport{
		DialContext: (&net.Dialer{
			Timeout:   30 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: true}, //nolint:gosec
		TLSHandshakeTimeout:   30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableKeepAlives:     true,
		DisableCompression:    true,
	},
}

// StartStatsLogger logs the download counters every statsInterval.
// The mib_s field is the rate received since the previous line.
func StartStatsLogger() {
	statsOnce.Do(func() {
		go func() {
			last, lastT := int64(0), time.Now()
			for range time.Tick(statsInterval) {
				b, now := statBytes.Load(), time.Now()
				rate := float64(b-last) / now.Sub(lastT).Seconds() / (1 << 20)
				last, lastT = b, now
				log.Infof("dlstats started=%d active=%d done=%d gaveup=%d "+
					"bytes=%d mib_s=%.2f retries=%d http_429=%d stalls=%d",
					statStarted.Load(), statActive.Load(), statDone.Load(),
					statFailed.Load(), b, rate, statRetry.Load(),
					stat429.Load(), statStall.Load())
			}
		}()
	})
}

// downloadArtifact reads uri and discards the data, at most rateKiB KiB/s (0 = unlimited).
// An attempt that breaks off in the middle is resumed with a Range request.
func (c *Client) downloadArtifact(uri string, rateKiB int) error {
	statActive.Add(1)
	defer statActive.Add(-1)
	start := time.Now()
	var got int64
	var lastErr error
	for attempt := 0; attempt < downloadAttempts; attempt++ {
		if attempt > 0 {
			statRetry.Add(1)
		}
		// downloadOnce has closed the body; resp is only read for its status and headers.
		pos, resp, err := c.downloadOnce(uri, got, rateKiB, start) //nolint:bodyclose
		got = pos
		if err == nil {
			statDone.Add(1)
			log.Debugf("[%s] %-40s %d bytes (%6d ms)", c.MACAddress, "download",
				got, time.Since(start).Milliseconds())
			return nil
		}
		lastErr = err
		// An answer that will not change, such as 403 for an expired link or 404, ends
		// the download. A connection that breaks off or stalls is retried.
		if resp != nil && resp.StatusCode != http.StatusOK &&
			resp.StatusCode != http.StatusPartialContent &&
			resp.StatusCode != http.StatusRequestedRangeNotSatisfiable &&
			!retryable(resp.StatusCode) {
			break
		}
		if attempt < downloadAttempts-1 {
			time.Sleep(backoff(attempt, resp, c.rng))
		}
	}
	statFailed.Add(1)
	return fmt.Errorf("download failed after %d bytes: %w", got, lastErr)
}

// downloadOnce makes one request from offset.
// It returns the position reached in the file.
func (c *Client) downloadOnce(uri string, offset int64, rateKiB int,
	start time.Time) (int64, *http.Response, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var stalled atomic.Bool
	stall := time.AfterFunc(downloadStall, func() { stalled.Store(true); cancel() })
	defer stall.Stop()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, uri, nil)
	if err != nil {
		return offset, nil, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	resp, err := downloadClient.Do(req)
	if err != nil {
		return offset, nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		stat429.Add(1)
		return offset, resp, fmt.Errorf("HTTP %d", resp.StatusCode)
	case resp.StatusCode == http.StatusOK && offset > 0:
		// The server ignored the Range header and sends the whole file again.
		offset = 0
	case resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent:
		return offset, resp, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	buf := make([]byte, 32<<10)
	var n int64
	for {
		k, rerr := resp.Body.Read(buf)
		if k > 0 {
			n += int64(k)
			statBytes.Add(int64(k))
			stall.Reset(downloadStall)
			if rateKiB > 0 {
				// Pace the whole download, over all attempts, to rateKiB.
				secs := float64(offset+n) / float64(rateKiB*1024)
				due := start.Add(time.Duration(secs * float64(time.Second)))
				if d := time.Until(due); d > 0 {
					time.Sleep(d)
				}
			}
		}
		if rerr == io.EOF {
			return offset + n, resp, nil
		}
		if rerr != nil {
			if stalled.Load() {
				statStall.Add(1)
				rerr = fmt.Errorf("no data for %s", downloadStall)
			}
			return offset + n, resp, rerr
		}
	}
}
