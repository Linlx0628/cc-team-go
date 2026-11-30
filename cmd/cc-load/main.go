// Command cc-load is a small load generator for the CC Team gateway.
//
// It sends N requests with a configurable concurrency against a gateway
// instance, reports latency percentiles and throughput, and is intended for
// pre-release capacity checks (data plane) as well as regression comparisons
// between the Node.js and Go implementations.
package main

import (
	"bytes"
	"crypto/tls"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

type result struct {
	latency time.Duration
	bytes   int64
	err     error
}

func main() {
	url := flag.String("url", "http://127.0.0.1:6789/v1/messages", "target URL")
	key := flag.String("key", "", "virtual key (jx-...)")
	profile := flag.String("profile", "", "optional profile suffix (adds /<suffix> prefix when url has no suffix)")
	model := flag.String("model", "glm-4-plus", "model to request")
	requests := flag.Int("n", 200, "total requests")
	concurrency := flag.Int("c", 20, "concurrent requests")
	stream := flag.Bool("stream", false, "use streaming (SSE)")
	maxTokens := flag.Int("max-tokens", 16, "max tokens per response")
	timeout := flag.Duration("timeout", 120*time.Second, "per-request timeout")
	noGzip := flag.Bool("no-gzip", false, "disable transparent gzip (send no Accept-Encoding) for bandwidth comparison")
	insecure := flag.Bool("insecure", false, "skip TLS certificate verification (self-signed LB certs)")
	flag.Parse()
	if *key == "" {
		fmt.Fprintln(os.Stderr, "missing -key")
		os.Exit(2)
	}
	target := *url
	if *profile != "" {
		// /v1/messages -> /<profile>/v1/messages without touching the host.
		if i := strings.Index(target, "/v1/"); i > 0 {
			target = target[:i] + "/" + *profile + target[i:]
		}
	}
	if *concurrency <= 0 || *requests <= 0 || *concurrency > *requests {
		fmt.Fprintln(os.Stderr, "invalid concurrency/requests")
		os.Exit(2)
	}

	payload := []byte(fmt.Sprintf(
		`{"model":%q,"max_tokens":%d,"stream":%t,"messages":[{"role":"user","content":"ping"}]}`,
		*model, *maxTokens, *stream))

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DisableCompression = *noGzip
	transport.ForceAttemptHTTP2 = true
	if *insecure {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test-only flag
	}
	client := &http.Client{Timeout: *timeout, Transport: transport}
	results := make([]result, *requests)
	jobs := make(chan int)
	var wg sync.WaitGroup
	start := time.Now()
	for i := 0; i < *concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				t0 := time.Now()
				req, err := http.NewRequest(http.MethodPost, target, bytes.NewReader(payload))
				if err != nil {
					results[idx] = result{err: err}
					continue
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+*key)
				resp, err := client.Do(req)
				if err != nil {
					results[idx] = result{latency: time.Since(t0), err: err}
					continue
				}
				n, _ := io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode >= 400 {
					err = fmt.Errorf("status %d", resp.StatusCode)
				}
				results[idx] = result{latency: time.Since(t0), bytes: n, err: err}
			}
		}()
	}
	for i := 0; i < *requests; i++ {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	elapsed := time.Since(start)

	latencies := make([]time.Duration, 0, len(results))
	var failures int
	var bodyBytes int64
	for _, r := range results {
		if r.err != nil {
			failures++
			continue
		}
		latencies = append(latencies, r.latency)
		bodyBytes += r.bytes
	}
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	p := func(q float64) time.Duration {
		if len(latencies) == 0 {
			return 0
		}
		idx := int(float64(len(latencies)-1) * q)
		return latencies[idx]
	}
	fmt.Printf("target=%s\n", target)
	fmt.Printf("requests=%d concurrency=%d failures=%d elapsed=%s throughput=%.1f rps\n",
		*requests, *concurrency, failures, elapsed.Round(time.Millisecond),
		float64(len(latencies))/elapsed.Seconds())
	fmt.Printf("body_bytes_total=%d body_bytes_avg=%.0f\n", bodyBytes, func() float64 {
		if len(latencies) == 0 {
			return 0
		}
		return float64(bodyBytes) / float64(len(latencies))
	}())
	fmt.Printf("latency p50=%s p90=%s p95=%s p99=%s max=%s\n",
		p(0.50).Round(time.Millisecond), p(0.90).Round(time.Millisecond),
		p(0.95).Round(time.Millisecond), p(0.99).Round(time.Millisecond),
		p(1.0).Round(time.Millisecond))
	if failures > 0 {
		os.Exit(1)
	}
}
