package main

import "testing"

func TestLoadConfigVersion(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("VERSION", "v26.10.24-9")
	cfg, err := loadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Version != "v26.10.24-9" {
		t.Errorf("Version = %q", cfg.Version)
	}
	t.Setenv("VERSION", "unset")
	if cfg, _ := loadConfig(); cfg.Version != "" {
		t.Errorf("unset Version = %q", cfg.Version)
	}
}

func TestLoadConfigIssueSync(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	if cfg, _ := loadConfig(); !cfg.IssueSync {
		t.Error("IssueSync off by default")
	}
	t.Setenv("ISSUE_SYNC", "off")
	if cfg, _ := loadConfig(); cfg.IssueSync {
		t.Error("ISSUE_SYNC=off left IssueSync on")
	}
}

func TestLoadConfigFeedbackURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	if cfg, _ := loadConfig(); cfg.FeedbackURL != "https://builder.extreme.org/items/new" {
		t.Errorf("default FeedbackURL = %q", cfg.FeedbackURL)
	}
	t.Setenv("FEEDBACK_URL", "off")
	if cfg, _ := loadConfig(); cfg.FeedbackURL != "" {
		t.Errorf("FEEDBACK_URL=off left %q", cfg.FeedbackURL)
	}
}

func TestLoadConfigGitHubSignIn(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	t.Setenv("GITHUB_CLIENT_ID", "gh")
	if cfg, _ := loadConfig(); cfg.ClientID != "gh" {
		t.Error("off without Google configured dropped GitHub, the only sign-in")
	}
	t.Setenv("GOOGLE_CLIENT_ID", "g")
	if cfg, _ := loadConfig(); !cfg.GitHubLinkOnly || cfg.ClientID != "gh" {
		t.Errorf("GitHub sign-in on by default, or linking dropped: %v %q", cfg.GitHubLinkOnly, cfg.ClientID)
	}
	t.Setenv("GITHUB_SIGN_IN", "on")
	if cfg, _ := loadConfig(); cfg.GitHubLinkOnly || cfg.ClientID != "gh" {
		t.Error("GITHUB_SIGN_IN=on dropped GitHub")
	}
}

func TestLoadConfigVisitorCookie(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://x")
	for env, want := range map[string]string{"": visitorOff, "off": visitorOff, "domain": visitorDomain, "host": visitorHost} {
		t.Setenv("VISITOR_COOKIE", env)
		if cfg, err := loadConfig(); err != nil || cfg.VisitorCookie != want {
			t.Errorf("VISITOR_COOKIE=%q: %q, %v; want %q", env, cfg.VisitorCookie, err, want)
		}
	}
	t.Setenv("VISITOR_COOKIE", "example.org")
	if _, err := loadConfig(); err == nil {
		t.Error("VISITOR_COOKIE=example.org accepted")
	}
}
