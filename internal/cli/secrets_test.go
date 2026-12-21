package cli

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/stackorder/stackorder/api/v1"
	"github.com/stackorder/stackorder/internal/tf"
)

func TestEnvSecrets(t *testing.T) {
	clearEnv(t)
	for k, v := range map[string]string{
		"TF_VAR_db_password":        "correct-horse",
		"TF_VAR_enable_secret":      "false",
		"TF_VAR_token_ttl":          "3600",
		"AWS_SECRET_ACCESS_KEY":     "wJalrXUtnFEMI/K7MDENG",
		"AWS_SESSION_TOKEN":         "FwoGZXIvYXdzE",
		"STACKORDER_API_KEY":        "sk_live_abc",
		"ARM_CLIENT_SECRET":         "arm-secret-1",
		"GITHUB_APP_PRIVATE_KEY":    "-----BEGIN RSA PRIVATE KEY-----",
		"GITHUB_APP_PEM_FILE":       "MIIEowIBAAKCAQEA",
		"PEMBERTON_MODE":            "pemberton-mode",
		"GOOGLE_CREDENTIALS":        "{\"type\":\"service_account\"}",
		"SHORT_TOKEN":               "abc",
		"TOKENIZER_MODE":            "strict-mode",
		"SECRETARY":                 "alice-smith",
		"DUPLICATE_SECRET":          "correct-horse",
		"TF_TOKEN_app_terraform_io": "tfc-token-1",
	} {
		t.Setenv(k, v)
	}
	got := envSecrets()
	assert.Subset(t, got, []string{
		"-----BEGIN RSA PRIVATE KEY-----",
		"FwoGZXIvYXdzE",
		"MIIEowIBAAKCAQEA",
		"arm-secret-1",
		"correct-horse",
		"sk_live_abc",
		"tfc-token-1",
		"wJalrXUtnFEMI/K7MDENG",
		"{\"type\":\"service_account\"}",
	})
	for _, v := range []string{"false", "3600", "abc", "strict-mode", "alice-smith", "pemberton-mode"} {
		assert.NotContains(t, got, v)
	}
	assert.True(t, slices.IsSorted(got))
	assert.Len(t, slices.Compact(slices.Clone(got)), len(got))
}

func TestConfiguredSecrets(t *testing.T) {
	tests := []struct {
		name string
		env  map[v1.RunMode]map[string]string
		want []string
	}{
		{name: "none"},
		{
			name: "secret names across modes, sorted and unique",
			env: map[v1.RunMode]map[string]string{
				v1.ModePlan:  {"TF_VAR_db_password": "plan-pass-1", "TF_VAR_region": "eu-west-1", "API_TOKEN": "tok-shared"},
				v1.ModeApply: {"TF_VAR_db_password": "apply-pass-1", "API_TOKEN": "tok-shared"},
				v1.ModeDrift: {"TF_VAR_db_password": "plan-pass-1", "GITHUB_APP_PEM_FILE": "pem-body-1"},
			},
			want: []string{"apply-pass-1", "pem-body-1", "plan-pass-1", "tok-shared"},
		},
		{
			name: "plain values are not secrets",
			env: map[v1.RunMode]map[string]string{
				v1.ModePlan: {"TF_VAR_enable_secret": "true", "TF_VAR_token_ttl": "3600", "SHORT_TOKEN": "abc", "SECRETARY": "alice-smith"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, configuredSecrets(tt.env))
		})
	}
}

func TestMaskWriter(t *testing.T) {
	tests := []struct {
		name   string
		known  []string
		writes []string
		want   string
	}{
		{
			name:   "masks before the line and redacts it",
			writes: []string{"  + password = \"hunter2hu", "nter2\"\n", "next\n"},
			want:   "::add-mask::hunter2hunter2\n  + password = \"***\"\nnext\n",
		},
		{
			name:   "announces each secret once",
			writes: []string{"token = \"abcd1234\"\ntoken = \"abcd1234\"\n"},
			want:   "::add-mask::abcd1234\ntoken = \"***\"\ntoken = \"***\"\n",
		},
		{
			name:   "overlapping secrets leave nothing visible",
			known:  []string{"abcd1234", "1234wxyz5678"},
			writes: []string{"x abcd1234wxyz5678 y\n"},
			want:   "::add-mask::abcd1234wxyz5678\nx *** y\n",
		},
		{
			name:   "known secrets are not announced again",
			known:  []string{"correct-horse"},
			writes: []string{"a correct-horse b\n"},
			want:   "a *** b\n",
		},
		{
			name: "private key blocks across lines",
			writes: []string{
				"key = <<EOT\n",
				"-----BEGIN RSA PRIVATE KEY-----\n",
				"  MIIEowIBAAKCAQEA\n",
				"\n",
				"  q83jfSD==\n",
				"-----END RSA PRIVATE KEY-----\n",
				"EOT\n",
			},
			want: "key = <<EOT\n" +
				"-----BEGIN RSA PRIVATE KEY-----***\n" +
				"::add-mask::MIIEowIBAAKCAQEA\n  ***\n" +
				"\n" +
				"::add-mask::q83jfSD==\n  ***\n" +
				"-----END RSA PRIVATE KEY-----\n" +
				"EOT\n",
		},
		{
			name:   "key body on the end line",
			writes: []string{"-----BEGIN PRIVATE KEY-----\n", "abcdEFGH-----END PRIVATE KEY----- tail\n"},
			want:   "-----BEGIN PRIVATE KEY-----***\n::add-mask::abcdEFGH\n***-----END PRIVATE KEY----- tail\n",
		},
		{
			name:   "single line key",
			writes: []string{"pem = \"-----BEGIN EC PRIVATE KEY-----\\nMHcCAQEE\\n-----END EC PRIVATE KEY-----\"\n", "after\n"},
			want:   "::add-mask::\\nMHcCAQEE\\n\npem = \"-----BEGIN EC PRIVATE KEY-----***-----END EC PRIVATE KEY-----\"\nafter\n",
		},
		{
			name: "var file snippet",
			writes: []string{
				"Error: Invalid value for input variable\n\n",
				"  on secrets.auto.tfvars.json line 1:\n",
				"   1: {\"api_key\":\"k-9f8e7d6c5b4a\",\"subnets\":\"subnet-1\"}\n",
				"\nThe given value is not suitable.\n",
				"   1: {\"api_key\":\"k-9f8e7d6c5b4a\"}\n",
			},
			want: "Error: Invalid value for input variable\n\n" +
				"  on secrets.auto.tfvars.json line 1:\n" +
				"::add-mask::{\"api_key\":\"k-9f8e7d6c5b4a\",\"subnets\":\"subnet-1\"}\n" +
				"   1: ***\n" +
				"\nThe given value is not suitable.\n" +
				"   1: {\"api_key\":\"k-9f8e7d6c5b4a\"}\n",
		},
		{
			name: "multi line hcl snippet",
			writes: []string{
				"  on prod.tfvars line 2, in api_key:\n",
				"   2: api_key = \"k-9f8e7d6c5b4a\n   3: db_token = \"tok-123456\"\n",
				"   4: \n",
				"No closing marker was found for the string.\n",
			},
			want: "  on prod.tfvars line 2, in api_key:\n" +
				"::add-mask::api_key = \"k-9f8e7d6c5b4a\n   2: ***\n" +
				"::add-mask::tok-123456\n::add-mask::db_token = \"tok-123456\"\n   3: ***\n" +
				"   4: \n" +
				"No closing marker was found for the string.\n",
		},
		{
			name: "bordered var file snippet",
			writes: []string{
				"│   on secrets.tfvars line 1:\n",
				"│    1: webhook_url = \"https://hooks.acme.example/T0/B0/abcdef\"\n",
				"│ \n",
			},
			want: "│   on secrets.tfvars line 1:\n" +
				"::add-mask::webhook_url = \"https://hooks.acme.example/T0/B0/abcdef\"\n" +
				"│    1: ***\n" +
				"│ \n",
		},
		{
			name: "var file name holding the mask",
			writes: []string{
				"  on prod***.tfvars line 1:\n",
				"   1: dsn = \"private-value\" +\n",
			},
			want: "  on prod***.tfvars line 1:\n" +
				"::add-mask::dsn = \"private-value\" +\n" +
				"   1: ***\n",
		},
		{
			name: "configuration snippet kept",
			writes: []string{
				"  on main.tf line 9, in variable \"subnets\":\n",
				"   9: variable \"subnets\" {\n",
			},
			want: "  on main.tf line 9, in variable \"subnets\":\n" +
				"   9: variable \"subnets\" {\n",
		},
		{
			name:   "url password",
			writes: []string{"Error: git::https://acme-ci:s3cr3t-Pass@git.acme.example/m.git\n"},
			want:   "::add-mask::s3cr3t-Pass\nError: git::https://acme-ci:***@git.acme.example/m.git\n",
		},
		{
			name:   "assigned value ending in a multibyte character",
			writes: []string{"password = \"geheimé\"\n"},
			want:   "::add-mask::geheimé\npassword = \"***\"\n",
		},
		{
			name:   "url password of multibyte characters",
			writes: []string{"Error: postgres://app:pässwö€@db/app\n"},
			want:   "::add-mask::pässwö€\nError: postgres://app:***@db/app\n",
		},
		{
			name:   "url password holding a token",
			writes: []string{"postgres://app:pre@ghp_R4nd0mT0k3nV4lu3F0rT3st1ng0nlyAbCd@ghp_R4nd0mT0k3nV4lu3F0rT3st1ng0nlyAbCd\n"},
			want:   "::add-mask::ghp_R4nd0mT0k3nV4lu3F0rT3st1ng0nlyAbCd\n::add-mask::pre@ghp_R4nd0mT0k3nV4lu3F0rT3st1ng0nlyAbCd\npostgres://app:***@***\n",
		},
		{
			name:   "partial last line is flushed",
			writes: []string{"done, secret = \"abcdefgh\""},
			want:   "::add-mask::abcdefgh\ndone, secret = \"***\"",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			m := newMaskWriter(&b, tf.NewRedactor(tt.known), tt.known)
			for _, w := range tt.writes {
				n, err := m.Write([]byte(w))
				require.NoError(t, err)
				assert.Equal(t, len(w), n)
			}
			require.NoError(t, m.Flush())
			require.NoError(t, m.Flush())
			assert.Equal(t, tt.want, b.String())
		})
	}
}

func TestMaskWriterErrors(t *testing.T) {
	m := newMaskWriter(&failingWriter{}, tf.NewRedactor(nil), nil)
	_, err := m.Write([]byte("line\n"))
	require.ErrorContains(t, err, "disk full")

	m = newMaskWriter(&failingWriter{}, tf.NewRedactor(nil), nil)
	_, err = m.Write([]byte("token = \"abcd1234\"\n"))
	require.ErrorContains(t, err, "disk full")

	m = newMaskWriter(&failingWriter{}, tf.NewRedactor(nil), nil)
	_, err = m.Write([]byte("partial"))
	require.NoError(t, err)
	require.ErrorContains(t, m.Flush(), "disk full")
}
