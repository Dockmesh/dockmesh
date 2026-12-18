package main

import (
	"context"
	"crypto/rand"
	"flag"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/websocket"
)

var block = func() []byte {
	b := make([]byte, 1<<20)
	_, _ = rand.Read(b)
	return b
}()

func runTarget(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("target", flag.ExitOnError)
	listen := fs.String("listen", ":9000", "listen address")
	_ = fs.Parse(args)

	mux := http.NewServeMux()
	mux.HandleFunc("/small", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(block[:100])
	})
	mux.HandleFunc("/bytes", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.ParseInt(r.URL.Query().Get("n"), 10, 64)
		w.Header().Set("Content-Length", strconv.FormatInt(n, 10))
		for n > 0 {
			c := min(n, int64(len(block)))
			if _, err := w.Write(block[:c]); err != nil {
				return
			}
			n -= c
		}
	})
	mux.HandleFunc("/upload", func(w http.ResponseWriter, r *http.Request) {
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintf(w, "%d\n", n)
	})
	// /stream paces writes so the client sees a constant-bitrate source.
	mux.HandleFunc("/stream", func(w http.ResponseWriter, r *http.Request) {
		mbit, _ := strconv.ParseFloat(r.URL.Query().Get("mbit"), 64)
		secs, _ := strconv.Atoi(r.URL.Query().Get("sec"))
		perTick := int(mbit * 1e6 / 8 / 100)
		fl, _ := w.(http.Flusher)
		t := time.NewTicker(10 * time.Millisecond)
		defer t.Stop()
		end := time.Now().Add(time.Duration(secs) * time.Second)
		for time.Now().Before(end) {
			<-t.C
			for left := perTick; left > 0; {
				c := min(left, len(block))
				if _, err := w.Write(block[:c]); err != nil {
					return
				}
				left -= c
			}
			if fl != nil {
				fl.Flush()
			}
		}
	})
	up := websocket.Upgrader{}
	mux.HandleFunc("/ws", func(w http.ResponseWriter, r *http.Request) {
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			mt, msg, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(mt, msg); err != nil {
				return
			}
		}
	})
	mux.HandleFunc("/proto", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, r.Proto)
	})

	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{Addr: *listen, Handler: mux, Protocols: p, ReadHeaderTimeout: 10 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}
