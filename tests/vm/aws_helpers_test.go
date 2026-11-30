package sandbox_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"opencode-sandbox/internal/sandbox"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type awsRequest struct {
	Role, Session, Duration, Authorization string
	Policy, Description                    string
}

type awsHost struct {
	options  *sandbox.AWSOptions
	role     string
	profile  string
	env      map[string]string
	requests <-chan awsRequest
}

// A real host AWS SDK talks only to this local fake STS. Never load developer
// profiles, SSO caches, or real credentials in these tests.
func fakeAWSHost(t *testing.T, region string, response func(int) (time.Time, bool)) *awsHost {
	t.Helper()
	return fakeSTSHost(t, region, "AssumeRole", response)
}

func fakeSTSHost(t *testing.T, region, action string, response func(int) (time.Time, bool)) *awsHost {
	t.Helper()
	dir := t.TempDir()
	credentials := filepath.Join(dir, "credentials")
	config := filepath.Join(dir, "config")
	require.NoError(t, os.WriteFile(credentials, []byte("[sandbox-test]\naws_access_key_id = FAKE_HOST_SOURCE_KEY\naws_secret_access_key = FAKE_HOST_SOURCE_SECRET\naws_session_token = FAKE_HOST_SOURCE_TOKEN\n"), 0600))
	contents := "[profile sandbox-test]\n"
	if region != "" {
		contents += "region = " + region + "\n"
	}
	require.NoError(t, os.WriteFile(config, []byte(contents), 0600))
	env := map[string]string{
		"AWS_REGION": "", "AWS_DEFAULT_REGION": "", "AWS_ACCESS_KEY_ID": "",
		"AWS_SECRET_ACCESS_KEY": "", "AWS_SESSION_TOKEN": "", "AWS_PROFILE": "",
		"AWS_CONFIG_FILE": config, "AWS_SHARED_CREDENTIALS_FILE": credentials,
		"AWS_EC2_METADATA_DISABLED": "true",
		"XDG_CONFIG_HOME":           dir, "XDG_STATE_HOME": dir,
	}
	requests := make(chan awsRequest, 32)
	var count atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ParseForm() != nil || r.Form.Get("Action") != action {
			http.Error(w, "invalid STS request", http.StatusBadRequest)
			return
		}
		requests <- awsRequest{
			Role: r.Form.Get("RoleArn"), Session: r.Form.Get("RoleSessionName"), Duration: r.Form.Get("DurationSeconds"),
			Authorization: r.Header.Get("Authorization"), Policy: r.Form.Get("Policy"), Description: r.Form.Get("ScopedSessionDescription"),
		}
		n := int(count.Add(1))
		expires, success := response(n)
		w.Header().Set("Content-Type", "text/xml")
		if !success {
			w.WriteHeader(http.StatusForbidden)
			_, err := fmt.Fprint(w, `<ErrorResponse><Error><Code>AccessDenied</Code><Message>role trust policy denied this request</Message></Error></ErrorResponse>`)
			assert.NoError(t, err)
			return
		}
		keyPrefix, policyCount := "FAKE_ROLE", ""
		if action == "GetScopedCredentials" {
			keyPrefix, policyCount = "FAKE_SCOPED", "<ScopedPoliciesCount>1</ScopedPoliciesCount>"
		}
		_, err := fmt.Fprintf(w, `<%[1]sResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><%[1]sResult><Credentials><AccessKeyId>%[2]s_KEY_%[3]d</AccessKeyId><SecretAccessKey>%[2]s_SECRET_%[3]d</SecretAccessKey><SessionToken>%[2]s_SESSION_%[3]d</SessionToken><Expiration>%[4]s</Expiration></Credentials>%[5]s</%[1]sResult></%[1]sResponse>`, action, keyPrefix, n, expires.UTC().Format(time.RFC3339), policyCount)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	env["AWS_ENDPOINT_URL_STS"] = server.URL
	if region == "" {
		region = "eu-west-1"
	}
	client := sts.New(sts.Options{
		Region:       region,
		BaseEndpoint: aws.String(server.URL),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "FAKE_HOST_SOURCE_KEY", SecretAccessKey: "FAKE_HOST_SOURCE_SECRET"}, nil
		}),
	})
	role := "arn:aws:iam::123456789012:role/SandboxReadOnly"
	return &awsHost{
		options: &sandbox.AWSOptions{Region: region, IssueCredentials: sandbox.AssumeAWSRole(client, role)},
		role:    role,
		profile: "sandbox-test",
		env:     env, requests: requests,
	}
}

// Environment overrides belong exclusively to the launcher subprocess, never
// the test process. A controlling terminal is required by the SDK attachment.
func (host *awsHost) run(t *testing.T, worktree string, probe string) error {
	t.Helper()
	var args []string
	if host.options != nil {
		args = append(args, "--aws-role", host.role)
		if host.profile != "" {
			args = append(args, "--aws-profile", host.profile)
		}
	}
	return runLauncherProbe(t, worktree, host.env, probe, args...)
}

func validAWSResponse(_ int) (time.Time, bool) {
	return time.Now().Add(time.Hour), true
}
