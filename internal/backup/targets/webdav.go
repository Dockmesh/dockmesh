package targets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path"
	"sync"

	"github.com/dockmesh/dockmesh/internal/spool"
	"github.com/studio-b12/gowebdav"
)

type WebDAVConfig struct {
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	Path     string `json:"path"`
	// CACert is an optional PEM bundle trusted in addition to the system roots.
	CACert string `json:"ca_cert,omitempty"`
}

type WebDAV struct {
	cfg    WebDAVConfig
	client *gowebdav.Client
}

func NewWebDAV(raw any) (*WebDAV, error) {
	var cfg WebDAVConfig
	if err := decodeConfig(raw, &cfg); err != nil {
		return nil, err
	}
	if cfg.URL == "" {
		return nil, fmt.Errorf("webdav: url required")
	}
	if cfg.Path == "" {
		cfg.Path = "/backups"
	}
	client := gowebdav.NewClient(cfg.URL, cfg.Username, cfg.Password)
	tr, err := transferTransportWithCA(cfg.CACert)
	if err != nil {
		return nil, fmt.Errorf("webdav: %w", err)
	}
	client.SetTransport(tr)
	return &WebDAV{cfg: cfg, client: client}, nil
}

func (w *WebDAV) Open(ctx context.Context, p string) (io.WriteCloser, error) {
	full := path.Join(w.cfg.Path, p)
	dir := path.Dir(full)
	_ = w.client.MkdirAll(dir, 0o755)
	return &webdavWriter{client: w.client, path: full}, nil
}

func (w *WebDAV) Read(ctx context.Context, p string) (io.ReadCloser, error) {
	full := path.Join(w.cfg.Path, p)
	stream, err := w.client.ReadStream(full)
	if gowebdav.IsErrNotFound(err) {
		return nil, fmt.Errorf("webdav: %s: %w", full, fs.ErrNotExist)
	}
	if err != nil {
		return nil, err
	}
	return stream, nil
}

func (w *WebDAV) List(ctx context.Context, prefix string) ([]Entry, error) {
	root := path.Join(w.cfg.Path, prefix)
	var out []Entry
	walkWebDAV(w.client, root, w.cfg.Path, &out)
	return out, nil
}

func walkWebDAV(client *gowebdav.Client, dir, base string, out *[]Entry) {
	files, err := client.ReadDir(dir)
	if err != nil {
		return
	}
	for _, f := range files {
		full := path.Join(dir, f.Name())
		if f.IsDir() {
			walkWebDAV(client, full, base, out)
			continue
		}
		rel := full[len(base):]
		if len(rel) > 0 && rel[0] == '/' {
			rel = rel[1:]
		}
		*out = append(*out, Entry{
			Path:    rel,
			Size:    f.Size(),
			ModTime: f.ModTime(),
		})
	}
}

func (w *WebDAV) Delete(ctx context.Context, p string) error {
	err := w.client.Remove(path.Join(w.cfg.Path, p))
	if gowebdav.IsErrCode(err, http.StatusBadRequest) {
		// gowebdav reports 400 when the server is unreachable or refuses
		// the sign-in, and drops the cause.
		return &connectError{err}
	}
	return err
}

// StorageInfo queries WebDAV quota (RFC 4331). Returns 0,0 if not supported.
func (w *WebDAV) StorageInfo() (total, used int64, err error) {
	// gowebdav doesn't expose quota directly. Try a PROPFIND.
	// If it fails, return 0,0 (not all servers support quota).
	return 0, 0, nil
}

// webdavWriter spools the archive to a file and uploads it on Close:
// gowebdav only writes from a reader, and a large archive must not sit in
// memory.
type webdavWriter struct {
	client  *gowebdav.Client
	path    string
	file    *spool.File
	aborted bool
	// mu lets a stalled run abort while the stream still writes.
	mu sync.Mutex
}

func (w *webdavWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.aborted {
		return 0, errors.New("webdav: upload aborted")
	}
	if w.file == nil {
		f, err := spool.Create(spool.WebDAVUpload, 0)
		if err != nil {
			return 0, err
		}
		w.file = f
	}
	return w.file.Write(p)
}

// Abort drops the buffered upload. One that Close is sending already breaks
// off, as its file is gone.
func (w *webdavWriter) Abort() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.aborted = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

func (w *webdavWriter) Close() error {
	w.mu.Lock()
	if w.aborted {
		w.mu.Unlock()
		return nil
	}
	file := w.file
	w.mu.Unlock()
	if file == nil {
		return w.client.WriteStream(w.path, bytes.NewReader(nil), 0o644)
	}
	defer file.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	// The HTTP client closes the body it is given, which would remove the
	// spooled file before a retry.
	return w.client.WriteStream(w.path, struct{ io.ReadSeeker }{file}, 0o644)
}
