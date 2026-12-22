package redact

import (
	"errors"
	"net/url"
	"testing"
)

func TestCause(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"nothing to hide", `ent: constraint failed: pq: duplicate key value violates unique constraint "users_email_key" (23505)`, `ent: constraint failed: pq: duplicate key value violates unique constraint "users_email_key" (23505)`},
		{"address", "550 5.1.1 <some.body+x@mail.example.com>: Recipient address rejected", "550 5.1.1 <<redacted>>: Recipient address rejected"},
		{"connection URL", `cannot parse "postgres://app:p@ss@db.example.com:5432/app?sslmode=disable"`, `cannot parse "postgres://<redacted>@db.example.com:5432/app?sslmode=disable"`},
		{"URL without credentials", `Get "http://kratos:4434/sessions/a@b": EOF`, `Get "http://kratos:4434/sessions/a@b": EOF`},
		{"connection settings", "host=db user=app password=hunter22 dbname=app", "host=db user=app password=<redacted> dbname=app"},
		{"quoted connection settings", "password='two words' host=db", "password=<redacted> host=db"},
		{"argument of pgx", `failed to encode args[1]: unable to encode "Miku" into binary format for int8 (OID 20): cannot find encode plan`, "failed to encode args[1]: unable to encode <redacted> into binary format for int8 (OID 20): cannot find encode plan"},
		{"argument of PostgreSQL", `pq: invalid input syntax for type uuid: "Miku" (22P02)`, "pq: invalid input syntax for type uuid: <redacted> (22P02)"},
		{"JSON string", `json: cannot unmarshal JSON string "Mi\"ku" into Go int64 within "/id": invalid syntax`, `json: cannot unmarshal JSON string <redacted> into Go int64 within "/id": invalid syntax`},
		{"several lines", "failed to connect:\n\tdial tcp: refused\r\n\tdial tcp: timeout", "failed to connect: dial tcp: refused dial tcp: timeout"},
		{"what Text knows", "Get https://x.example/cb?code=abc123: EOF", "Get https://x.example/cb?code=<redacted> EOF"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := Cause(errors.New(tc.in)); got != tc.want {
				t.Fatalf("Cause = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCauseLeavesTheErrorAsItIs(t *testing.T) {
	const address = "https://x.example/cb?code=abc123"
	err := &url.Error{Op: "Get", URL: address, Err: errors.New("EOF")}
	Cause(err)
	if err.URL != address {
		t.Fatalf("URL = %q", err.URL)
	}
}
