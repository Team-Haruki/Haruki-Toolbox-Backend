package config

import (
	"strings"
	"testing"
)

func TestSMTPConnectionURIErrorsDoNotShowThePassword(t *testing.T) {
	for _, uri := range []string{
		"smtps://mailer:s3cr%zzet@smtp.example.com:465",
		"smtps://mailer:s3cr/et@smtp.example.com:465",
		"smtps://mailer:s3cret@smtp.example.com:46x",
		"smtps://mailer:s3cret@smtp.example.com:99999999999999999999",
		"smtps://mailer:s3cret@:465",
	} {
		t.Setenv("SMTP_CONNECTION_URI", uri)
		err := applySMTPConnectionURIFallback(&Config{})
		if err == nil {
			t.Errorf("%s was accepted", uri)
			continue
		}
		if text := err.Error(); strings.Contains(text, "s3cr") || strings.Contains(text, "mailer") || !strings.Contains(text, "SMTP_CONNECTION_URI") {
			t.Errorf("error for %s = %s", uri, text)
		}
	}
}
