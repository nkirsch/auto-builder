package secretenv

import (
	"os"
	"testing"
)

func TestLoad(t *testing.T) {
	t.Setenv("SECRETS", `{"A":"from-blob","B":"b","C":"c"}`)
	t.Setenv("SECRETS_APP", `{"D":"line1\nline2"}`)
	t.Setenv("B", "mounted")
	t.Setenv("C", "unset")
	t.Setenv("A", "")
	if err := Load(); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"A": "from-blob", "B": "mounted", "C": "c", "D": "line1\nline2"} {
		if got := os.Getenv(k); got != want {
			t.Errorf("%s = %q, want %q", k, got, want)
		}
	}
	if _, ok := os.LookupEnv("SECRETS"); ok {
		t.Error("SECRETS still set")
	}
}

func TestLoadBadJSON(t *testing.T) {
	t.Setenv("SECRETS_X", "not json")
	if err := Load(); err == nil {
		t.Fatal("want error")
	}
}
