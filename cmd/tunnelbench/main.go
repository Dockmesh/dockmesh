// Command tunnelbench measures the experimental agent tunnel. It runs as the
// tunnel server, the tunnel agent, a target app inside a container, or the
// load client. Lab use only; requires DOCKMESH_EXPERIMENTAL_TUNNEL=1.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dockmesh/dockmesh/internal/tunnel"
	"github.com/moby/moby/client"
)

func main() {
	if !tunnel.Enabled() {
		fmt.Fprintln(os.Stderr, "set DOCKMESH_EXPERIMENTAL_TUNNEL=1 to run the tunnel spike")
		os.Exit(2)
	}
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: tunnelbench keygen|server|agent|target|client ...")
		os.Exit(2)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	var err error
	switch os.Args[1] {
	case "keygen":
		err = keygen()
	case "server":
		err = runServer(ctx, os.Args[2:])
	case "agent":
		err = runAgent(ctx, os.Args[2:])
	case "target":
		err = runTarget(ctx, os.Args[2:])
	case "client":
		err = runClient(ctx, os.Args[2:])
	default:
		err = fmt.Errorf("unknown mode %q", os.Args[1])
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func keygen() error {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return err
	}
	fmt.Printf("seed=%s\npub=%s\n", hex.EncodeToString(priv.Seed()), hex.EncodeToString(pub))
	return nil
}

type dialFunc func(context.Context, tunnel.Route) (net.Conn, error)

func runServer(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	lib := fs.String("lib", tunnel.LibYamux, "yamux|smux|remotedialer")
	listen := fs.String("listen", ":18443", "agent listener (TLS)")
	token := fs.String("token", "", "shared agent token")
	seedHex := fs.String("seed", "", "ed25519 seed (hex) that signs routes")
	agent := fs.String("agent", "a1", "agent ID the forwards go to")
	window := fs.Int("window", 0, "per-stream window bytes (0 = library default)")
	slots := fs.Int("slots", 4, "remotedialer pool slots to look for")
	fwd := fs.String("fwd", "", "comma list addr=container:<name>:<port> or addr=docker")
	ctl := fs.String("ctl", "127.0.0.1:18090", "control listener (/kick, /pool)")
	cc := fs.String("cc", "", "congestion control for accepted tunnel sockets (e.g. bbr)")
	_ = fs.Parse(args)

	seed, err := hex.DecodeString(*seedHex)
	if err != nil || len(seed) != ed25519.SeedSize {
		return errors.New("-seed must be 32 bytes hex")
	}
	key := ed25519.NewKeyFromSeed(seed)
	authn := tunnel.AuthenticateBearer(*token)

	var handler http.Handler
	var dial dialFunc
	var kick func() int
	var pool func() int
	if *lib == tunnel.LibRD {
		rs := &tunnel.RDServer{Key: key, Authenticate: authn, Slots: *slots}
		handler, dial = rs.Handler(), rs.Dial
		kick = func() int { return -1 }
		pool = func() int { return -1 }
	} else {
		s := &tunnel.Server{Mux: tunnel.MuxConfig{Lib: *lib, Window: *window}, Key: key, Authenticate: authn}
		handler, dial = s, s.Dial
		kick = func() int { return s.Kick(*agent) }
		pool = func() int { return s.PoolSize(*agent) }
	}

	cert, fp, err := selfSigned()
	if err != nil {
		return err
	}
	fmt.Printf("fingerprint=%s\n", fp)
	hs := &http.Server{Addr: *listen, Handler: handler, ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}}
	lc := net.ListenConfig{Control: tunnel.SocketControl(0, *cc)}
	ln, err := lc.Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	go func() {
		if err := hs.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("listener", "err", err)
		}
	}()

	for _, f := range strings.Split(*fwd, ",") {
		if f == "" {
			continue
		}
		addr, spec, ok := strings.Cut(f, "=")
		if !ok {
			return fmt.Errorf("bad -fwd entry %q", f)
		}
		r, err := parseRouteSpec(*agent, spec)
		if err != nil {
			return err
		}
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return err
		}
		go forward(ctx, ln, r, dial)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/kick", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "kicked %d\n", kick()) })
	mux.HandleFunc("/pool", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, "%d\n", pool()) })
	cs := &http.Server{Addr: *ctl, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = cs.ListenAndServe() }()

	<-ctx.Done()
	_ = hs.Close()
	_ = cs.Close()
	return nil
}

func parseRouteSpec(agent, spec string) (tunnel.Route, error) {
	parts := strings.Split(spec, ":")
	switch {
	case len(parts) == 1 && parts[0] == "docker":
		return tunnel.Route{Agent: agent, Kind: tunnel.KindDocker}, nil
	case len(parts) == 3 && parts[0] == "container":
		port, err := strconv.Atoi(parts[2])
		if err != nil {
			return tunnel.Route{}, err
		}
		return tunnel.Route{Agent: agent, Kind: tunnel.KindContainer, Container: parts[1], Port: port}, nil
	}
	return tunnel.Route{}, fmt.Errorf("bad route spec %q", spec)
}

func forward(ctx context.Context, ln net.Listener, r tunnel.Route, dial dialFunc) {
	go func() { <-ctx.Done(); _ = ln.Close() }()
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			st, err := dial(dctx, r)
			cancel()
			if err != nil {
				slog.Warn("forward dial", "err", err)
				_ = c.Close()
				return
			}
			tunnel.Splice(c, st)
		}()
	}
}

func selfSigned() (tls.Certificate, string, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "tunnelbench"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(7 * 24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &k.PublicKey, k)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(der)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, hex.EncodeToString(sum[:]), nil
}

func pinnedTLS(fp string) *tls.Config {
	return &tls.Config{
		MinVersion:         tls.VersionTLS13,
		InsecureSkipVerify: true, //nolint:gosec // the leaf is pinned in VerifyPeerCertificate
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no server certificate")
			}
			sum := sha256.Sum256(raw[0])
			if hex.EncodeToString(sum[:]) != fp {
				return errors.New("server certificate does not match the pin")
			}
			return nil
		},
	}
}

func runAgent(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("agent", flag.ExitOnError)
	lib := fs.String("lib", tunnel.LibYamux, "yamux|smux|remotedialer")
	url := fs.String("url", "", "wss://server:18443/")
	token := fs.String("token", "", "shared agent token")
	id := fs.String("id", "a1", "agent ID")
	pubHex := fs.String("pub", "", "server route key (hex)")
	pin := fs.String("pin", "", "server certificate sha256 (hex)")
	conns := fs.Int("conns", 1, "tunnel connections (pool size)")
	window := fs.Int("window", 0, "per-stream window bytes (0 = library default)")
	dockerSock := fs.String("docker", "", "allow Docker API routes to this socket")
	lowat := fs.Int("lowat", 0, "TCP_NOTSENT_LOWAT bytes on the tunnel socket (0 = off)")
	cc := fs.String("cc", "", "congestion control for the tunnel socket (e.g. bbr)")
	_ = fs.Parse(args)

	pub, err := hex.DecodeString(*pubHex)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return errors.New("-pub must be 32 bytes hex")
	}
	cli, err := client.New(client.FromEnv)
	if err != nil {
		return err
	}
	auth := &tunnel.Authorizer{ServerKey: pub, Self: *id, Resolver: tunnel.DockerResolver{Client: cli}, DockerSocket: *dockerSock}
	hdr := http.Header{"Authorization": {"Bearer " + *token}, "X-Agent-ID": {*id}}
	if *lib == tunnel.LibRD {
		(&tunnel.RDAgent{URL: *url, Header: hdr, TLS: pinnedTLS(*pin), Conns: *conns, Auth: auth, Congestion: *cc}).Run(ctx)
		return nil
	}
	(&tunnel.Agent{URL: *url, Header: hdr, TLS: pinnedTLS(*pin), Mux: tunnel.MuxConfig{Lib: *lib, Window: *window}, Conns: *conns, Auth: auth, NotSentLowat: *lowat, Congestion: *cc}).Run(ctx)
	return nil
}

func emit(v map[string]any) {
	b, _ := json.Marshal(v)
	fmt.Println(string(b))
}

func readAll(r io.Reader) (int64, error) { return io.Copy(io.Discard, r) }
