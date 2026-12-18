package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"github.com/moby/moby/client"
)

func runClient(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("client needs a test: dl|ul|lat|hol|stream|ws|h2|docker|avail")
	}
	test := args[0]
	fs := flag.NewFlagSet("client "+test, flag.ExitOnError)
	base := fs.String("url", "http://127.0.0.1:18081", "base URL of the target (direct or tunnel forward)")
	label := fs.String("label", "", "label copied into the result")
	size := fs.Int64("n", 256<<20, "bytes for dl/ul")
	par := fs.Int("par", 1, "parallel transfers for dl/ul, big downloads for hol")
	count := fs.Int("count", 200, "requests/messages")
	interval := fs.Duration("interval", 50*time.Millisecond, "gap between small requests")
	dur := fs.Duration("dur", 20*time.Second, "duration for hol/stream/avail")
	mbit := fs.Float64("mbit", 60, "stream bitrate")
	fresh := fs.Bool("fresh", false, "new TCP connection per small request")
	container := fs.String("container", "bt1-target", "container for the docker test")
	_ = fs.Parse(args[1:])

	res := map[string]any{"test": test, "label": *label, "url": *base}
	var err error
	switch test {
	case "dl", "ul":
		tctx := ctx
		if *size == 0 {
			// -n 0: transfer without end for -dur and count what arrived.
			var cancel context.CancelFunc
			tctx, cancel = context.WithTimeout(ctx, *dur)
			defer cancel()
			*size = 1 << 40
			res["timed"] = true
		}
		err = transfer(tctx, *base, *size, *par, test == "ul", res)
		if res["timed"] == true && errors.Is(err, context.DeadlineExceeded) {
			err = nil
		}
	case "lat":
		err = latency(ctx, *base, *count, *interval, *fresh, res)
	case "hol":
		err = headOfLine(ctx, *base, *par, *dur, *interval, *fresh, res)
	case "stream":
		err = stream(ctx, *base, *mbit, *dur, res)
	case "ws":
		err = wsEcho(*base, *count, res)
	case "h2":
		err = h2(ctx, *base, *count, res)
	case "docker":
		err = dockerAPI(ctx, *base, *container, res)
	case "avail":
		err = avail(ctx, *base, *dur, *interval, res)
	default:
		err = fmt.Errorf("unknown test %q", test)
	}
	if err != nil {
		res["error"] = err.Error()
	}
	emit(res)
	return nil
}

func transfer(ctx context.Context, base string, size int64, par int, upload bool, res map[string]any) error {
	tr := &http.Transport{DisableCompression: true}
	cl := &http.Client{Transport: tr}
	var total atomic.Int64
	var wg sync.WaitGroup
	errs := make(chan error, par)
	start := time.Now()
	for range par {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var req *http.Request
			var err error
			if upload {
				body := io.TeeReader(io.LimitReader(repeat{}, size), counter{&total})
				req, err = http.NewRequestWithContext(ctx, http.MethodPost, base+"/upload", body)
				if err == nil {
					req.ContentLength = size
				}
			} else {
				req, err = http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/bytes?n=%d", base, size), nil)
			}
			if err != nil {
				errs <- err
				return
			}
			resp, err := cl.Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if upload {
				_, err = io.Copy(io.Discard, resp.Body)
			} else {
				_, err = io.Copy(counter{&total}, resp.Body)
			}
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	el := time.Since(start).Seconds()
	res["par"] = par
	res["bytes"] = total.Load()
	res["seconds"] = round(el)
	res["mbit_s"] = round(float64(total.Load()) * 8 / el / 1e6)
	return <-errs
}

type counter struct{ n *atomic.Int64 }

func (c counter) Write(p []byte) (int, error) {
	c.n.Add(int64(len(p)))
	return len(p), nil
}

type repeat struct{}

func (repeat) Read(p []byte) (int, error) {
	n := copy(p, block)
	return n, nil
}

func smallClient(fresh bool) *http.Client {
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: fresh, MaxIdleConnsPerHost: 4}}
}

func getSmall(ctx context.Context, cl *http.Client, base string) (time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/small", nil)
	if err != nil {
		return 0, err
	}
	t := time.Now()
	resp, err := cl.Do(req)
	if err != nil {
		return 0, err
	}
	_, err = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if err == nil && resp.StatusCode != http.StatusOK {
		err = fmt.Errorf("status %d", resp.StatusCode)
	}
	return time.Since(t), err
}

func latency(ctx context.Context, base string, count int, gap time.Duration, fresh bool, res map[string]any) error {
	cl := smallClient(fresh)
	var lats []time.Duration
	fails := 0
	for range count {
		d, err := getSmall(ctx, cl, base)
		if err != nil {
			fails++
		} else {
			lats = append(lats, d)
		}
		time.Sleep(gap)
	}
	res["fresh"] = fresh
	res["fails"] = fails
	addPercentiles(res, lats)
	return nil
}

func headOfLine(ctx context.Context, base string, par int, dur, gap time.Duration, fresh bool, res map[string]any) error {
	bctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var bigBytes atomic.Int64
	big := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	for range par {
		go func() {
			for bctx.Err() == nil {
				req, _ := http.NewRequestWithContext(bctx, http.MethodGet, fmt.Sprintf("%s/bytes?n=%d", base, int64(1)<<40), nil)
				resp, err := big.Do(req)
				if err != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				_, _ = io.Copy(counter{&bigBytes}, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	time.Sleep(2 * time.Second)
	cl := smallClient(fresh)
	var lats []time.Duration
	fails := 0
	start := time.Now()
	for time.Since(start) < dur {
		d, err := getSmall(ctx, cl, base)
		if err != nil {
			fails++
		} else {
			lats = append(lats, d)
		}
		time.Sleep(gap)
	}
	cancel()
	res["fresh"] = fresh
	res["big_par"] = par
	res["big_mbit_s"] = round(float64(bigBytes.Load()) * 8 / (time.Since(start).Seconds() + 2) / 1e6)
	res["fails"] = fails
	over := 0
	for _, l := range lats {
		if l >= 200*time.Millisecond {
			over++
		}
	}
	res["over_200ms"] = over
	addPercentiles(res, lats)
	return nil
}

// stream reads a constant-bitrate source and records the bytes per second.
func stream(ctx context.Context, base string, mbit float64, dur time.Duration, res map[string]any) error {
	secs := int(dur.Seconds())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/stream?mbit=%g&sec=%d", base, mbit, secs), nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Transport: &http.Transport{DisableCompression: true}}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	buf := make([]byte, 256<<10)
	perSec := make([]int64, secs+5)
	start := time.Now()
	last := start
	var maxGap time.Duration
	var total int64
	for {
		n, err := resp.Body.Read(buf)
		now := time.Now()
		if n > 0 {
			if g := now.Sub(last); g > maxGap {
				maxGap = g
			}
			last = now
			i := int(now.Sub(start).Seconds())
			if i < len(perSec) {
				perSec[i] += int64(n)
			}
			total += int64(n)
		}
		if err != nil {
			if !errors.Is(err, io.EOF) {
				res["read_error"] = err.Error()
			}
			break
		}
	}
	rates := make([]float64, 0, secs)
	// Skip the first second (slow start) and the trailing partial one.
	for i := 1; i < secs; i++ {
		rates = append(rates, float64(perSec[i])*8/1e6)
	}
	below := 0
	for _, r := range rates {
		if r < 0.9*mbit {
			below++
		}
	}
	res["target_mbit"] = mbit
	res["seconds"] = round(time.Since(start).Seconds())
	res["avg_mbit"] = round(float64(total) * 8 / time.Since(start).Seconds() / 1e6)
	if len(rates) > 0 {
		res["min_sec_mbit"] = round(slices.Min(rates))
	}
	res["secs_below_90pct"] = below
	res["max_read_gap_ms"] = maxGap.Milliseconds()
	return nil
}

func wsEcho(base string, count int, res map[string]any) error {
	u := "ws" + strings.TrimPrefix(base, "http") + "/ws"
	c, _, err := websocket.DefaultDialer.Dial(u, nil)
	if err != nil {
		return err
	}
	defer c.Close()
	msg := bytes.Repeat([]byte("x"), 1024)
	var lats []time.Duration
	for range count {
		t := time.Now()
		if err := c.WriteMessage(websocket.BinaryMessage, msg); err != nil {
			return err
		}
		_, got, err := c.ReadMessage()
		if err != nil {
			return err
		}
		if !bytes.Equal(got, msg) {
			return errors.New("echo mismatch")
		}
		lats = append(lats, time.Since(t))
	}
	res["echoed"] = len(lats)
	addPercentiles(res, lats)
	return nil
}

func h2(ctx context.Context, base string, count int, res map[string]any) error {
	p := new(http.Protocols)
	p.SetUnencryptedHTTP2(true)
	cl := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Protocols: p}}
	var wg sync.WaitGroup
	var ok, h2n atomic.Int64
	start := time.Now()
	for range count {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/proto", nil)
			resp, err := cl.Do(req)
			if err != nil {
				return
			}
			line, _ := bufio.NewReader(resp.Body).ReadString('\n')
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ok.Add(1)
			}
			if resp.ProtoMajor == 2 && strings.TrimSpace(line) == "HTTP/2.0" {
				h2n.Add(1)
			}
		}()
	}
	wg.Wait()
	res["requests"] = count
	res["ok"] = ok.Load()
	res["http2_both_ends"] = h2n.Load()
	res["seconds"] = round(time.Since(start).Seconds())
	return nil
}

func dockerAPI(ctx context.Context, base, container string, res map[string]any) error {
	host := "tcp://" + strings.TrimPrefix(base, "http://")
	cli, err := client.New(client.WithHost(host), client.WithAPIVersionNegotiation())
	if err != nil {
		return err
	}
	defer cli.Close()
	v, err := cli.ServerVersion(ctx, client.ServerVersionOptions{})
	if err != nil {
		return fmt.Errorf("version: %w", err)
	}
	res["docker_version"] = v.Version
	var lats []time.Duration
	n := 0
	for range 20 {
		t := time.Now()
		l, err := cli.ContainerList(ctx, client.ContainerListOptions{All: true})
		if err != nil {
			return fmt.Errorf("list: %w", err)
		}
		lats = append(lats, time.Since(t))
		n = len(l.Items)
	}
	res["containers"] = n
	addPercentiles(res, lats)

	// A follow stream must deliver data and stop promptly when cancelled.
	lctx, lcancel := context.WithCancel(ctx)
	logs, err := cli.ContainerLogs(lctx, container, client.ContainerLogsOptions{ShowStdout: true, ShowStderr: true, Follow: true, Tail: "5"})
	if err != nil {
		lcancel()
		return fmt.Errorf("logs: %w", err)
	}
	got := make(chan int64, 1)
	go func() {
		n, _ := io.Copy(io.Discard, logs)
		got <- n
	}()
	time.Sleep(2 * time.Second)
	t := time.Now()
	lcancel()
	select {
	case n := <-got:
		res["logs_bytes"] = n
		res["logs_cancel_ms"] = time.Since(t).Milliseconds()
	case <-time.After(10 * time.Second):
		res["logs_cancel_ms"] = -1
	}
	_ = logs.Close()

	ectx, ecancel := context.WithTimeout(ctx, 3*time.Second)
	defer ecancel()
	ev := cli.Events(ectx, client.EventsListOptions{Since: fmt.Sprint(time.Now().Add(-time.Hour).Unix())})
	events := 0
loop:
	for {
		select {
		case <-ev.Messages:
			events++
		case <-ev.Err:
			break loop
		case <-ectx.Done():
			break loop
		}
	}
	res["events_last_hour"] = events
	return nil
}

// avail polls with fresh connections and reports every outage window.
func avail(ctx context.Context, base string, dur, gap time.Duration, res map[string]any) error {
	cl := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	start := time.Now()
	var outages []map[string]any
	var downSince time.Time
	ok, fail := 0, 0
	for time.Since(start) < dur {
		_, err := getSmall(ctx, cl, base)
		now := time.Now()
		if err != nil {
			fail++
			if downSince.IsZero() {
				downSince = now
			}
		} else {
			ok++
			if !downSince.IsZero() {
				outages = append(outages, map[string]any{"at_s": round(downSince.Sub(start).Seconds()), "len_s": round(now.Sub(downSince).Seconds())})
				downSince = time.Time{}
			}
		}
		time.Sleep(gap)
	}
	if !downSince.IsZero() {
		outages = append(outages, map[string]any{"at_s": round(downSince.Sub(start).Seconds()), "len_s": -1})
	}
	res["ok"] = ok
	res["fail"] = fail
	res["outages"] = outages
	return nil
}

func addPercentiles(res map[string]any, lats []time.Duration) {
	if len(lats) == 0 {
		return
	}
	slices.Sort(lats)
	p := func(q float64) float64 {
		i := int(math.Ceil(q*float64(len(lats)))) - 1
		return round(float64(lats[max(i, 0)].Microseconds()) / 1000)
	}
	res["n"] = len(lats)
	res["p50_ms"] = p(0.50)
	res["p95_ms"] = p(0.95)
	res["p99_ms"] = p(0.99)
	res["max_ms"] = p(1)
}

func round(f float64) float64 { return math.Round(f*100) / 100 }
