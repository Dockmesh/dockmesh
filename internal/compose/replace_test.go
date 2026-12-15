package compose

import "testing"

func TestBindTarget(t *testing.T) {
	tests := []struct{ in, want string }{
		{"vol:/data", "/data"},
		{"/srv:/srv:ro", "/srv"},
		{"a:/x:rw", "/x"},
		{`C:\data:/data`, "/data"},
		{"bogus", ""},
	}
	for _, tt := range tests {
		if got := bindTarget(tt.in); got != tt.want {
			t.Errorf("bindTarget(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
