package process

import (
	"reflect"
	"testing"
)

func TestScrubber(t *testing.T) {
	cases := []struct {
		name  string
		extra []string
		in    []string
		want  []string
	}{
		{
			name: "inline value after =",
			in:   []string{"mysql", "-u", "root", "--password=hunter2"},
			want: []string{"mysql", "-u", "root", "--password=********"},
		},
		{
			name: "value in the next argument",
			in:   []string{"psql", "--password", "hunter2", "-h", "db"},
			want: []string{"psql", "--password", "********", "-h", "db"},
		},
		{
			name: "environment-style assignment",
			in:   []string{"env", "PGPASSWORD=hunter2", "psql"},
			want: []string{"env", "PGPASSWORD=********", "psql"},
		},
		{
			name: "header with the token inline",
			in:   []string{"curl", "-H", "Authorization: Bearer abc"},
			want: []string{"curl", "-H", "Authorization:********"},
		},
		{
			name: "header split across arguments",
			in:   []string{"curl", "-H", "Authorization:", "Bearer", "abc"},
			want: []string{"curl", "-H", "Authorization:********", "Bearer", "********"},
		},
		{
			name: "substring match on the argument name",
			in:   []string{"app", "--db-password=x", "--api_key=y", "--auth-type=basic"},
			want: []string{"app", "--db-password=********", "--api_key=********", "--auth-type=********"},
		},
		{
			name: "short flags and ports are left alone",
			in:   []string{"ssh", "-p", "22", "host", "--port=8080"},
			want: []string{"ssh", "-p", "22", "host", "--port=8080"},
		},
		{
			name:  "custom word",
			extra: []string{"Stripe"},
			in:    []string{"app", "--stripe_key=sk_live"},
			want:  []string{"app", "--stripe_key=********"},
		},
		{
			name: "custom word not configured",
			in:   []string{"app", "--stripe_key=sk_live"},
			want: []string{"app", "--stripe_key=sk_live"},
		},
		{
			name: "empty",
			in:   nil,
			want: []string{},
		},
		{
			// Hyphens are the dominant CLI convention, and the built-in words
			// that carry an underscore used to match only their own spelling.
			name: "hyphenated spellings of the underscored words",
			in:   []string{"app", "--api-key=x", "--private-key=y", "--api.key=z"},
			want: []string{"app", "--api-key=********", "--private-key=********", "--api.key=********"},
		},
		{
			name: "access and session keys",
			in:   []string{"app", "--access-key=AKIA", "--session-key=s"},
			want: []string{"app", "--access-key=********", "--session-key=********"},
		},
		{
			// psql's --no-password takes no value: the database name is not a
			// secret, and masking it loses which database the process serves.
			name: "a negated flag does not swallow the next argument",
			in:   []string{"psql", "--no-password", "orders", "-h", "db"},
			want: []string{"psql", "--no-password", "orders", "-h", "db"},
		},
		{
			// Masking a flag's NAME protects nothing and makes the line
			// unreadable.
			name: "the next argument is a flag, not a value",
			in:   []string{"app", "--password", "--host", "db"},
			want: []string{"app", "--password", "--host", "db"},
		},
		{
			name: "credentials inside a connection string",
			in:   []string{"app", "--dsn=postgres://user:hunter2@db:5432/orders"},
			want: []string{"app", "--dsn=postgres://user:********@db:5432/orders"},
		},
		{
			name: "connection string with no user",
			in:   []string{"redis-cli", "-u", "redis://:hunter2@cache:6379"},
			want: []string{"redis-cli", "-u", "redis://:********@cache:6379"},
		},
		{
			name: "connection string as an environment assignment",
			in:   []string{"env", "DATABASE_URL=mysql://root:hunter2@db/app", "rails"},
			want: []string{"env", "DATABASE_URL=mysql://root:********@db/app", "rails"},
		},
		{
			name: "a URL without credentials is untouched",
			in:   []string{"curl", "https://api.example.com/v1/orders?limit=10"},
			want: []string{"curl", "https://api.example.com/v1/orders?limit=10"},
		},
		{
			name: "a password holding an @",
			in:   []string{"app", "postgres://user:hun@ter2@db:5432/orders"},
			want: []string{"app", "postgres://user:********@db:5432/orders"},
		},
		{
			name: "a password holding a slash",
			in:   []string{"app", "postgres://user:hun/ter2@db/orders"},
			want: []string{"app", "postgres://user:********@db/orders"},
		},
		{
			name: "a port and a later @ are no credentials",
			in:   []string{"npm", "http://registry:4873/@scope/pkg"},
			want: []string{"npm", "http://registry:4873/@scope/pkg"},
		},
		{
			name: "two connection strings in one argument",
			in:   []string{"app", "redis://:a@h1:6379,redis://:b@h2:6379"},
			want: []string{"app", "redis://:********@h1:6379,redis://:********@h2:6379"},
		},
		{
			name: "a secret further inside an argument",
			in: []string{
				"app", "--dsn=host=db user=app password=hunter2 dbname=x", "host=db password='a b' port=1",
				`{"user":"app","password":"hun\"ter2","port":1}`, "https://h.example/x?id=1&token=abc&v=2",
			},
			want: []string{
				"app", "--dsn=host=db user=app password=******** dbname=x", "host=db password=******** port=1",
				`{"user":"app","password":"********","port":1}`, "https://h.example/x?id=1&token=********&v=2",
			},
		},
		{
			name: "a host name holding a sensitive word",
			in:   []string{"curl", "https://auth.example.com:443/login"},
			want: []string{"curl", "https://auth.example.com:443/login"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := NewScrubber(c.extra).Scrub(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("Scrub(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}
