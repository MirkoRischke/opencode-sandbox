//go:build aws_emulator

package sandbox_test

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"testing"
	"time"

	"opencode-sandbox/internal/sandbox"
	"opencode-sandbox/tests/fixtures/awsemulator"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
)

func TestAWSAssumedRoleCredentialsAndHostRegion(t *testing.T) {
	t.Parallel()
	emulator := awsemulator.Connect(t)
	roleName := "SandboxTest-" + rand.Text()
	client := iam.NewFromConfig(emulator.Config())
	role, err := client.CreateRole(t.Context(), &iam.CreateRoleInput{
		RoleName: aws.String(roleName),
		AssumeRolePolicyDocument: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow",
			"Principal":{"AWS":"arn:aws:iam::000000000000:root"},"Action":"sts:AssumeRole"}]}`),
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := client.DeleteRole(ctx, &iam.DeleteRoleInput{RoleName: aws.String(roleName)})
		require.NoError(t, err)
	})

	for _, tc := range []struct {
		name, profile, profileRegion, envRegion, defaultEnvRegion, wantRegion string
	}{
		{name: "default profile", profile: "default", wantRegion: "eu-west-1"},
		{name: "AWS_PROFILE", profile: "from-env", wantRegion: "eu-west-1"},
		{name: "explicit profile", profile: "sandbox-test", profileRegion: "us-east-2", wantRegion: "us-east-2"},
		{name: "AWS_REGION", profile: "sandbox-test", profileRegion: "us-east-2", envRegion: "eu-central-1", wantRegion: "eu-central-1"},
		{name: "AWS_DEFAULT_REGION", profile: "sandbox-test", profileRegion: "us-east-2", defaultEnvRegion: "ap-southeast-2", wantRegion: "ap-southeast-2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := emulatorLauncherEnv(t, emulator)
			env["AWS_REGION"] = tc.envRegion
			env["AWS_DEFAULT_REGION"] = tc.defaultEnvRegion
			source := emulator.Credentials
			require.NoError(t, os.WriteFile(env["AWS_SHARED_CREDENTIALS_FILE"], fmt.Appendf(nil,
				"[%s]\naws_access_key_id = %s\naws_secret_access_key = %s\n", tc.profile, source.AccessKeyID, source.SecretAccessKey), 0600))
			args := []string{"--aws-role", aws.ToString(role.Role.Arn)}
			switch tc.profile {
			case "default":
			case "from-env":
				env["AWS_PROFILE"] = tc.profile
			default:
				args = append(args, "--aws-profile", tc.profile)
				require.NoError(t, os.WriteFile(env["AWS_CONFIG_FILE"], fmt.Appendf(nil,
					"[profile %s]\nregion = %s\n", tc.profile, tc.profileRegion), 0600))
			}

			worktree := newLauncherProbeWorktree(t)
			vmName := launcherProbeVMName(t, worktree)
			wantARN := "arn:aws:sts::000000000000:assumed-role/" + roleName + "/" + vmName
			require.NoError(t, runLauncherProbe(t, worktree, env, fmt.Sprintf(`
test "$(stat -c '%%a' /root/.aws /root/.aws/credentials /root/.aws/config)" = $'700\n600\n600'
test "$(aws configure get region)" = '%s'
test "$(aws configure get aws_access_key_id)" != '%s'
test -z "${AWS_SHARED_CREDENTIALS_FILE+x}"
test ! -e '%s'
arn=$(env -i HOME=/root PATH="$PATH" AWS_EC2_METADATA_DISABLED=true aws sts get-caller-identity \
  --endpoint-url https://host.microsandbox.internal:9297 --no-verify-ssl --query Arn --output text)
test "$arn" = '%s'
`, tc.wantRegion, source.AccessKeyID, env["AWS_SHARED_CREDENTIALS_FILE"], wantARN), args...))
			require.NotContains(t, storedSandboxConfigByName(t, vmName), "aws_secret_access_key")
		})
	}
}

func TestAWSFailsClosedOnAssumeRoleFailure(t *testing.T) {
	t.Parallel()
	emulator := awsemulator.Connect(t)
	client := sts.NewFromConfig(emulator.Config())
	missingRole := "arn:aws:iam::000000000000:role/Missing-" + rand.Text()
	s := startSandboxWithSettings(t, testSettings(t))
	_, err := s.StartAWS(t.Context(), &sandbox.AWSOptions{
		Region: awsemulator.Region, IssueCredentials: sandbox.AssumeAWSRole(client, missingRole),
	})
	require.ErrorContains(t, err, "assume AWS role failed")
	require.ErrorContains(t, err, "AccessDenied")
	execInSandbox(t, s, "test", "!", "-e", "/root/.aws/credentials")
}
