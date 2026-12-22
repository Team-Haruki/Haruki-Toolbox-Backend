package bootstrap

import (
	"strings"
	"testing"
)

func TestDatabaseURLErrorsDoNotShowThePassword(t *testing.T) {
	for _, dsn := range []string{"postgres://app:s3cr%zzet@db.example.test/toolbox", "postgres://app:s3cr/et@db.example.test/toolbox"} {
		if _, err := openTunedSQLDB("postgres", dsn, 1, 1); err == nil || strings.Contains(err.Error(), "s3cr") {
			t.Errorf("open: %v", err)
		}
	}
	db, err := openTunedSQLDB("postgres", "postgres://app:s3cret@db.example.test/toolbox", 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
}
