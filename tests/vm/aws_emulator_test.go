//go:build aws_emulator

package sandbox_test

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"opencode-sandbox/tests/fixtures/awsemulator"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
)

func TestAWSScopedCredentialsWithEmulator(t *testing.T) {
	t.Parallel()
	emulator := awsemulator.Connect(t)
	source := emulator.Session(t, 1800)
	sourceID := aws.ToString(source.AccessKeyId)
	require.NotEmpty(t, sourceID)

	// Observe the issuer's response without exposing its secret or session token.
	target, err := url.Parse(awsemulator.Endpoint)
	require.NoError(t, err)
	type issuance struct {
		KeyID    string `xml:"GetScopedCredentialsResult>Credentials>AccessKeyId"`
		Policies int    `xml:"GetScopedCredentialsResult>ScopedPoliciesCount"`
	}
	issued := make(chan issuance, 1)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = emulator.HTTP.Transport
	proxy.ModifyResponse = func(response *http.Response) error {
		if response.StatusCode != http.StatusOK {
			return nil
		}
		body, err := io.ReadAll(response.Body)
		if err != nil {
			return err
		}
		if err := response.Body.Close(); err != nil {
			return err
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
		var metadata issuance
		if err := xml.Unmarshal(body, &metadata); err != nil {
			return fmt.Errorf("decode emulator STS response: %w", err)
		}
		select {
		case issued <- metadata:
		default:
		}
		return nil
	}
	observer := httptest.NewServer(proxy)
	t.Cleanup(observer.Close)

	env := emulatorLauncherEnv(t, emulator)
	env["AWS_ENDPOINT_URL_STS"] = observer.URL
	env["AWS_REGION"] = awsemulator.Region
	env["AWS_ACCESS_KEY_ID"] = sourceID
	env["AWS_SECRET_ACCESS_KEY"] = aws.ToString(source.SecretAccessKey)
	env["AWS_SESSION_TOKEN"] = aws.ToString(source.SessionToken)
	policy := filepath.Join(env["XDG_CONFIG_HOME"], "task-policy.json")
	require.NoError(t, os.WriteFile(policy, []byte(`{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::aws-sandbox-emulator-test/*"}]
}`), 0600))
	worktree := newLauncherProbeWorktree(t)
	require.NoError(t, runLauncherProbe(t, worktree, env, `
env -i HOME=/root PATH="$PATH" aws configure get aws_access_key_id > guest-access-key-id
env -i HOME=/root PATH="$PATH" AWS_EC2_METADATA_DISABLED=true aws sts get-caller-identity \
  --endpoint-url https://host.microsandbox.internal:9297 --no-verify-ssl \
  --query Account --output text > guest-account
`, "--aws-policy", policy))

	select {
	case observed := <-issued:
		require.Equal(t, 1, observed.Policies)
		require.NotEmpty(t, observed.KeyID)
		require.NotEqual(t, sourceID, observed.KeyID)
		guestKey, err := os.ReadFile(filepath.Join(worktree, "guest-access-key-id"))
		require.NoError(t, err)
		require.Equal(t, observed.KeyID, strings.TrimSpace(string(guestKey)))
	default:
		t.Fatal("no scoped credentials observed")
	}
	account, err := os.ReadFile(filepath.Join(worktree, "guest-account"))
	require.NoError(t, err)
	require.Equal(t, "000000000000", strings.TrimSpace(string(account)))
}

func emulatorLauncherEnv(t *testing.T, emulator awsemulator.Emulator) map[string]string {
	t.Helper()
	dir := t.TempDir()
	configDir := filepath.Join(dir, "opencode-sandbox")
	require.NoError(t, os.Mkdir(configDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(`
[network.vm_to_host]
ports = [9297]
`), 0600))
	return map[string]string{
		"XDG_CONFIG_HOME": dir, "XDG_STATE_HOME": dir,
		"AWS_CONFIG_FILE": filepath.Join(dir, "aws-config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "aws-credentials"),
		"AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_STS": awsemulator.Endpoint, "AWS_CA_BUNDLE": emulator.CAPath,
	}
}
