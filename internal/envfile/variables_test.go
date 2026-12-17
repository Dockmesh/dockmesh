package envfile

import (
	"maps"
	"slices"
	"testing"
)

func TestUsingVariables(t *testing.T) {
	s := "DB_PASSWORD=hunter2\nGREETING: hi ${DB_PASSWORD}\nMOTD=\"line1\n${DB_PASSWORD}\"\nexport\tNOTE=${DB_PASSWORD}\nPLAIN=x\nSINGLE='${DB_PASSWORD}'\nESCAPED=a$$b\n"
	got := slices.Sorted(maps.Keys(UsingVariables(s)))
	if want := []string{"GREETING", "MOTD", "NOTE"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
