package gitsource

import (
	"context"
	"errors"
	"net"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-git/go-git/v5/plumbing/transport"
	"golang.org/x/net/proxy"
)

// go-git's SSH transport takes no context for the handshake and for opening
// the session, so a server that stops answering there would hold a fetch
// forever. Its only hook on the connection is the proxy setting: fetches
// name a proxy of this scheme, whose dialer connects as go-git would and
// closes the connection when the fetch's context ends.
const sshProxyScheme = "dockmesh-ssh"

var (
	sshFetches  sync.Map // id -> context.Context
	sshFetchSeq atomic.Uint64
)

func init() {
	proxy.RegisterDialerType(sshProxyScheme, func(u *url.URL, _ proxy.Dialer) (proxy.Dialer, error) {
		ctx, ok := sshFetches.Load(u.Host)
		if !ok {
			return nil, errors.New("the git fetch has ended")
		}
		return sshDialer{ctx.(context.Context)}, nil
	})
}

// sshProxy returns the proxy options that bind an SSH connection to
// repoURL to ctx, none for other protocols. release must be called when
// the fetch is over.
func sshProxy(ctx context.Context, repoURL string) (opts transport.ProxyOptions, release func()) {
	if _, ok := sshHostPort(repoURL); !ok {
		return transport.ProxyOptions{}, func() {}
	}
	id := strconv.FormatUint(sshFetchSeq.Add(1), 10)
	sshFetches.Store(id, ctx)
	return transport.ProxyOptions{URL: sshProxyScheme + "://" + id}, func() { sshFetches.Delete(id) }
}

type sshDialer struct{ fetch context.Context }

func (d sshDialer) Dial(network, addr string) (net.Conn, error) {
	return d.DialContext(d.fetch, network, addr)
}

// DialContext ignores the context go-git passes: it never ends.
func (d sshDialer) DialContext(_ context.Context, network, addr string) (net.Conn, error) {
	conn, err := proxy.Dial(d.fetch, network, addr) //nolint:contextcheck // see above
	if err != nil {
		return nil, err
	}
	context.AfterFunc(d.fetch, func() { _ = conn.Close() }) //nolint:contextcheck // see above
	return conn, nil
}
