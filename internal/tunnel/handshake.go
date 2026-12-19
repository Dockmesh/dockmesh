package tunnel

import (
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxTokenLen = 2048
	maxReplyLen = 256
)

// writeRequest sends the signed route at the start of a stream.
func writeRequest(w io.Writer, token string) error {
	if len(token) == 0 || len(token) > maxTokenLen {
		return errors.New("route token length out of range")
	}
	buf := make([]byte, 2+len(token))
	binary.BigEndian.PutUint16(buf, uint16(len(token))) //nolint:gosec // bounded above
	copy(buf[2:], token)
	_, err := w.Write(buf)
	return err
}

func readRequest(r io.Reader) (string, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return "", err
	}
	n := int(binary.BigEndian.Uint16(hdr[:]))
	if n == 0 || n > maxTokenLen {
		return "", errors.New("route token length out of range")
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf), nil
}

// writeReply answers a dial request; an empty msg means success.
func writeReply(w io.Writer, msg string) error {
	if len(msg) > maxReplyLen {
		msg = msg[:maxReplyLen]
	}
	buf := make([]byte, 3+len(msg))
	if msg != "" {
		buf[0] = 1
	}
	binary.BigEndian.PutUint16(buf[1:], uint16(len(msg))) //nolint:gosec // bounded above
	copy(buf[3:], msg)
	_, err := w.Write(buf)
	return err
}

// DialRefused is returned when the agent refused or failed a dial; Reason is
// the agent's one-line explanation.
type DialRefused struct{ Reason string }

func (e DialRefused) Error() string { return "agent refused the dial: " + e.Reason }

func readReply(r io.Reader) error {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(hdr[1:]))
	if n > maxReplyLen {
		return errors.New("reply too long")
	}
	msg := make([]byte, n)
	if _, err := io.ReadFull(r, msg); err != nil {
		return err
	}
	if hdr[0] != 0 {
		return DialRefused{Reason: string(msg)}
	}
	return nil
}

// Splice copies both directions until one side ends or neither moved a byte
// for idle, then closes both. It returns the bytes copied from a to b and
// from b to a.
func Splice(a, b net.Conn, idle time.Duration) (aToB, bToA int64) {
	var last atomic.Int64
	last.Store(time.Now().UnixNano())
	var once sync.Once
	stop := make(chan struct{})
	closeBoth := func() {
		close(stop)
		_ = a.Close()
		_ = b.Close()
	}
	go func() {
		t := time.NewTicker(min(idle/4, time.Minute))
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-t.C:
				if now.Sub(time.Unix(0, last.Load())) > idle {
					once.Do(closeBoth)
					return
				}
			}
		}
	}()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		aToB, _ = io.Copy(touchWriter{b, &last}, a)
		once.Do(closeBoth)
	}()
	go func() {
		defer wg.Done()
		bToA, _ = io.Copy(touchWriter{a, &last}, b)
		once.Do(closeBoth)
	}()
	wg.Wait()
	return aToB, bToA
}

type touchWriter struct {
	w    io.Writer
	last *atomic.Int64
}

func (t touchWriter) Write(p []byte) (int, error) {
	t.last.Store(time.Now().UnixNano())
	return t.w.Write(p)
}
