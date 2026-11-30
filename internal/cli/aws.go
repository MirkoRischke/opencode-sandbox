package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/aws/smithy-go"

	launcherconfig "opencode-sandbox/internal/config"
	"opencode-sandbox/internal/sandbox"
)

func resolveAWSSettings(settings launcherconfig.AWSSettings, role, profile, policy *string) (launcherconfig.AWSSettings, error) {
	if profile != nil {
		settings.Profile = *profile
	}
	if policy != nil {
		if role != nil {
			return settings, fmt.Errorf("--aws-policy and --aws-role cannot be used together")
		}
		settings.Role = ""
		return settings, nil
	}
	if role != nil {
		settings.Role = *role
	}
	if settings.Role == "" {
		if settings.Profile != "" {
			return settings, fmt.Errorf("aws.profile (--aws-profile) requires aws.role, --aws-role, or --aws-policy")
		}
		return settings, nil
	}
	if err := sandbox.ValidateAWSRole(settings.Role); err != nil {
		return settings, fmt.Errorf("aws.role: %w", err)
	}
	return settings, nil
}

func readAWSPolicy(path string) (string, error) {
	document, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("read --aws-policy file: %w", err)
	}
	var policy bytes.Buffer
	if err := json.Compact(&policy, document); err != nil {
		return "", fmt.Errorf("parse --aws-policy JSON: %w", err)
	}
	if policy.Bytes()[0] != '{' {
		return "", fmt.Errorf("--aws-policy must contain a JSON object")
	}
	if utf8.RuneCount(policy.Bytes()) > 2048 {
		return "", fmt.Errorf("--aws-policy exceeds the STS limit of 2,048 characters after removing whitespace")
	}
	return policy.String(), nil
}

// Host credential discovery belongs to the CLI; the VM lifecycle only receives an issuer.
func loadHostAWS(ctx context.Context, settings launcherconfig.AWSSettings, policy string, logger *slog.Logger, options ...func(*awsconfig.LoadOptions) error) (*sandbox.AWSOptions, error) {
	if settings.Role == "" && policy == "" {
		return nil, nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	loadOptions := []func(*awsconfig.LoadOptions) error{awsconfig.WithDefaultRegion("eu-west-1")}
	if settings.Profile != "" {
		loadOptions = append(loadOptions, awsconfig.WithSharedConfigProfile(settings.Profile))
	}
	cfg, err := awsconfig.LoadDefaultConfig(loadCtx, append(loadOptions, options...)...)
	if err != nil {
		return nil, fmt.Errorf("load host AWS profile: %w", err)
	}
	// Preserve the SDK's provider/cache behavior, recording only metadata.
	provider := cfg.Credentials
	cfg.Credentials = aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		credentials, err := provider.Retrieve(ctx)
		if err == nil {
			logger.Info("Host AWS credentials retrieved", "source", credentials.Source, "can_expire", credentials.CanExpire, "expires_at", credentials.Expires)
		}
		return credentials, err
	})
	client := sts.NewFromConfig(cfg)
	awsOptions := &sandbox.AWSOptions{Region: cfg.Region}
	if policy != "" {
		awsOptions.IssueCredentials = scopeAWSCredentials(client, cfg.Credentials, policy)
	} else {
		awsOptions.IssueCredentials = sandbox.AssumeAWSRole(client, settings.Role)
	}
	logger.Info("Host AWS configuration loaded", "profile", settings.Profile, "region", cfg.Region)
	return awsOptions, nil
}

func scopeAWSCredentials(client *sts.Client, provider aws.CredentialsProvider, policy string) func(context.Context, string) (*types.Credentials, error) {
	return func(ctx context.Context, sandboxName string) (*types.Credentials, error) {
		source, err := provider.Retrieve(ctx)
		if err != nil {
			return nil, fmt.Errorf("retrieve host AWS session: %w", err)
		}
		if source.SessionToken == "" {
			return nil, fmt.Errorf("--aws-policy requires temporary host AWS credentials; sign in to a role-backed profile")
		}
		input := &sts.GetScopedCredentialsInput{
			Policy:                   aws.String(policy),
			DurationSeconds:          aws.Int32(900),
			ScopedSessionDescription: aws.String("opencode-sandbox:" + sandboxName),
		}
		// Pin both requests to the same source session so the retry can only
		// inherit a lifetime shorter than the original 15-minute request.
		sameSession := func(options *sts.Options) {
			options.Credentials = aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
				return source, nil
			})
		}
		result, err := client.GetScopedCredentials(ctx, input, sameSession)
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "InsufficientSessionLifetime" {
			input.DurationSeconds = nil
			result, err = client.GetScopedCredentials(ctx, input, sameSession)
		}
		if err != nil {
			return nil, fmt.Errorf("scope AWS credentials with --aws-policy; check host authentication and sts:GetScopedCredentials permission: %w", err)
		}
		if aws.ToInt32(result.ScopedPoliciesCount) < 1 {
			return nil, fmt.Errorf("AWS did not report applying a scope-down policy")
		}
		return result.Credentials, nil
	}
}
