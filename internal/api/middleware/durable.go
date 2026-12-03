package middleware

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"strings"

	"github.com/felixge/httpsnoop"

	"github.com/dockmesh/dockmesh/internal/db"
)

// notSynced are requests anyone can send. Sign-ins only write a session,
// which is no loss after a power cut; ended sessions and redeemed recovery
// codes are synced where they are written.
var notSynced = map[string]bool{
	"/api/v1/auth/login":   true,
	"/api/v1/auth/mfa":     true,
	"/api/v1/auth/refresh": true,
	"/api/v1/auth/logout":  true,
}

// DurableWrites syncs the database log before the success answer to a
// changing request goes out, so an acknowledged change (a removed user, a
// revoked token) doesn't come undone in a power cut.
func DurableWrites(database *sql.DB, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if notSynced[r.URL.Path] || !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		ctx := context.WithoutCancel(r.Context())
		answered := false
		sync := func(code int) {
			if answered || code < http.StatusOK {
				return
			}
			answered = true
			if code >= http.StatusMultipleChoices {
				return
			}
			if err := db.Sync(ctx, database); err != nil {
				slog.Warn("sync database log", "err", err)
			}
		}
		next.ServeHTTP(httpsnoop.Wrap(w, httpsnoop.Hooks{
			WriteHeader: func(h httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) { sync(code); h(code) }
			},
			Write: func(h httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(b []byte) (int, error) { sync(http.StatusOK); return h(b) }
			},
		}), r)
		sync(http.StatusOK)
	})
}
