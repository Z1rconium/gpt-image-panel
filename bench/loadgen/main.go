// Dependency-free keep-alive HTTP load generator.
//
// Drives a fixed path list against a running server and reports latency
// percentiles per path as JSON lines, so several refs can be compared under the
// same client and concurrency. Used by bench/backend-http.sh.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

type result struct {
	Label string  `json:"label"`
	Path  string  `json:"path"`
	N     int     `json:"n"`
	Errs  int     `json:"errs"`
	P50   float64 `json:"p50_ms"`
	P95   float64 `json:"p95_ms"`
	P99   float64 `json:"p99_ms"`
	Mean  float64 `json:"mean_ms"`
}

type pathsFlag []string

func (p *pathsFlag) String() string { return fmt.Sprint([]string(*p)) }

func (p *pathsFlag) Set(v string) error {
	*p = append(*p, v)
	return nil
}

func pct(sorted []float64, q float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	return sorted[int(float64(len(sorted)-1)*q)]
}

func main() {
	base := flag.String("base", "http://127.0.0.1:19100", "base URL of the server under test")
	label := flag.String("label", "run", "label echoed on every result row")
	n := flag.Int("n", 300, "measured requests per path")
	c := flag.Int("c", 2, "concurrency")
	warmup := flag.Int("warmup", 20, "warmup requests per path (excluded from the percentiles)")
	var paths pathsFlag
	flag.Var(&paths, "path", "request path (repeatable)")
	flag.Parse()

	if len(paths) == 0 {
		fmt.Fprintln(os.Stderr, "at least one --path is required")
		os.Exit(2)
	}

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        256,
			MaxIdleConnsPerHost: 256,
			MaxConnsPerHost:     256,
			// The API already gzips responses we care about; compression off keeps
			// the client cost out of both sides of the comparison.
			DisableCompression: true,
		},
	}

	enc := json.NewEncoder(os.Stdout)
	for _, path := range paths {
		url := *base + path
		for i := 0; i < *warmup; i++ {
			if resp, err := client.Get(url); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}

		latencies := make([]float64, *n)
		errCount := 0
		var mu sync.Mutex
		var wg sync.WaitGroup
		jobs := make(chan int)
		for w := 0; w < *c; w++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range jobs {
					start := time.Now()
					resp, err := client.Get(url)
					if err != nil {
						mu.Lock()
						errCount++
						mu.Unlock()
						continue
					}
					// Drain so the connection returns to the keep-alive pool.
					_, _ = io.Copy(io.Discard, resp.Body)
					resp.Body.Close()
					latencies[i] = float64(time.Since(start).Microseconds()) / 1000.0
					if resp.StatusCode >= 400 {
						mu.Lock()
						errCount++
						mu.Unlock()
					}
				}
			}()
		}
		for i := 0; i < *n; i++ {
			jobs <- i
		}
		close(jobs)
		wg.Wait()

		kept := make([]float64, 0, *n)
		sum := 0.0
		for _, v := range latencies {
			if v != 0 {
				kept = append(kept, v)
				sum += v
			}
		}
		sort.Float64s(kept)

		row := result{Label: *label, Path: path, N: *n, Errs: errCount}
		if len(kept) > 0 {
			row.P50 = pct(kept, 0.50)
			row.P95 = pct(kept, 0.95)
			row.P99 = pct(kept, 0.99)
			row.Mean = sum / float64(len(kept))
		}
		if err := enc.Encode(row); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}
