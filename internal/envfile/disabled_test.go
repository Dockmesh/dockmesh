package envfile

import (
	"slices"
	"testing"
)

// A disabled variable reaches neither reading, and nothing interpolates it.
func TestDisabledLineIsSkipped(t *testing.T) {
	env := "A=1\n" + DisabledPrefix + "PW=\"hunter2\"\n" + DisabledPrefix + "export B=2\nC=${PW:-unset}\n"
	if got := ParseLegacy(env); !slices.Equal(got, []string{"A=1", "C=${PW:-unset}"}) {
		t.Errorf("legacy reading: %v", got)
	}
	vars, err := ReadCompose(env, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := vars["PW"]; ok || vars["C"] != "unset" || len(vars) != 2 {
		t.Errorf("compose reading: %v", vars)
	}
}
