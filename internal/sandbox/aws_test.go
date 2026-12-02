package sandbox

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"opencode-sandbox/internal/logging"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
)

func TestAWSRefreshPreservesProviderFailureWithoutPrintingCredentials(t *testing.T) {
	t.Parallel()
	failure := errors.New("host credential provider unavailable")
	client := sts.NewFromConfig(aws.Config{
		Region: "eu-west-1",
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "SENSITIVE_ACCESS", SecretAccessKey: "SENSITIVE_SECRET"}, failure
		}),
	})
	var captured bytes.Buffer
	s := &Sandbox{Name: "test", logger: logging.Console(&captured, slog.LevelInfo, time.Now())}

	_, err := s.refreshAWS(t.Context(), &AWSOptions{
		Region: "eu-west-1", IssueCredentials: AssumeAWSRole(client, "arn:aws:iam::123456789012:role/Developer"),
	})

	require.ErrorIs(t, err, failure)
	require.ErrorContains(t, err, "assume AWS role failed")
	require.ErrorContains(t, err, failure.Error())
	require.NotContains(t, captured.String(), failure.Error(), "caller handles the returned error")
	for _, value := range []string{"SENSITIVE_ACCESS", "SENSITIVE_SECRET"} {
		require.NotContains(t, err.Error()+captured.String(), value)
	}
}

func TestAWSRoleValidationRetainsParseFailure(t *testing.T) {
	t.Parallel()
	err := ValidateAWSRole("not-an-arn")
	require.ErrorContains(t, err, "--aws-role must be an IAM role ARN")
	require.Error(t, errors.Unwrap(err))
}
