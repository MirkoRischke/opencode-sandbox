package sandbox_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"opencode-sandbox/internal/sandbox"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/stretchr/testify/require"
)

func TestAWSIsNotConfiguredGlobally(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "opencode-sandbox"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "opencode-sandbox", "config.toml"), []byte("[aws]\nsource_profile = 'sandbox-test'\nrole_arn = 'arn:aws:iam::123456789012:role/SandboxReadOnly'\n"), 0600))
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, buildLauncher(t))
	command.Dir = newWorktree(t)
	command.Env = append(os.Environ(), "XDG_CONFIG_HOME="+dir, "XDG_STATE_HOME="+dir)
	output, err := command.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(output), "unknown launcher setting")
}

func TestAWSRefreshesCredentialsAndStopsRefreshingOnExit(t *testing.T) {
	t.Parallel()
	unexpectedRefresh := make(chan struct{}, 1)
	options := guestCredentialIssuer(func(call int) (*types.Credentials, error) {
		if call > 2 {
			select {
			case unexpectedRefresh <- struct{}{}:
			default:
			}
		}
		return guestCredentials(call, 5*time.Minute+2*time.Second), nil
	})
	s := startSandboxWithSettings(t, testSettings(t))
	stop, err := s.StartAWS(t.Context(), options)
	require.NoError(t, err)
	defer stop()
	require.Eventually(t, func() bool {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		var contents bytes.Buffer
		err := s.Exec(ctx, nil, &contents, nil, "cat", "/root/.aws/credentials")
		return err == nil && strings.Contains(contents.String(), "GUEST_KEY_2")
	}, 10*time.Second, 50*time.Millisecond)
	stop()
	select {
	case <-unexpectedRefresh:
		t.Fatal("refresh continued after stop")
	case <-time.After(2100 * time.Millisecond):
	}
}

func TestAWSReplacesCredentialsOnReuseAndClearsThemWhenDisabled(t *testing.T) {
	t.Parallel()
	options := guestCredentialIssuer(func(call int) (*types.Credentials, error) {
		return guestCredentials(call, time.Hour), nil
	})
	s := startSandboxWithSettings(t, testSettings(t))
	stop, err := s.StartAWS(t.Context(), options)
	require.NoError(t, err)
	stop()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	require.NoError(t, s.Stop(ctx))
	resumed, err := sandbox.Prepare(ctx, s.Worktree, nil, testSettings(t))
	require.NoError(t, err)
	defer func() { require.NoError(t, resumed.Close()) }()
	stop, err = resumed.StartAWS(ctx, options)
	require.NoError(t, err)
	stop()
	require.Contains(t, execInSandbox(t, resumed, "cat", "/root/.aws/credentials"), "GUEST_KEY_2")
	stop, err = resumed.StartAWS(ctx, nil)
	require.NoError(t, err)
	stop()
	execInSandbox(t, resumed, "test", "!", "-e", "/root/.aws/credentials")
	execInSandbox(t, resumed, "test", "!", "-e", "/root/.aws/config")
}

func TestAWSRejectsExpiredCredentials(t *testing.T) {
	t.Parallel()
	options := guestCredentialIssuer(func(call int) (*types.Credentials, error) {
		return guestCredentials(call, -time.Minute), nil
	})
	s := startSandboxWithSettings(t, testSettings(t))
	_, err := s.StartAWS(t.Context(), options)
	require.ErrorContains(t, err, "expired credentials")
	execInSandbox(t, s, "test", "!", "-e", "/root/.aws/credentials")
}

func TestAWSRefreshFailureKeepsPreviousGuestCredentials(t *testing.T) {
	t.Parallel()
	failed := make(chan struct{}, 1)
	options := guestCredentialIssuer(func(call int) (*types.Credentials, error) {
		if call == 1 {
			return guestCredentials(call, 5*time.Minute+2*time.Second), nil
		}
		failed <- struct{}{}
		return nil, errors.New("credential issuer unavailable")
	})
	s := startSandboxWithSettings(t, testSettings(t))
	stop, err := s.StartAWS(t.Context(), options)
	require.NoError(t, err)
	defer stop()
	before := execInSandbox(t, s, "cat", "/root/.aws/credentials")
	select {
	case <-failed:
	case <-time.After(10 * time.Second):
		t.Fatal("expected attempted refresh")
	}
	stop()
	require.Equal(t, before, execInSandbox(t, s, "cat", "/root/.aws/credentials"))
}

func TestAWSDoesNotOverwriteOrRemoveUnmanagedGuestFiles(t *testing.T) {
	t.Parallel()
	options := guestCredentialIssuer(func(call int) (*types.Credentials, error) {
		return guestCredentials(call, time.Hour), nil
	})
	s := startSandboxWithSettings(t, testSettings(t))
	execInSandbox(t, s, "bash", "-eu", "-c", "mkdir -p /root/.aws; printf 'user-owned' > /root/.aws/credentials")
	_, err := s.StartAWS(t.Context(), options)
	require.ErrorContains(t, err, "unmanaged")
	stop, err := s.StartAWS(t.Context(), nil)
	require.NoError(t, err)
	stop()
	require.Equal(t, "user-owned", execInSandbox(t, s, "cat", "/root/.aws/credentials"))
}

func guestCredentialIssuer(issue func(int) (*types.Credentials, error)) *sandbox.AWSOptions {
	calls := 0
	return &sandbox.AWSOptions{
		Region: "eu-west-1",
		IssueCredentials: func(context.Context, string) (*types.Credentials, error) {
			calls++
			return issue(calls)
		},
	}
}

func guestCredentials(call int, lifetime time.Duration) *types.Credentials {
	return &types.Credentials{
		AccessKeyId:     aws.String(fmt.Sprintf("GUEST_KEY_%d", call)),
		SecretAccessKey: aws.String(fmt.Sprintf("GUEST_SECRET_%d", call)),
		SessionToken:    aws.String(fmt.Sprintf("GUEST_TOKEN_%d", call)),
		Expiration:      aws.Time(time.Now().Add(lifetime)),
	}
}
