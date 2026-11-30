//go:build aws_emulator

// Package awsemulator connects tests exclusively to the local AWS emulator.
package awsemulator

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/aws-sdk-go-v2/service/sts/types"
	"github.com/stretchr/testify/require"
)

const (
	Endpoint = "https://127.0.0.1:9297"
	Region   = "us-east-1"
)

type Emulator struct {
	CAPath      string
	HTTP        *http.Client
	Credentials aws.Credentials
}

func Connect(t *testing.T) Emulator {
	t.Helper()
	home, err := os.UserHomeDir()
	require.NoError(t, err)
	dir := filepath.Join(home, ".aws", "emulator", "9297")
	caPath := filepath.Join(dir, "ca.pem")
	ca, err := os.ReadFile(caPath)
	require.NoError(t, err, "start the emulator with mise run aws-emulator:start")
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(ca))
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}}
	t.Cleanup(transport.CloseIdleConnections)

	profile, err := awsconfig.LoadSharedConfigProfile(t.Context(), "default", func(options *awsconfig.LoadSharedConfigOptions) {
		options.ConfigFiles = []string{filepath.Join(dir, "config")}
		options.CredentialsFiles = []string{filepath.Join(dir, "emulator_credentials")}
	})
	require.NoError(t, err, "load local emulator credentials")
	require.True(t, profile.Credentials.HasKeys(), "emulator credentials are missing")
	return Emulator{CAPath: caPath, HTTP: &http.Client{Transport: transport}, Credentials: profile.Credentials}
}

func (e Emulator) Config() aws.Config {
	return aws.Config{
		Region: Region, BaseEndpoint: aws.String(Endpoint), HTTPClient: e.HTTP,
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return e.Credentials, nil
		}),
	}
}

func (e Emulator) Session(t *testing.T, duration int32) *types.Credentials {
	t.Helper()
	client := sts.NewFromConfig(e.Config())
	session, err := client.GetSessionToken(t.Context(), &sts.GetSessionTokenInput{DurationSeconds: aws.Int32(duration)})
	require.NoError(t, err)
	require.NotNil(t, session.Credentials)
	return session.Credentials
}
