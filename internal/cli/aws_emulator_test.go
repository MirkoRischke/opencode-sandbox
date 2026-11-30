//go:build aws_emulator

package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"opencode-sandbox/tests/fixtures/awsemulator"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go/middleware"
	"github.com/stretchr/testify/require"
)

func TestScopeAWSCredentialsInheritsShorterSourceSessionAndRetainsLaunchPolicy(t *testing.T) {
	t.Parallel()
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::task/*"}]}`
	path := filepath.Join(t.TempDir(), "policy.json")
	require.NoError(t, os.WriteFile(path, []byte(policy), 0600))
	launchPolicy, err := readAWSPolicy(path)
	require.NoError(t, err)

	emulator := awsemulator.Connect(t)
	source := emulator.Session(t, 900)
	require.NotNil(t, source.Expiration)
	retrievals := 0
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		retrievals++
		return aws.Credentials{
			AccessKeyID: aws.ToString(source.AccessKeyId), SecretAccessKey: aws.ToString(source.SecretAccessKey),
			SessionToken: aws.ToString(source.SessionToken),
		}, nil
	})
	type request struct {
		Policy, Description string
		Duration            *int32
	}
	var requests []request
	client := sts.NewFromConfig(emulator.Config(), func(options *sts.Options) {
		options.APIOptions = append(options.APIOptions, func(stack *middleware.Stack) error {
			return stack.Initialize.Add(middleware.InitializeMiddlewareFunc("ObserveScopedRequest",
				func(ctx context.Context, in middleware.InitializeInput, next middleware.InitializeHandler) (middleware.InitializeOutput, middleware.Metadata, error) {
					input, ok := in.Parameters.(*sts.GetScopedCredentialsInput)
					if !ok {
						return middleware.InitializeOutput{}, middleware.Metadata{}, fmt.Errorf("unexpected STS input %T", in.Parameters)
					}
					requests = append(requests, request{aws.ToString(input.Policy), aws.ToString(input.ScopedSessionDescription), input.DurationSeconds})
					return next.HandleInitialize(ctx, in)
				}), middleware.Before)
		})
	})
	issue := scopeAWSCredentials(client, provider, launchPolicy)

	checkIssuance := func() {
		credentials, err := issue(t.Context(), "test-vm")
		require.NoError(t, err)
		require.NotNil(t, credentials)
		require.NotNil(t, credentials.Expiration)
		require.False(t, credentials.Expiration.After(*source.Expiration))
	}
	checkIssuance()
	require.NoError(t, os.WriteFile(path, []byte(`{"Statement":[{"Effect":"Allow","Action":"*","Resource":"*"}]}`), 0600))
	checkIssuance()
	require.Equal(t, 2, retrievals, "retry must reuse the source credentials")
	require.Equal(t, []request{
		{policy, "opencode-sandbox:test-vm", aws.Int32(900)},
		{policy, "opencode-sandbox:test-vm", nil},
		{policy, "opencode-sandbox:test-vm", aws.Int32(900)},
		{policy, "opencode-sandbox:test-vm", nil},
	}, requests)
}
