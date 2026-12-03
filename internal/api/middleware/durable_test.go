package middleware

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/dockmesh/dockmesh/internal/db"
)

func TestDurableWritesKeepsAnswerAndInterfaces(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.db")
	d, err := db.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`CREATE TABLE t (n INTEGER)`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		w := httptest.NewRecorder()
		DurableWrites(d, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if _, ok := w.(http.Flusher); !ok {
				t.Errorf("%s: streaming answers lose their flusher", m)
			}
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte("ok"))
		})).ServeHTTP(w, httptest.NewRequest(m, "/api/v1/users/1", nil))
		if w.Code != http.StatusAccepted || w.Body.String() != "ok" {
			t.Errorf("%s: %d %q", m, w.Code, w.Body)
		}
	}
}
