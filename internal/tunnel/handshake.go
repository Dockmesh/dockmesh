package tunnel

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
)

const maxTokenLen = 4096

// writeRequest sends the signed route at the start of a stream.
func writeRequest(w io.Writer, token string) error {
	if len(token) > maxTokenLen {
		return errors.New("route token too long")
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
	if len(msg) > 512 {
		msg = msg[:512]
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

// DialRefused is returned when the agent refused or failed a dial.
type DialRefused struct{ Reason string }

func (e DialRefused) Error() string { return "agent refused dial: " + e.Reason }

func readReply(r io.Reader) error {
	var hdr [3]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return err
	}
	n := int(binary.BigEndian.Uint16(hdr[1:]))
	if n > 512 {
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

// Splice copies both directions until one side ends, then closes both.
func Splice(a, b net.Conn) {
	var once sync.Once
	closeBoth := func() {
		_ = a.Close()
		_ = b.Close()
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		once.Do(closeBoth)
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(b, a)
		once.Do(closeBoth)
	}()
	wg.Wait()
}

func refusal(err error) string { return fmt.Sprint(err) }
