//go:build live

package sandbox_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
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

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/require"
)

func TestAWSScopedCredentialsWithEmulator(t *testing.T) {
	t.Parallel()
	const endpoint = "https://127.0.0.1:9297"
	const region = "us-east-1"
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	emulatorDir := filepath.Join(home, ".aws", "emulator", "9297")
	caPath := filepath.Join(emulatorDir, "ca.pem")
	ca, err := os.ReadFile(caPath)
	require.NoError(t, err, "start the emulator with mise run aws-emulator:start")
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)

	// Use only the emulator's on-disk keys, even when the caller has logged in
	// to real AWS. The emulator's bootstrap credentials are not temporary.
	profiles, err := awsconfig.LoadSharedConfigProfile(t.Context(), "default", func(options *awsconfig.LoadSharedConfigOptions) {
		options.ConfigFiles = []string{filepath.Join(emulatorDir, "config")}
		options.CredentialsFiles = []string{filepath.Join(emulatorDir, "emulator_credentials")}
	})
	require.NoError(t, err, "load local emulator credentials")
	require.True(t, profiles.Credentials.HasKeys(), "emulator credentials are missing")
	client := sts.New(sts.Options{
		Region: region, BaseEndpoint: aws.String(endpoint), HTTPClient: &http.Client{Transport: transport},
		Credentials: aws.CredentialsProviderFunc(func(_ context.Context) (aws.Credentials, error) {
			return profiles.Credentials, nil
		}),
	})
	source, err := client.GetSessionToken(t.Context(), &sts.GetSessionTokenInput{DurationSeconds: aws.Int32(1800)})
	require.NoError(t, err, "start the emulator with mise run aws-emulator:start")
	require.NotNil(t, source.Credentials)
	sourceID := aws.ToString(source.Credentials.AccessKeyId)
	require.NotEmpty(t, sourceID)

	// Observe the issuer's response without exposing its secret or session token.
	target, err := url.Parse(endpoint)
	require.NoError(t, err)
	type issuance struct {
		KeyID    string `xml:"GetScopedCredentialsResult>Credentials>AccessKeyId"`
		Policies int    `xml:"GetScopedCredentialsResult>ScopedPoliciesCount"`
	}
	issued := make(chan issuance, 1)
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.Transport = transport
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

	dir := t.TempDir()
	configDir := filepath.Join(dir, "opencode-sandbox")
	require.NoError(t, os.Mkdir(configDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "config.toml"), []byte(`
[network.vm_to_host]
ports = [9297]
`), 0600))
	policy := filepath.Join(dir, "task-policy.json")
	require.NoError(t, os.WriteFile(policy, []byte(`{
  "Version": "2012-10-17",
  "Statement": [{"Effect": "Allow", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::aws-sandbox-emulator-test/*"}]
}`), 0600))
	worktree := newLauncherProbeWorktree(t)
	require.NoError(t, runLauncherProbe(t, worktree, map[string]string{
		"XDG_CONFIG_HOME": dir, "XDG_STATE_HOME": dir,
		"AWS_CONFIG_FILE": filepath.Join(dir, "empty-config"), "AWS_SHARED_CREDENTIALS_FILE": filepath.Join(dir, "empty-credentials"),
		"AWS_REGION": region, "AWS_EC2_METADATA_DISABLED": "true", "AWS_ENDPOINT_URL_STS": observer.URL,
		"AWS_ACCESS_KEY_ID": sourceID, "AWS_SECRET_ACCESS_KEY": aws.ToString(source.Credentials.SecretAccessKey),
		"AWS_SESSION_TOKEN": aws.ToString(source.Credentials.SessionToken),
	}, `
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
