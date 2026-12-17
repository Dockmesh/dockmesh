package envfile

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestPlanImport(t *testing.T) {
	current := "# db\nDB_HOST=db\nPW=old\n"
	pasted := "# comment\n\nDB_HOST=db\nPW=\"new pw\"\nPORT=8080 # web\nexport TZ='Europe/Vienna'\nREF=${PORT}\n"
	rows, err := PlanImport(current, pasted, Compose)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]ImportRow{}
	for _, r := range rows {
		got[r.Key] = r
	}
	want := map[string]ImportRow{
		"DB_HOST": {Key: "DB_HOST", Value: "db", Current: "db", Status: ImportSame},
		"PW":      {Key: "PW", Value: "new pw", Current: "old", Status: ImportChanged},
		"PORT":    {Key: "PORT", Value: "8080", Status: ImportNew},
		"TZ":      {Key: "TZ", Value: "Europe/Vienna", Status: ImportNew},
		"REF":     {Key: "REF", Value: "8080", Status: ImportNew},
	}
	if len(got) != len(want) {
		t.Fatalf("rows %+v", rows)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s: %+v, want %+v", k, got[k], w)
		}
	}
	if _, err := PlanImport(current, "A=\"open\n", Compose); !errors.Is(err, ErrUnreadable) {
		t.Errorf("unreadable paste: %v", err)
	}
}

// Deeply nested defaults are refused before compose-go reads them, which
// takes quadratic time: 5000 levels took about 5 s before.
func TestReadComposeRefusesDeepNesting(t *testing.T) {
	deep := "A=" + strings.Repeat("${a:-", 5000) + "x" + strings.Repeat("}", 5000) + "\n"
	start := time.Now()
	if _, err := ReadCompose(deep, nil); !errors.Is(err, ErrUnreadable) {
		t.Errorf("deep nesting: %v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("refusing took %s", d)
	}
	acrossLines := "A=\"" + strings.Repeat("${a:-\n", 20) + "x" + strings.Repeat("}", 20) + "\"\n"
	if _, err := ReadCompose(acrossLines, nil); !errors.Is(err, ErrUnreadable) {
		t.Errorf("nesting across the lines of a quoted value: %v", err)
	}
	got, err := ReadCompose("A=${a:-${b:-x}}\nB=${A}}\n", nil)
	if err != nil || got["A"] != "x" || got["B"] != "x}" {
		t.Errorf("shallow nesting: %v %v", got, err)
	}
}

func TestApplyImport(t *testing.T) {
	tricky := "a b#c \"d\" $x \\ end"
	tests := []struct {
		name    string
		reading Reading
		current string
		pasted  string
		replace []string
		want    map[string]string
		keep    string
		wantErr bool
	}{
		{
			name: "compose keeps comments and kept keys", reading: Compose,
			current: "# app\nA=1\nexport B=old # note\nC=keep\n",
			pasted:  "A=1\nB=new\nC=other\nD='" + tricky + "'\nE=\"it's $$ \\\"q\\\"\"\n",
			replace: []string{"B"},
			want:    map[string]string{"A": "1", "B": "new", "C": "keep", "D": tricky, "E": `it's $ "q"`},
			keep:    "# app\n",
		},
		{
			name: "legacy writes literally", reading: Legacy,
			current: "PW=\"quoted\"\n",
			pasted:  "PW=plain\nNEW='a$b'\n",
			replace: []string{"PW"},
			want:    map[string]string{"PW": "plain", "NEW": "a$b"},
		},
		{
			name: "legacy can't keep a leading space", reading: Legacy,
			current: "", pasted: "A=' x'\n", wantErr: true,
		},
		{
			name: "duplicates collapse to one line", reading: Compose,
			current: "A=1\nA=2\n", pasted: "A=3\n", replace: []string{"A"},
			want: map[string]string{"A": "3"},
		},
		{
			name: "multiline current value is caught", reading: Compose,
			current: "A=\"x\ny\"\n", pasted: "A=z\n", replace: []string{"A"}, wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := ApplyImport(tt.current, tt.pasted, tt.reading, tt.replace)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("written: %q", out)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := Values(out, tt.reading)
			if err != nil {
				t.Fatal(err)
			}
			for k, v := range tt.want {
				if got[k] != v {
					t.Errorf("%s = %q, want %q (file %q)", k, got[k], v, out)
				}
			}
			if len(got) != len(tt.want) {
				t.Errorf("keys %v, want %v", got, tt.want)
			}
			if !strings.HasPrefix(out, tt.keep) {
				t.Errorf("lost the leading lines: %q", out)
			}
		})
	}
}
