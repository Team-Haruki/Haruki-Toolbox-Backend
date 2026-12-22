package redact

import (
	"regexp"
	"strings"
)

// causePatterns are what an error from a store, a mail server or Kratos repeats
// besides the credentials Text knows.
var causePatterns = []struct {
	pattern     *regexp.Regexp
	replacement string
}{
	// User and password of a connection URL. Before the addresses, which would
	// take the password and the host for one.
	{regexp.MustCompile(`(://)[^/\s"'` + "`" + `<>]*@`), "${1}" + Placeholder + "@"},
	// The password in a list of connection settings (host=... password=...).
	{regexp.MustCompile(`(?i)\b(password\s*=\s*)(?:'[^']*'|[^\s'"&;]+)`), "${1}" + Placeholder},
	{regexp.MustCompile(`[A-Za-z0-9._%+\-]+@[A-Za-z0-9\-]+(?:\.[A-Za-z0-9\-]+)+`), Placeholder},
	// Values, as encoding/json, pgx and PostgreSQL quote them.
	{regexp.MustCompile(`(unable to encode ).*( into )`), "${1}" + Placeholder + "${2}"},
	{regexp.MustCompile(`(JSON string )"(?:[^"\\]|\\.)*"`), "${1}" + Placeholder},
	{regexp.MustCompile(`(invalid input (?:syntax|value) for [^:]*: )".*"`), "${1}" + Placeholder},
}

// Cause returns the message of err for the log line of a failed request: on one
// line, without what Text removes, and without e-mail addresses, the
// credentials of connection strings and the values of JSON strings and of SQL
// arguments. Unlike Error it leaves err as it is, because several requests can
// fail with the same one.
func Cause(err error) string {
	text := Text(strings.Join(strings.Fields(err.Error()), " "))
	for _, rule := range causePatterns {
		text = rule.pattern.ReplaceAllString(text, rule.replacement)
	}
	return text
}
