package tf

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testAccessKey = "AKIAIOSFODNN7EXAMPLE"
	testSecretKey = "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY"
	testJWT       = "eyJhbGciOiJSUzI1NiIsImtpZCI6IjEifQ.eyJzdWIiOiJyZXBvOmFjbWUvaW5mcmEiLCJhdWQiOiJzdGFja29yZGVyIn0.c2lnbmF0dXJlLWJ5dGVz"
	testGHP       = "ghp_R4nd0mT0k3nV4lu3F0rT3st1ng0nlyAbCd"
)

func TestRedact(t *testing.T) {
	r := NewRedactor([]string{"s3cr3t-db-pass", "multi\nline-secret", "abc", "", `quote"inside`})
	tests := []struct {
		name string
		in   string
		want string
	}{
		{name: "aws access key id", in: "access_key = " + testAccessKey, want: "access_key = ***"},
		{name: "aws session key id", in: "key ASIAY34FZKBOKMUTVV7A in use", want: "key *** in use"},
		{name: "aws secret key env", in: "AWS_SECRET_ACCESS_KEY=" + testSecretKey, want: "AWS_SECRET_ACCESS_KEY=***"},
		{name: "aws secret key ini", in: "aws_secret_access_key = " + testSecretKey, want: "aws_secret_access_key = ***"},
		{name: "aws secret key json", in: `{"secret_access_key": "` + testSecretKey + `"}`, want: `{"secret_access_key": "***"}`},
		{name: "aws secret key sts json", in: `"SecretAccessKey": "` + testSecretKey + `",`, want: `"SecretAccessKey": "***",`},
		{name: "aws secret key hcl", in: `  + secret_access_key = "` + testSecretKey + `"`, want: `  + secret_access_key = "***"`},
		{name: "github classic token", in: "token " + testGHP + " leaked", want: "token *** leaked"},
		{name: "github oauth token", in: "gho_16C7e42F292c6912E7710c838347Ae178B4a", want: "***"},
		{name: "github user token", in: "ghu_16C7e42F292c6912E7710c838347Ae178B4a", want: "***"},
		{name: "github installation token", in: "Authorization: token ghs_16C7e42F292c6912E7710c838347Ae178B4a", want: "Authorization: token ***"},
		{name: "github refresh token", in: "ghr_1B4a2e77838347a7E420ce178F2E7c6912E169246c34E1ccbF66C46812d16D5B1A9Dc86A1498", want: "***"},
		{name: "github fine grained token", in: "github_pat_11ABCDEFG0123456789_abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ012345", want: "***"},
		{name: "slack bot token", in: "SLACK=xoxb-123456789012-1234567890123-AbCdEfGhIjKlMnOpQrStUvWx", want: "SLACK=***"},
		{name: "slack user token", in: "xoxp-123456789012-123456789012-123456789012-abcdef0123456789abcdef0123456789", want: "***"},
		{name: "slack other prefixes", in: "xoxa-2-1234567890 xoxr-1234567890ab xoxs-1234567890ab", want: "*** *** ***"},
		{
			name: "rsa private key heredoc",
			in:   "  + private_key_pem = <<-EOT\n        -----BEGIN RSA PRIVATE KEY-----\n        MIIEpAIBAAKCAQEA0Z3VS5JJcds3xfn/ygWyF8PbnGy0AHB7MhgHcT\n        -----END RSA PRIVATE KEY-----\n    EOT\n",
			want: "  + private_key_pem = <<-EOT\n        -----BEGIN RSA PRIVATE KEY-----***-----END RSA PRIVATE KEY-----\n    EOT\n",
		},
		{
			name: "openssh private key in json string",
			in:   `{"key": "-----BEGIN OPENSSH PRIVATE KEY-----\nb3BlbnNzaC1rZXktdjEAAAAA\n-----END OPENSSH PRIVATE KEY-----\n"}`,
			want: `{"key": "-----BEGIN OPENSSH PRIVATE KEY-----***-----END OPENSSH PRIVATE KEY-----\n"}`,
		},
		{
			name: "two pkcs8 keys",
			in:   "-----BEGIN PRIVATE KEY-----\nAAAA\n-----END PRIVATE KEY-----\nkeep me\n-----BEGIN ENCRYPTED PRIVATE KEY-----\nBBBB\n-----END ENCRYPTED PRIVATE KEY-----",
			want: "-----BEGIN PRIVATE KEY-----***-----END PRIVATE KEY-----\nkeep me\n-----BEGIN ENCRYPTED PRIVATE KEY-----***-----END ENCRYPTED PRIVATE KEY-----",
		},
		{
			name: "unterminated private key",
			in:   "before\n-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIIrYSSNQFaA2Hwf1duRSxKtLYX5CB04fSeQ6tF1aY/PuoAoGCCqGSM49\n",
			want: "before\n-----BEGIN EC PRIVATE KEY-----***",
		},
		{name: "jwt", in: "Bearer " + testJWT, want: "Bearer ***"},
		{name: "jwt with empty signature", in: "tok=eyJhbGciOiJub25lIn0.eyJzdWIiOiJ4In0.", want: "tok=***"},
		{name: "json password", in: `{"password": "hunter2"}`, want: `{"password": "***"}`},
		{name: "json prefixed secret key", in: `"client_secret":"abc123xyz"`, want: `"client_secret":"***"`},
		{name: "json escaped quote in value", in: `{"db_password": "a\"b\\c"}`, want: `{"db_password": "***"}`},
		{name: "hcl password", in: `    password = "hunter2"`, want: `    password = "***"`},
		{name: "hcl api token", in: `  + api_token   = "tok-9f8e7d"`, want: `  + api_token   = "***"`},
		{name: "hcl update old and new", in: `  ~ password = "old-value" -> "new-value"`, want: `  ~ password = "***" -> "***"`},
		{name: "hcl update to null", in: `  - master_password = "old-value" -> null`, want: `  - master_password = "***" -> null`},
		{name: "hcl quoted map key", in: `      + "DB_PASSWORD" = "p@ss"`, want: `      + "DB_PASSWORD" = "***"`},
		{name: "hcl session header", in: `"x-amz-security-token" = "FwoGZXIvYXdzEBYaDH"`, want: `"x-amz-security-token" = "***"`},
		{name: "env style token", in: "export GITHUB_TOKEN=abcdef123456 && run", want: "export GITHUB_TOKEN=*** && run"},
		{name: "env style password", in: "DB_PASSWORD=hunter2", want: "DB_PASSWORD=***"},
		{name: "extra literal", in: "connecting with s3cr3t-db-pass to db", want: "connecting with *** to db"},
		{name: "extra literal each line", in: "a line-secret b multi c", want: "a *** b *** c"},
		{name: "extra literal json escaped", in: `"value": "quote\"inside"`, want: `"value": "***"`},
		{name: "several secrets on one line", in: testAccessKey + " " + testGHP + " " + testJWT, want: "*** *** ***"},
		{name: "url password in plan", in: `  + value = "postgres://app:hunter2@db.acme.internal:5432/app"`, want: `  + value = "postgres://app:***@db.acme.internal:5432/app"`},
		{name: "url password in module source", in: "Error: Failed to download module from git::https://acme-ci:s3cr3t-Pass@git.acme.example/modules.git//vpc?ref=v1.2.0", want: "Error: Failed to download module from git::https://acme-ci:***@git.acme.example/modules.git//vpc?ref=v1.2.0"},
		{name: "url percent encoded password", in: "redis://default:p%40ss%3Aw0rd@cache.acme.internal:6379/0", want: "redis://default:***@cache.acme.internal:6379/0"},
		{name: "url password with raw at and colon", in: "amqp://app:p@ss:w0rd@mq.acme.internal/vhost", want: "amqp://app:***@mq.acme.internal/vhost"},
		{name: "url password without user", in: "redis://:hunter2@cache.acme.internal", want: "redis://:***@cache.acme.internal"},
		{name: "url password in env style value", in: "DATABASE_URL=postgresql://app:hunter2@db/app", want: "DATABASE_URL=postgresql://app:***@db/app"},
		{name: "url password in json", in: `{"url":"mysql://root:hunter2@10.0.0.5:3306/app"}`, want: `{"url":"mysql://root:***@10.0.0.5:3306/app"}`},
		{name: "url password with apostrophe", in: "postgres://app:hunt'er2@db.acme.internal/app", want: "postgres://app:***@db.acme.internal/app"},
		{name: "url user with apostrophe", in: "postgres://o'brien:hunter2@db.acme.internal/app", want: "postgres://o'brien:***@db.acme.internal/app"},
		{name: "url password in single quotes", in: "DATABASE_URL='postgres://app:hunter2@db/app'", want: "DATABASE_URL='postgres://app:***@db/app'"},
		{name: "two url passwords on one line", in: "https://a:one1@x.example https://b:two2@y.example", want: "https://a:***@x.example https://b:***@y.example"},

		{name: "resource address with secret", in: "  # module.secrets.aws_secretsmanager_secret.db will be created", want: "  # module.secrets.aws_secretsmanager_secret.db will be created"},
		{name: "resource address with token", in: `resource "aws_ssm_parameter" "api_token" {`, want: `resource "aws_ssm_parameter" "api_token" {`},
		{name: "sensitive value marker", in: "  + password = (sensitive value)", want: "  + password = (sensitive value)"},
		{name: "known after apply", in: "  ~ token = (known after apply)", want: "  ~ token = (known after apply)"},
		{name: "numeric setting", in: "  + minimum_password_length = 16", want: "  + minimum_password_length = 16"},
		{name: "key not ending in keyword", in: `  + secret_id = "arn:aws:secretsmanager:eu-west-1:123456789012:secret:db"`, want: `  + secret_id = "arn:aws:secretsmanager:eu-west-1:123456789012:secret:db"`},
		{name: "token type", in: `{"token_type": "Bearer", "expires_in": 3600}`, want: `{"token_type": "Bearer", "expires_in": 3600}`},
		{name: "password policy", in: `"password_policy": "strict"`, want: `"password_policy": "strict"`},
		{name: "empty password", in: `"password": ""`, want: `"password": ""`},
		{name: "prose token", in: "Error: the token expired; request a new token and retry", want: "Error: the token expired; request a new token and retry"},
		{name: "prose password colon", in: "password: must be at least 8 characters", want: "password: must be at least 8 characters"},
		{name: "sha256 hash", in: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855", want: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{name: "git sha", in: "commit 9fceb02d0ae598e95dc970b74767f19372d61af8", want: "commit 9fceb02d0ae598e95dc970b74767f19372d61af8"},
		{name: "uuid", in: "run 3fa85f64-5717-4562-b3fc-2c963f66afa6", want: "run 3fa85f64-5717-4562-b3fc-2c963f66afa6"},
		{name: "iam arn", in: `role_arn = "arn:aws:iam::123456789012:role/stackorder-plan"`, want: `role_arn = "arn:aws:iam::123456789012:role/stackorder-plan"`},
		{name: "short access key lookalike", in: "AKIAEXAMPLE is not a key", want: "AKIAEXAMPLE is not a key"},
		{name: "access key inside word", in: "XAKIAIOSFODNN7EXAMPLEX", want: "XAKIAIOSFODNN7EXAMPLEX"},
		{name: "github prefix in prose", in: "classic tokens start with ghp_ and are 40 characters", want: "classic tokens start with ghp_ and are 40 characters"},
		{name: "slack prefix in prose", in: "Slack bot tokens look like xoxb-...", want: "Slack bot tokens look like xoxb-..."},
		{name: "dotted identifier", in: "module.vpc.aws_subnet.private[0].id", want: "module.vpc.aws_subnet.private[0].id"},
		{name: "public key block", in: "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE\n-----END PUBLIC KEY-----", want: "-----BEGIN PUBLIC KEY-----\nMFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAE\n-----END PUBLIC KEY-----"},
		{name: "base64 user data", in: `user_data = "IyEvYmluL2Jhc2gKZWNobyBoZWxsbw=="`, want: `user_data = "IyEvYmluL2Jhc2gKZWNobyBoZWxsbw=="`},
		{name: "short extra literal ignored", in: "abc and abcd", want: "abc and abcd"},
		{name: "lower case env style not masked", in: "db_password=hunter2 in docs", want: "db_password=hunter2 in docs"},
		{name: "url with port and no userinfo", in: `  + endpoint = "https://api.acme.example:8443/v1"`, want: `  + endpoint = "https://api.acme.example:8443/v1"`},
		{name: "url with user name only", in: "ssh://git@github.com/acme/infra.git", want: "ssh://git@github.com/acme/infra.git"},
		{name: "url with user name and port", in: "ssh://git@github.com:22/acme/infra.git", want: "ssh://git@github.com:22/acme/infra.git"},
		{name: "url with at in query", in: "https://api.acme.example:8443?owner=ops@acme.example", want: "https://api.acme.example:8443?owner=ops@acme.example"},
		{name: "url with at in path", in: "https://registry.acme.example:5000/v2/app@sha256:abcd", want: "https://registry.acme.example:5000/v2/app@sha256:abcd"},
		{name: "url with at in fragment", in: "https://docs.acme.example:443#ops@acme", want: "https://docs.acme.example:443#ops@acme"},
		{name: "url ends before a later at", in: "see https://acme.example:443 or mail ops@acme.example", want: "see https://acme.example:443 or mail ops@acme.example"},
		{name: "url already masked", in: "postgres://app:***@db.acme.internal/app", want: "postgres://app:***@db.acme.internal/app"},
		{name: "scp style git address", in: "git@github.com:acme/infra.git", want: "git@github.com:acme/infra.git"},
	}
	require.GreaterOrEqual(t, len(tests), 30)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := r.Redact(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, r.Redact(got), "Redact must be idempotent")
		})
	}
}

func TestRedactNilAndEmpty(t *testing.T) {
	tests := []struct {
		name string
		r    *Redactor
	}{
		{name: "nil redactor", r: nil},
		{name: "no extras", r: NewRedactor(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, "key "+Mask, tt.r.Redact("key "+testAccessKey))
			assert.Equal(t, "plain text", tt.r.Redact("plain text"))
		})
	}
}

func TestRedactLongestLiteralFirst(t *testing.T) {
	r := NewRedactor([]string{"pass", "password-long-secret"})
	assert.Equal(t, "x *** y", r.Redact("x password-long-secret y"))
}

func TestRedactOverlappingLiterals(t *testing.T) {
	tests := []struct {
		name  string
		extra []string
		in    string
		want  string
	}{
		{name: "end of the shorter is the start of the longer", extra: []string{"abcd1234", "1234wxyz5678"}, in: "x abcd1234wxyz5678 y", want: "x *** y"},
		{name: "end of the longer is the start of the shorter", extra: []string{"1234wxyz5678", "5678abcd"}, in: "x 1234wxyz5678abcd y", want: "x *** y"},
		{name: "longer value first in the text", extra: []string{"hunter2pw", "2pwXYZsecret"}, in: "v=hunter2pwXYZsecret", want: "v=***"},
		{name: "chain of three values", extra: []string{"aaaa1111", "1111bbbb", "bbbbcccc"}, in: "aaaa1111bbbbcccc!", want: "***!"},
		{name: "value overlapping itself", extra: []string{"abcabc"}, in: "[abcabcabc]", want: "[***]"},
		{name: "adjacent values stay apart", extra: []string{"abcd1234", "wxyz5678"}, in: "abcd1234wxyz5678", want: Mask + Mask},
		{name: "separate occurrences", extra: []string{"abcd1234"}, in: "abcd1234 and abcd1234", want: "*** and ***"},
		{name: "keyword of an assignment inside the span", extra: []string{"abcd1234", "1234password"}, in: `abcd1234password = "other-sensitive-value"`, want: `*** = "***"`},
		{name: "start of an access key inside the span", extra: []string{"abcd1234", "1234 AKIA"}, in: "abcd1234 " + testAccessKey + " y", want: "*** y"},
		{name: "keyword of an env assignment inside the span", extra: []string{"ABCD1234", "1234_TOKEN"}, in: "XYZ_ABCD1234_TOKEN=s3cr3tvalue", want: "XYZ_***=***"},
		{name: "merged mask forming another value", extra: []string{"abcabc", "a***b"}, in: "aabcabcabcb", want: "***"},
		{name: "value overlapping itself in a long run", extra: []string{"aaaa"}, in: "<" + strings.Repeat("a", 1<<16) + ">", want: "<***>"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := NewRedactor(tt.extra)
			got := r.Redact(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, r.Redact(got))
		})
	}
}

func TestRedactVarFileSnippets(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "single line json var file",
			in: "Error: Invalid value for input variable\n\n" +
				"  on secrets.auto.tfvars.json line 1:\n" +
				"   1: {\"api_key\":\"k-9f8e7d6c5b4a\",\"db_connection_string\":\"postgres://app:hunter2@db.acme.internal/app\",\"subnets\":\"subnet-1\"}\n\n" +
				"The given value is not suitable for var.subnets declared at main.tf:9,1-19:\nlist of string required, but have string.\n",
			want: "Error: Invalid value for input variable\n\n" +
				"  on secrets.auto.tfvars.json line 1:\n" +
				"   1: ***\n\n" +
				"The given value is not suitable for var.subnets declared at main.tf:9,1-19:\nlist of string required, but have string.\n",
		},
		{
			name: "multi line hcl snippet",
			in: "Error: Unterminated template string\n\n" +
				"  on prod.tfvars line 2, in api_key:\n" +
				"   2: api_key = \"k-9f8e7d6c5b4a\n" +
				"   3: dsn     = \"postgres://app:hunter2@db/app\"\n" +
				"   4: \n\n" +
				"No closing marker was found for the string.\n",
			want: "Error: Unterminated template string\n\n" +
				"  on prod.tfvars line 2, in api_key:\n" +
				"   2: ***\n" +
				"   3: ***\n" +
				"   4: \n\n" +
				"No closing marker was found for the string.\n",
		},
		{
			name: "bordered diagnostic",
			in: "╷\n│ Error: Invalid value for input variable\n│ \n" +
				"│   on secrets.tfvars line 1:\n" +
				"│    1: webhook_url = \"https://hooks.acme.example/T0/B0/abcdef\"\n" +
				"│ \n│ The given value is not suitable.\n╵\n",
			want: "╷\n│ Error: Invalid value for input variable\n│ \n" +
				"│   on secrets.tfvars line 1:\n" +
				"│    1: ***\n" +
				"│ \n│ The given value is not suitable.\n╵\n",
		},
		{
			name: "var file name holding the mask",
			in:   "  on prod***.tfvars line 1:\n   1: dsn = \"private-value\" +\n",
			want: "  on prod***.tfvars line 1:\n   1: ***\n",
		},
		{
			name: "var file with any name",
			in:   "  on ../vars/prod.json line 12:\n  12: {\"dsn\": \"postgres://u:p@h/d\"}\n",
			want: "  on ../vars/prod.json line 12:\n  12: ***\n",
		},
		{
			name: "backend config file",
			in:   "  on backend.hcl line 3:\n   3: conn_str = \"postgres://u:p@h/d\"\n",
			want: "  on backend.hcl line 3:\n   3: ***\n",
		},
		{
			name: "crlf line endings",
			in:   "  on a.tfvars line 1:\r\n   1: dsn = \"x://u:p@h\"\r\n",
			want: "  on a.tfvars line 1:\r\n   1: ***\r\n",
		},
		{
			name: "only the quoted snippet",
			in:   "  on a.tfvars line 9:\n   9: k = \"v-123456\"\n    ├────────────────\n   10: not a snippet line\n",
			want: "  on a.tfvars line 9:\n   9: ***\n    ├────────────────\n   10: not a snippet line\n",
		},
		{
			name: "configuration snippet kept",
			in:   "  on main.tf line 9, in variable \"subnets\":\n   9: variable \"subnets\" {\n",
			want: "  on main.tf line 9, in variable \"subnets\":\n   9: variable \"subnets\" {\n",
		},
		{
			name: "json and opentofu configuration kept",
			in:   "  on main.tf.json line 2:\n   2: {\"a\": 1}\n  on main.tofu line 3:\n   3: locals {\n  on x.tofu.json line 4:\n   4: {}\n",
			want: "  on main.tf.json line 2:\n   2: {\"a\": 1}\n  on main.tofu line 3:\n   3: locals {\n  on x.tofu.json line 4:\n   4: {}\n",
		},
		{
			name: "var file after a configuration snippet",
			in:   "  on main.tf line 1:\n   1: a = 1\n\n  on b.tfvars line 1:\n   1: b = \"x-1234\"\n",
			want: "  on main.tf line 1:\n   1: a = 1\n\n  on b.tfvars line 1:\n   1: ***\n",
		},
		{
			name: "numbered lines without a reference",
			in:   "Plan:\n   1: k = \"v-123456\"\n",
			want: "Plan:\n   1: k = \"v-123456\"\n",
		},
	}
	r := NewRedactor(nil)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := r.Redact(tt.in)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, r.Redact(got), "Redact must be idempotent")
		})
	}
}

func TestRedactSnippetsBeforeLiterals(t *testing.T) {
	r := NewRedactor([]string{"line", "secrets"})
	in := "  on secrets.auto.tfvars.json line 1:\n   1: {\"api_key\":\"k-9f8e7d6c5b4a\"}\n"
	got := r.Redact(in)
	assert.Equal(t, "  on ***.auto.tfvars.json *** 1:\n   1: ***\n", got)
	assert.Equal(t, got, r.Redact(got))
}

func TestRedactConfigurationSnippetUnderMaskedName(t *testing.T) {
	tests := []struct{ literal, want string }{
		{literal: "main.tf.json", want: "Error: Invalid input\n\n  on *** line 1:\n   1: ***\n"},
		{literal: "main", want: "Error: Invalid input\n\n  on ***.tf.json line 1:\n   1: ***\n"},
		{literal: "other", want: "Error: Invalid input\n\n  on main.tf.json line 1:\n   1: a = 1\n"},
	}
	for _, tt := range tests {
		t.Run(tt.literal, func(t *testing.T) {
			r := NewRedactor([]string{tt.literal})
			got := r.Redact("Error: Invalid input\n\n  on main.tf.json line 1:\n   1: a = 1\n")
			assert.Equal(t, tt.want, got)
			assert.Equal(t, got, r.Redact(got))
		})
	}
}

func TestExitErrorMasksQuotedLastLine(t *testing.T) {
	err := &ExitError{Command: "hook pre-plan", ExitCode: 1, Output: "Warning: Value for undeclared variable\n\n  on secrets.tfvars line 1:\n   1: dsn = \"postgres://app:pw@db/app\"\n"}
	assert.Equal(t, "hook pre-plan exited with code 1: 1: ***", err.Error())
	err.Output = "done\n   1: k = \"v\"\n"
	assert.Equal(t, `hook pre-plan exited with code 1: 1: k = "v"`, err.Error())
}

func TestSnippetMasker(t *testing.T) {
	var s SnippetMasker
	lines := []struct{ in, want, src string }{
		{in: "  on secrets.tfvars line 1:", want: "  on secrets.tfvars line 1:"},
		{in: "   1: api_key = \"k-9f8e7d6c5b4a\"", want: "   1: ***", src: `api_key = "k-9f8e7d6c5b4a"`},
		{in: "   2: ***", want: "   2: ***"},
		{in: "", want: ""},
		{in: "   3: dsn = \"x\"", want: "   3: dsn = \"x\""},
	}
	for _, l := range lines {
		got, src := s.Line(l.in)
		assert.Equal(t, l.want, got, l.in)
		assert.Equal(t, l.src, src, l.in)
	}
}

func TestRedactValues(t *testing.T) {
	r := NewRedactor([]string{"correct-horse", `quote"inside`, "abcd1234", "1234wxyz5678"})
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{name: "nothing to redact", in: "plain text", want: nil},
		{name: "quoted assignment", in: `  + password = "hunter2hunter2"`, want: []string{"hunter2hunter2"}},
		{name: "change from one secret to another", in: `  ~ token = "old-token-1" -> "new-token-2"`, want: []string{"old-token-1", "new-token-2"}},
		{name: "literal", in: "value correct-horse", want: []string{"correct-horse"}},
		{name: "repeated literal", in: "correct-horsecorrect-horse!", want: []string{"correct-horse"}},
		{name: "overlapping literals", in: "x abcd1234wxyz5678 y", want: []string{"abcd1234wxyz5678"}},
		{name: "json escaped literal", in: `"v": "quote\"inside"`, want: []string{`quote\"inside`}},
		{name: "access key", in: "key AKIAABCDEFGHIJKLMNOP used", want: []string{"AKIAABCDEFGHIJKLMNOP"}},
		{name: "env assignment", in: "DB_PASSWORD=hunter2hunter2 next", want: []string{"hunter2hunter2"}},
		{name: "single line key", in: `pem = "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEE\n-----END EC PRIVATE KEY-----"`, want: []string{`\nMHcCAQEE\n`}},
		{name: "url password", in: `  + value = "postgres://app:hunter2@db/app"`, want: []string{"hunter2"}},
		{name: "url password with apostrophe", in: `  + value = "postgres://app:hunt'er2@db/app"`, want: []string{"hunt'er2"}},
		{name: "url password holding a token", in: "postgres://app:pre@" + testGHP + "@" + testGHP, want: []string{testGHP, "pre@" + testGHP}},
		{name: "url password holding a literal", in: "postgres://app:correct-horse9@db/app", want: []string{"correct-horse9"}},
		{name: "assigned value holding a literal", in: `password = "correct-horseXYZ"`, want: []string{"correct-horseXYZ"}},
		{name: "assigned value holding stars", in: `password = "abc***def"`, want: []string{"abc***def"}},
		{name: "already masked text", in: `x *** y password = "***" postgres://app:***@db`, want: nil},
		{name: "assigned value ending in a multibyte character", in: `password = "geheimé"`, want: []string{"geheimé"}},
		{name: "url password of multibyte characters", in: "postgres://app:pässwö€@db/app", want: []string{"pässwö€"}},
		{name: "multibyte text before a value", in: `ünïcödé € password = "日本語の秘密"`, want: []string{"日本語の秘密"}},
		{name: "multibyte url password holding a token", in: "postgres://app:€" + testGHP + "€@db/app", want: []string{testGHP, "€" + testGHP + "€"}},
		{name: "multibyte value holding a literal", in: `password = "é correct-horse ü"`, want: []string{"é correct-horse ü"}},
		{
			name: "var file snippet",
			in:   "  on prod.tfvars line 1:\n   1: db_token = \"tok-123456\"\nDB_PASSWORD=hunter2hunter2\n",
			want: []string{"tok-123456", `db_token = "tok-123456"`, "hunter2hunter2"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			red, values := r.RedactValues(tt.in)
			assert.Equal(t, r.Redact(tt.in), red)
			assert.Equal(t, tt.want, values)
		})
	}
	red, values := (*Redactor)(nil).RedactValues("key " + testAccessKey)
	assert.Equal(t, "key "+Mask, red)
	assert.Equal(t, []string{testAccessKey}, values)
}

func FuzzRedactValues(f *testing.F) {
	for _, seed := range []string{
		`password = "geheimé"`,
		"postgres://app:pässwö€@db/app",
		"postgres://app:€" + testGHP + "€@db/app",
		"é correct-horse ü AKIAABCDEFGHIJKLMNOP",
		"  on prod.tfvars line 1:\n   1: token = \"秘密の値\"\n",
		"-----BEGIN PRIVATE KEY-----\nÄÖÜ\n-----END PRIVATE KEY-----",
	} {
		f.Add(seed)
	}
	r := NewRedactor([]string{"correct-horse", "ÄÖÜ€"})
	f.Fuzz(func(t *testing.T, text string) {
		red, values := r.RedactValues(text)
		assert.Equal(t, r.Redact(text), red)
		for _, v := range values {
			assert.Contains(t, text, v)
		}
	})
}

func TestMaskCommands(t *testing.T) {
	tests := []struct {
		name    string
		secrets []string
		want    []string
	}{
		{name: "none", secrets: nil, want: nil},
		{name: "single", secrets: []string{"s3cr3t-value"}, want: []string{"::add-mask::s3cr3t-value"}},
		{name: "dedup and short skipped", secrets: []string{"s3cr3t-value", "abc", "", "s3cr3t-value"}, want: []string{"::add-mask::s3cr3t-value"}},
		{name: "multi line", secrets: []string{"line-one\r\nline-two\n\nline-one"}, want: []string{"::add-mask::line-one", "::add-mask::line-two"}},
		{name: "percent escaped", secrets: []string{"100%0Asecret"}, want: []string{"::add-mask::100%250Asecret"}},
		{name: "carriage return inside", secrets: []string{"a\rbcdef"}, want: []string{"::add-mask::a%0Dbcdef"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, MaskCommands(tt.secrets))
		})
	}
}

func TestTruncate(t *testing.T) {
	lines := strings.Repeat("0123456789\n", 100)
	tests := []struct {
		name     string
		text     string
		max      int
		wantCut  bool
		wantKeep string
	}{
		{name: "fits", text: "short\n", max: 100, wantKeep: "short\n"},
		{name: "exact fit", text: lines, max: len(lines), wantKeep: lines},
		{name: "cut at line boundary", text: lines, max: 400, wantCut: true},
		{name: "single long line", text: strings.Repeat("x", 1000), max: 300, wantCut: true},
		{name: "multibyte single line", text: strings.Repeat("é", 1000), max: 301, wantCut: true},
		{name: "budget smaller than note", text: lines, max: 10, wantCut: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, cut := Truncate(tt.text, tt.max)
			assert.Equal(t, tt.wantCut, cut)
			assert.LessOrEqual(t, len(got), tt.max)
			assert.True(t, utf8.ValidString(got))
			if !tt.wantCut {
				assert.Equal(t, tt.wantKeep, got)
				return
			}
			if tt.max < 100 {
				assert.Empty(t, got)
				return
			}
			kept, _, found := strings.Cut(got, "\n[stackorder: output truncated")
			require.True(t, found, "missing note in %q", got)
			assert.True(t, strings.HasPrefix(tt.text, kept))
			assert.Contains(t, got, fmt.Sprintf("%d of %d bytes shown", len(kept), len(tt.text)))
			assert.Contains(t, got, "the full text is in the job log")
			if strings.Contains(tt.text, "\n") {
				assert.True(t, strings.HasSuffix(kept, "0123456789"), "cut must fall on a line boundary: %q", kept)
			}
		})
	}
}

func TestTruncatePlanTextCap(t *testing.T) {
	text := strings.Repeat("  + resource \"terraform_data\" \"x\" {}\n", 20000)
	got, cut := Truncate(text, MaxPlanText)
	assert.True(t, cut)
	assert.LessOrEqual(t, len(got), MaxPlanText)
	assert.Greater(t, len(got), MaxPlanText-200)
}

func TestLiteralSpansCoalesceSelfOverlap(t *testing.T) {
	r := NewRedactor([]string{"aaaa", "abcd"})
	n := 1 << 16
	got := r.literalSpans(strings.Repeat("a", n) + "bcdabcd")
	assert.Equal(t, [][2]int{{0, n}, {n - 1, n + 3}, {n + 3, n + 7}}, got)
}
