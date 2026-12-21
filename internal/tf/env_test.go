package tf

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsEnvEntry(t *testing.T) {
	tests := []struct {
		kv       string
		foldCase bool
		want     bool
	}{
		{"STACKORDER_GITHUB_TOKEN=ghs_x", false, true},
		{"STACKORDER_GITHUB_TOKEN=", false, true},
		{"Stackorder_Github_Token=ghs_x", false, false},
		{"Stackorder_Github_Token=ghs_x", true, true},
		{"stackorder_github_token=ghs_x", true, true},
		{"STACKORDER_GITHUB_TOKEN_X=ghs_x", true, false},
		{"STACKORDER_GITHUB_TOKEN", true, false},
		{"=C:=C:\\stacks", true, false},
		{"GITHUB_TOKEN=STACKORDER_GITHUB_TOKEN=x", true, false},
	}
	for _, tt := range tests {
		t.Run(tt.kv, func(t *testing.T) {
			assert.Equal(t, tt.want, isEnvEntry(tt.kv, EnvGitHubToken, tt.foldCase))
		})
	}
}
