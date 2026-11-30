package cli

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestScopeAWSCredentialsInheritsShorterSourceSession(t *testing.T) {
	t.Parallel()
	const policy = `{"Statement":[{"Effect":"Allow","Action":"s3:GetObject","Resource":"arn:aws:s3:::task/*"}]}`
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.NoError(t, r.ParseForm())
		assert.Equal(t, "GetScopedCredentials", r.Form.Get("Action"))
		assert.JSONEq(t, policy, r.Form.Get("Policy"))
		assert.Contains(t, r.Header.Get("Authorization"), "Credential=source-key/")
		assert.Equal(t, "source-token", r.Header.Get("X-Amz-Security-Token"))
		w.Header().Set("Content-Type", "text/xml")
		if requests.Add(1) == 1 {
			assert.Equal(t, "900", r.Form.Get("DurationSeconds"))
			w.WriteHeader(http.StatusBadRequest)
			_, err := fmt.Fprint(w, `<ErrorResponse><Error><Code>InsufficientSessionLifetime</Code></Error></ErrorResponse>`)
			assert.NoError(t, err)
			return
		}
		assert.False(t, r.Form.Has("DurationSeconds"))
		_, err := fmt.Fprint(w, `<GetScopedCredentialsResponse><GetScopedCredentialsResult><Credentials><AccessKeyId>scoped-key</AccessKeyId></Credentials><ScopedPoliciesCount>1</ScopedPoliciesCount></GetScopedCredentialsResult></GetScopedCredentialsResponse>`)
		assert.NoError(t, err)
	}))
	t.Cleanup(server.Close)
	var retrieves int
	provider := aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
		retrieves++
		return aws.Credentials{AccessKeyID: "source-key", SecretAccessKey: "source-secret", SessionToken: "source-token"}, nil
	})
	client := sts.New(sts.Options{Region: "us-east-1", BaseEndpoint: aws.String(server.URL)})
	credentials, err := scopeAWSCredentials(client, provider, policy)(t.Context(), "test-vm")
	require.NoError(t, err)
	require.Equal(t, "scoped-key", aws.ToString(credentials.AccessKeyId))
	require.Equal(t, int32(2), requests.Load())
	require.Equal(t, 1, retrieves)
}
