package config

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseAppliesDefaults(t *testing.T) {
	t.Setenv("TEST_MASTODON_TOKEN", "secret")
	cfg, err := Parse([]byte(`
mastodon:
  instance_url: "https://mastodon.example"
  access_token: "${TEST_MASTODON_TOKEN}"
queue:
  retry_delay: "90m"
`))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mastodon.AccessToken != "secret" {
		t.Errorf("環境変数が展開されていません: %q", cfg.Mastodon.AccessToken)
	}
	if cfg.Queue.RetryDelay != 90*time.Minute {
		t.Errorf("retry_delay = %s", cfg.Queue.RetryDelay)
	}
	if err := errors.Join(cfg.Validate(), cfg.Mastodon.ValidateCredentials()); err != nil {
		t.Errorf("正しい設定がエラーになりました: %v", err)
	}
	def := Default()
	if cfg.IntervalMinutes != def.IntervalMinutes || cfg.Git.Branch != def.Git.Branch ||
		cfg.Mastodon.MaxCharacters != def.Mastodon.MaxCharacters || cfg.Queue.MaxAttempts != def.Queue.MaxAttempts {
		t.Errorf("既定値が使われていません: %+v", cfg)
	}
}

func TestValidateRejectsInvalid(t *testing.T) {
	t.Setenv("TEST_EMPTY_TOKEN", "")
	cfg, err := Parse([]byte(`
interval_minutes: 0
mastodon:
  instance_url: ""
  access_token: "${TEST_EMPTY_TOKEN}"
  visibility: "secret"
log:
  level: "verbose"
`))
	if err != nil {
		t.Fatal(err)
	}
	err = errors.Join(cfg.Validate(), cfg.Mastodon.ValidateCredentials())
	if err == nil {
		t.Fatal("エラーになるべきです")
	}
	for _, want := range []string{"interval_minutes", "instance_url", "access_token", "visibility", "log.level"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("エラーに %q が含まれていません: %v", want, err)
		}
	}
}

func TestParseRejectsBrokenYAML(t *testing.T) {
	if _, err := Parse([]byte("mastodon: [")); err == nil {
		t.Fatal("エラーになるべきです")
	}
}

func TestLoadMissingFile(t *testing.T) {
	if _, err := Load(t.TempDir() + "/missing.yaml"); err == nil {
		t.Fatal("エラーになるべきです")
	}
}
