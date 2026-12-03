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

package client

import (
	"bytes"
	"fmt"
	"io"
	mathrand "math/rand"
	"net/http"
	"strconv"
	"time"

	log "github.com/sirupsen/logrus"
)

// statusAttempts is how often a deployment status update is sent before the client gives up.
const statusAttempts = 8

// backoff returns the wait before attempt n+1.
// It uses the server's Retry-After header if there is one.
// Otherwise it waits 5 s, doubling per attempt up to 60 s.
// Up to 5 s of random jitter is added, so that many clients do not retry at the same moment.
func backoff(n int, resp *http.Response, rng *mathrand.Rand) time.Duration {
	jitter := time.Duration(rng.Intn(5000)) * time.Millisecond
	if resp != nil {
		s, err := strconv.Atoi(resp.Header.Get("Retry-After"))
		if err == nil && s > 0 {
			return time.Duration(s)*time.Second + jitter
		}
	}
	d := 5 * time.Second << uint(n)
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	return d + jitter
}

// retryable reports whether a request that got this status code is worth sending again.
func retryable(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

// putStatus sends one deployment status.
// It retries rate limiting (429), server errors (5xx) and network errors, as a real device does.
// It returns errUnauthorized on 401.
func (c *Client) putStatus(statusURL string, body []byte, status string) error {
	var resp *http.Response
	for attempt := 0; attempt < statusAttempts; attempt++ {
		if attempt > 0 {
			time.Sleep(backoff(attempt-1, resp, c.rng))
		}
		req, err := http.NewRequest(http.MethodPut, c.Config.ServerURL+statusURL,
			bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Add("Content-Type", "application/json")
		req.Header.Add("Authorization", "Bearer "+c.JWTToken)
		start := time.Now()
		resp, err = http.DefaultClient.Do(req)
		if err != nil {
			log.Errorf("[%s] %s", c.MACAddress, err)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		log.Debugf("[%s] %-40s %d (%6d ms)", c.MACAddress, "deployment-status: "+status,
			resp.StatusCode, time.Since(start).Milliseconds())
		if resp.StatusCode == http.StatusUnauthorized {
			return errUnauthorized
		}
		if !retryable(resp.StatusCode) {
			return nil
		}
	}
	return fmt.Errorf("deployment status %q not accepted after %d attempts",
		status, statusAttempts)
}
