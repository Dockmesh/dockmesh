package targets

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	"github.com/minio/minio-go/v7"
	"github.com/studio-b12/gowebdav"
)

func TestIsConnectError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"none", nil, false},
		{"refused share access during the connect", fmt.Errorf("delete: %w", &connectError{fs.ErrPermission}), true},
		{"connection refused", &net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{"webdav sign-in", gowebdav.NewPathError("DELETE", "/a", 401), true},
		{"webdav locked file", gowebdav.NewPathError("DELETE", "/a", 423), false},
		{"webdav forbidden file", gowebdav.NewPathError("DELETE", "/a", 403), false},
		{"s3 wrong key", minio.ErrorResponse{Code: "InvalidAccessKeyId"}, true},
		{"s3 wrong secret", minio.ErrorResponse{Code: "SignatureDoesNotMatch"}, true},
		{"s3 denied object", minio.ErrorResponse{Code: "AccessDenied"}, false},
		{"missing file", &fs.PathError{Op: "open", Path: "/a", Err: os.ErrNotExist}, false},
		{"other file error", &fs.PathError{Op: "remove", Path: "/a", Err: syscall.ENOTEMPTY}, false},
		{"certificate not trusted", &url.Error{Op: "Get", URL: "https://nas", Err: errors.New("x509: unknown authority")}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsConnectError(tc.err); got != tc.want {
				t.Fatalf("IsConnectError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}
