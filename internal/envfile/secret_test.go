package envfile

import "testing"

func TestLooksSecret(t *testing.T) {
	for _, tt := range []struct {
		key, value string
		want       bool
	}{
		{"DB_PASSWORD", "x", true}, {"PW", "x", true}, {"ADMIN_PW", "x", true}, {"PWD_DIR", "x", true}, {"NEWS_FEED", "x", false}, {"SMTP_PASS", "x", true}, {"DB_PWD", "x", true}, {"APP_KEY", "x", true},
		{"API_KEY", "x", true}, {"github_token", "x", true}, {"SENTRY_DSN", "x", true}, {"SLACK_WEBHOOK_URL", "x", true},
		{"REDIS_URL", "redis://:pw@cache:6379", true}, {"REPO_URL", "https://ghp_x@github.com/a/b", true}, {"DATABASE_URL", "postgres://app:hunter2@db/app", true},
		{"PORT", "8080", false}, {"TZ", "UTC", false}, {"PUBLIC_URL", "https://example.com/a@b", false},
	} {
		if got := LooksSecret(tt.key, tt.value); got != tt.want {
			t.Errorf("%s=%s: %v", tt.key, tt.value, got)
		}
	}
}
