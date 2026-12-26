package targets

import (
	"errors"
	"net"
	"net/http"
	"net/url"

	"github.com/minio/minio-go/v7"
	"github.com/studio-b12/gowebdav"
)

// connectError is a failure to reach the server or to sign in, as opposed
// to one of a single file.
type connectError struct{ err error }

func (e *connectError) Error() string { return e.err.Error() }
func (e *connectError) Unwrap() error { return e.err }

// IsConnectError reports whether err, from a read, write or delete, means
// that the server can't be reached or refuses the sign-in, so that the
// next file on the target would fail too.
func IsConnectError(err error) bool {
	var ce *connectError
	// Not net.Error: every syscall.Errno of a file operation is one too.
	var op *net.OpError
	var ue *url.Error
	if errors.As(err, &ce) || errors.As(err, &op) || errors.As(err, &ue) {
		return true
	}
	var dav gowebdav.StatusError
	if errors.As(err, &dav) {
		return dav.Status == http.StatusUnauthorized
	}
	var s3 minio.ErrorResponse
	return errors.As(err, &s3) && (s3.Code == "InvalidAccessKeyId" || s3.Code == "SignatureDoesNotMatch")
}
