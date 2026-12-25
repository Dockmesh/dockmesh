package clientip

import "testing"

func TestDeliberatelyBroken(t *testing.T) {
	t.Fatal("ci-ok has to turn red")
}
