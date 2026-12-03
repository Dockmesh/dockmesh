package targets

import (
	"bytes"
	"errors"
	"io"
	"net"
	"testing"

	"github.com/pkg/sftp"
)

func TestSFTPReaderConnectionLost(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	server := sftp.NewRequestServer(serverConn, sftp.InMemHandler())
	go func() { _ = server.Serve() }()
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })

	w, err := client.Create("/archive")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(bytes.Repeat([]byte("x"), 4096)); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	f, err := client.Open("/archive")
	if err != nil {
		t.Fatal(err)
	}
	r := &sftpReader{f: f, client: client}
	if _, err := io.ReadFull(r, make([]byte, 1024)); err != nil {
		t.Fatal(err)
	}

	serverConn.Close()
	_ = client.Wait()
	_, err = r.Read(make([]byte, 1024))
	if errors.Is(err, io.EOF) || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("read after the connection dropped: %v, want io.ErrUnexpectedEOF", err)
	}
}
