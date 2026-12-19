package tunnel

import (
	"context"
	"net"
	"testing"
	"time"
)

func TestBindToMissingInterfaceFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	d := net.Dialer{Control: bindTo("dm-nonexist0")}
	c, err := d.DialContext(ctx, "tcp", ln.Addr().String())
	if err == nil {
		c.Close()
		t.Fatal("dial bound to a missing interface succeeded")
	}
}

func TestBridgesNICRefusesOddNames(t *testing.T) {
	for _, br := range []string{"../eth0", "a/b", "dm-nonexist0"} {
		if !bridgesNIC(br) {
			t.Errorf("bridgesNIC(%q) = false, want true", br)
		}
	}
}
