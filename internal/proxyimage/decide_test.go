package proxyimage

import (
	"strings"
	"testing"
)

func digest(c string) string { return "sha256:" + strings.Repeat(c, 64) }

func TestBucket(t *testing.T) {
	seen := map[int]bool{}
	for i := range 2000 {
		b := Bucket("install-"+string(rune('a'+i%26))+string(rune('a'+i/26)), digest("a"))
		if b < 0 || b > 99 {
			t.Fatalf("bucket %d out of range", b)
		}
		seen[b] = true
	}
	if len(seen) < 90 {
		t.Fatalf("only %d of 100 buckets used", len(seen))
	}
	// Fixed values: a change of the formula would move every install to
	// another place in running rollouts.
	if got := Bucket("install-1", digest("a")); got != 7 {
		t.Fatalf("Bucket = %d, want 7", got)
	}
}

func TestDecide(t *testing.T) {
	stable := &Release{Version: "2.11.9", Digest: digest("b"), Rollout: Rollout{Percent: 40}}
	track := Track{Stable: stable, Canary: &Release{Version: "2.11.10", Digest: digest("c"), Rollout: Rollout{Percent: 100}}}
	withdrawnTrack := Track{
		Stable:    &Release{Version: "2.11.8", Digest: digest("a"), Rollout: Rollout{Percent: 0, Halted: true}},
		Withdrawn: []Withdrawn{{Version: "2.11.9", Digest: digest("b")}},
	}
	at := func(n int) func(string) int { return func(string) int { return n } }
	for _, tc := range []struct {
		name              string
		tr                Track
		channel, cur, ver string
		skipped           map[string]bool
		bucket            int
		offered, reached  bool
		withdrawn         bool
		wantDigest        string
	}{
		{name: "below the rollout", tr: track, cur: digest("a"), ver: "2.11.8", bucket: 39, offered: true, reached: true, wantDigest: digest("b")},
		{name: "not yet in the rollout", tr: track, cur: digest("a"), ver: "2.11.8", bucket: 40, offered: true},
		{name: "up to date", tr: track, cur: digest("b"), ver: "2.11.9"},
		{name: "skipped on this server", tr: track, cur: digest("a"), ver: "2.11.8", skipped: map[string]bool{digest("b"): true}},
		{name: "canary channel", tr: track, channel: ChannelCanary, cur: digest("b"), ver: "2.11.9", bucket: 99, offered: true, reached: true, wantDigest: digest("c")},
		{name: "unknown current image", tr: track, bucket: 0, offered: true, reached: true, wantDigest: digest("b")},
		{name: "newer version runs", tr: track, cur: digest("d"), ver: "2.11.10"},
		{name: "kill switch moves off the withdrawn digest", tr: withdrawnTrack, cur: digest("b"), ver: "2.11.9", bucket: 99, offered: true, reached: true, withdrawn: true, wantDigest: digest("a")},
		{name: "kill switch target was skipped", tr: withdrawnTrack, cur: digest("b"), ver: "2.11.9", skipped: map[string]bool{digest("a"): true}, bucket: 99, offered: true, reached: true, withdrawn: true, wantDigest: digest("a")},
		{name: "kill switch leaves others alone", tr: withdrawnTrack, cur: digest("a"), ver: "2.11.8"},
		{name: "halted rollout reaches nobody new", tr: withdrawnTrack, cur: digest("e"), ver: "2.11.7", bucket: 0, offered: true},
		{name: "stable itself withdrawn", tr: Track{Stable: stable, Withdrawn: []Withdrawn{{Digest: stable.Digest}}}, cur: digest("a"), ver: "2.11.8"},
		{name: "no release in the channel", tr: Track{}, cur: digest("a")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ch := tc.channel
			if ch == "" {
				ch = ChannelStable
			}
			p := decide(tc.tr, ch, tc.cur, tc.ver, tc.skipped, at(tc.bucket))
			if (p.offered != nil) != tc.offered || p.reached != tc.reached || p.withdrawn != tc.withdrawn {
				t.Fatalf("plan = %+v", p)
			}
			if tc.wantDigest != "" && p.offered.Digest != tc.wantDigest {
				t.Fatalf("offered %s, want %s", p.offered.Digest, tc.wantDigest)
			}
		})
	}
}

func TestOlderVersion(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"2.11.8", "2.11.9", true},
		{"2.11.10", "2.11.9", false},
		{"2.9.9", "2.11.0", true},
		{"2.11.9", "2.11.9", false},
		{"2.11.9", "", false},
		{"x", "2.11.9", false},
	} {
		if got := olderVersion(tc.a, tc.b); got != tc.want {
			t.Errorf("olderVersion(%q, %q) = %v", tc.a, tc.b, got)
		}
	}
}
