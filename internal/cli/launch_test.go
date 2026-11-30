package cli

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/stretchr/testify/require"

	"opencode-sandbox/internal/config"
)

func TestResolveAWSSettings(t *testing.T) {
	t.Parallel()
	const role = "arn:aws:iam::123456789012:role/Developer"
	const otherRole = "arn:aws:iam::123456789012:role/Other"
	for _, tt := range []struct {
		name     string
		settings config.AWSSettings
		role     *string
		profile  *string
		policy   *string
		want     config.AWSSettings
		wantErr  string
	}{
		{name: "disabled"},
		{name: "config only", settings: config.AWSSettings{Role: role, Profile: "configured"}, want: config.AWSSettings{Role: role, Profile: "configured"}},
		{name: "role only", settings: config.AWSSettings{Role: role}, want: config.AWSSettings{Role: role}},
		{name: "CLI role inherits profile", settings: config.AWSSettings{Role: role, Profile: "configured"}, role: stringPointer(otherRole), want: config.AWSSettings{Role: otherRole, Profile: "configured"}},
		{name: "CLI profile inherits role", settings: config.AWSSettings{Role: role, Profile: "configured"}, profile: stringPointer("override"), want: config.AWSSettings{Role: role, Profile: "override"}},
		{name: "CLI role completes profile config", settings: config.AWSSettings{Profile: "configured"}, role: stringPointer(role), want: config.AWSSettings{Role: role, Profile: "configured"}},
		{name: "clear profile", settings: config.AWSSettings{Role: role, Profile: "configured"}, profile: stringPointer(""), want: config.AWSSettings{Role: role}},
		{name: "disable configured AWS", settings: config.AWSSettings{Role: role, Profile: "configured"}, role: stringPointer(""), profile: stringPointer("")},
		{name: "profile without role", settings: config.AWSSettings{Profile: "configured"}, wantErr: "requires aws.role"},
		{name: "CLI profile without role", profile: stringPointer("override"), wantErr: "requires aws.role"},
		{name: "clear role leaves profile", settings: config.AWSSettings{Role: role, Profile: "configured"}, role: stringPointer(""), wantErr: "requires aws.role"},
		{name: "invalid config role", settings: config.AWSSettings{Role: "not-an-arn"}, wantErr: "aws.role"},
		{name: "invalid CLI role", role: stringPointer("not-an-arn"), wantErr: "aws.role"},
		{name: "CLI repairs config role", settings: config.AWSSettings{Role: "not-an-arn"}, role: stringPointer(role), want: config.AWSSettings{Role: role}},
		{name: "policy replaces configured role", settings: config.AWSSettings{Role: role, Profile: "configured"}, policy: stringPointer("policy.json"), want: config.AWSSettings{Profile: "configured"}},
		{name: "policy with explicit profile", policy: stringPointer("policy.json"), profile: stringPointer("developer"), want: config.AWSSettings{Profile: "developer"}},
		{name: "policy conflicts with explicit role", policy: stringPointer("policy.json"), role: stringPointer(role), wantErr: "--aws-policy and --aws-role cannot be used together"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := resolveAWSSettings(tt.settings, tt.role, tt.profile, tt.policy)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

func stringPointer(value string) *string { return &value }

func TestLoadHostAWSPreservesConfigurationFailure(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(path, []byte("[default]\nregion = eu-west-1\n"), 0600))
	_, err := loadHostAWS(t.Context(), config.AWSSettings{
		Role: "arn:aws:iam::123456789012:role/Developer", Profile: "broken",
	}, "", slog.New(slog.NewTextHandler(io.Discard, nil)),
		awsconfig.WithSharedConfigFiles([]string{path}), awsconfig.WithSharedCredentialsFiles([]string{}))

	require.ErrorContains(t, err, "load host AWS profile")
	var cause awsconfig.SharedConfigProfileNotExistError
	require.ErrorAs(t, err, &cause)
	require.ErrorContains(t, err, "broken")
}
