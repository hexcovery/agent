package process

import (
	"regexp"
	"strings"
)

// defaultSensitiveWords are the argument names whose values are hidden by
// default. Matching is a case-insensitive substring of the argument name with
// `-` and `.` read as `_`, so "--db-password", "PGPASSWORD", "--api-key" and
// "--api_key" all count.
var defaultSensitiveWords = []string{
	"password", "passwd", "pwd", "secret", "token", "api_key", "apikey",
	"auth", "credential", "bearer", "private_key", "access_key", "session_key",
}

const scrubbedValue = "********"

// connectionString matches the credentials in a URL — postgres://user:pw@host,
// redis://:pw@host — wherever they appear: inside --dsn=, a DATABASE_URL
// assignment, or a bare argument. The scheme and the user survive, since they
// say what the process is talking to; only the password is replaced. A password
// may hold an @, or a slash unless it starts like a port (http://host:80/@a).
var connectionString = regexp.MustCompile(
	`([a-zA-Z][a-zA-Z0-9+.-]*://[^/:@\s]*:)(?:[^/?#\s]+|[^/?#@\s]*[^/?#@\s\d][^/?#@\s]*[/?#][^@\s]*)@`)

// embeddedPair matches name=value and "name": "value" inside an argument: a
// libpq connection string, a URL's query, a JSON document.
var embeddedPair = regexp.MustCompile(
	`([\w.-]+)(=)('[^']*'|"[^"]*"|[^\s"'&,;]+)|"([\w.-]+)"(\s*:\s*)"(?:[^"\\]|\\.)*"`)

// Scrubber hides secrets passed on a command line before it leaves the host.
type Scrubber struct {
	words []string
}

// NewScrubber builds a scrubber for the default sensitive words plus extra.
func NewScrubber(extra []string) *Scrubber {
	words := make([]string, 0, len(defaultSensitiveWords)+len(extra))
	words = append(words, defaultSensitiveWords...)
	for _, w := range extra {
		if w = normaliseKey(w); w != "" {
			words = append(words, w)
		}
	}
	return &Scrubber{words: words}
}

// Scrub returns the arguments with sensitive values replaced. Recognized
// shapes: --password=x and PASSWORD=x (inline value), "Authorization: Bearer x"
// (inline after a colon), "--password x" and "Bearer x" (the next argument is
// the value), the credentials inside any connection string, and name=value or
// "name": "value" further inside an argument.
//
// Short flags are NOT recognized: `-p` carries a password for mysql and a port
// for ssh, and nothing in an argument list says which program is being run.
// Neither is a value given as its own argument that starts with `-`: it reads
// as the next flag. Guessing would either leak or mangle; the limits are
// documented instead.
func (s *Scrubber) Scrub(args []string) []string {
	out := make([]string, len(args))
	hideNext := false
	for i, arg := range args {
		if hideNext {
			hideNext = false
			// Taken as the next flag: hiding a flag's name protects nothing
			// and makes the command line unreadable.
			if !strings.HasPrefix(arg, "-") {
				out[i] = scrubbedValue
				continue
			}
		}
		key, sep := splitArg(arg)
		if !s.sensitive(key) {
			out[i] = s.maskPairs(connectionString.ReplaceAllString(arg, "${1}"+scrubbedValue+"@"))
			continue
		}
		if sep == "" {
			out[i] = arg
			// A negated flag is a boolean and takes no value, so the argument
			// after `--no-password` is the database name, not a secret.
			hideNext = !negatedFlag(key)
			continue
		}
		out[i] = key + sep + scrubbedValue
	}
	return out
}

func (s *Scrubber) maskPairs(arg string) string {
	return embeddedPair.ReplaceAllStringFunc(arg, func(pair string) string {
		m := embeddedPair.FindStringSubmatch(pair)
		switch {
		case m[1] != "" && s.sensitive(m[1]):
			return m[1] + m[2] + scrubbedValue
		case m[4] != "" && s.sensitive(m[4]):
			return `"` + m[4] + `"` + m[5] + `"` + scrubbedValue + `"`
		}
		return pair
	})
}

// splitArg separates an argument into its name and the separator that
// introduces an inline value ("=" or ":"), empty when there is none.
func splitArg(arg string) (key, sep string) {
	if i := strings.IndexAny(arg, "=:"); i >= 0 {
		return arg[:i], arg[i : i+1]
	}
	return arg, ""
}

// normaliseKey lowercases an argument name, drops its leading dashes and reads
// `-` and `.` as `_`, so one spelling of a word matches every convention.
func normaliseKey(key string) string {
	key = strings.ToLower(strings.TrimSpace(strings.TrimLeft(key, "-")))
	return strings.NewReplacer("-", "_", ".", "_").Replace(key)
}

func (s *Scrubber) sensitive(key string) bool {
	key = normaliseKey(key)
	for _, w := range s.words {
		if strings.Contains(key, w) {
			return true
		}
	}
	return false
}

// negatedFlag reports whether a name reads as a boolean switch turning
// something off — `--no-password`, `--disable-auth` — rather than as an option
// introducing a value.
func negatedFlag(key string) bool {
	key = normaliseKey(key)
	return strings.HasPrefix(key, "no_") || strings.HasPrefix(key, "disable_")
}
