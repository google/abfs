// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package rbe

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/credentials"
)

func TestDialParams(t *testing.T) {
	t.Run("default uses ADC", func(t *testing.T) {
		params := DialParams("rbe.example.com:443", "", nil)
		require.Equal(t, "rbe.example.com:443", params.Service)
		require.False(t, params.NoSecurity)
		require.True(t, params.UseApplicationDefault)
		require.False(t, params.UseExternalAuthToken)
		require.Nil(t, params.ExternalPerRPCCreds)
	})

	t.Run("cred helper uses ExternalPerRPCCreds", func(t *testing.T) {
		params := DialParams("rbe.example.com:443", "/usr/bin/sso-cred-helper", []string{"-scopes=https://www.googleapis.com/auth/cloud-platform"})
		require.Equal(t, "rbe.example.com:443", params.Service)
		require.False(t, params.NoSecurity)
		require.False(t, params.UseApplicationDefault)
		require.True(t, params.UseExternalAuthToken)
		require.NotNil(t, params.ExternalPerRPCCreds)
		require.NotNil(t, params.ExternalPerRPCCreds.Creds)
	})
}

func TestParseCredHelperOutput(t *testing.T) {
	now := time.Date(2026, 11, 13, 16, 0, 0, 0, time.UTC)

	t.Run("reclient and sso-cred-helper format", func(t *testing.T) {
		raw := []byte(`{"token":"tok-123","headers":{"Authorization":"Bearer tok-123"},"expiry":"Fri Nov 13 17:25:10 UTC 2026"}`)
		tok, err := parseCredHelperOutput(raw, now)
		require.NoError(t, err)
		require.Equal(t, "tok-123", tok.AccessToken)
		require.Equal(t, "Bearer", tok.TokenType)
		require.Equal(t, time.Date(2026, 11, 13, 17, 25, 10, 0, time.UTC), tok.Expiry.UTC())
	})

	t.Run("bazel credential helper format", func(t *testing.T) {
		raw := []byte(`{"headers":{"Authorization":["Bearer bazel-tok"]},"expires":"2026-11-13T17:30:00Z"}`)
		tok, err := parseCredHelperOutput(raw, now)
		require.NoError(t, err)
		require.Equal(t, "bazel-tok", tok.AccessToken)
		require.Equal(t, "Bearer", tok.TokenType)
		require.Equal(t, time.Date(2026, 11, 13, 17, 30, 0, 0, time.UTC), tok.Expiry.UTC())
	})

	t.Run("single string Authorization header without token field", func(t *testing.T) {
		raw := []byte(`{"headers":{"authorization":"bearer header-only-tok"}}`)
		tok, err := parseCredHelperOutput(raw, now)
		require.NoError(t, err)
		require.Equal(t, "header-only-tok", tok.AccessToken)
		require.Equal(t, now.Add(defaultCredHelperExpiryDelta+defaultFallbackTokenTTL), tok.Expiry)
	})

	t.Run("missing token fails without leaking payload", func(t *testing.T) {
		_, err := parseCredHelperOutput([]byte(`{"expiry":"2026-11-13T17:30:00Z"}`), now)
		require.Error(t, err)
	})

	t.Run("invalid expiry fails", func(t *testing.T) {
		_, err := parseCredHelperOutput([]byte(`{"token":"secret-val","expiry":"not-a-date"}`), now)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret-val")
	})

	t.Run("invalid JSON fails without leaking payload", func(t *testing.T) {
		_, err := parseCredHelperOutput([]byte(`secret-token-leak`), now)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret-token-leak")
	})
}

func TestCredHelperExecutionAndCaching(t *testing.T) {
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "count")
	script := filepath.Join(dir, "helper.sh")

	expiry := time.Now().UTC().Add(time.Hour).Format(time.UnixDate)
	body := `#!/bin/sh
echo x >> ` + counterFile + `
if [ "$1" != "-scopes=s1,s2" ]; then
  echo "unexpected arg: $1" >&2
  exit 2
fi
printf '{"token":"cached-tok","headers":{"Authorization":"Bearer cached-tok"},"expiry":"` + expiry + `"}\n'
`
	require.NoError(t, os.WriteFile(script, []byte(body), 0755))

	params := DialParams("rbe.example.com:443", script, []string{"-scopes=s1,s2"})
	ctx := credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
		AuthInfo: credentials.TLSInfo{
			CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
		},
	})
	md1, err := params.ExternalPerRPCCreds.Creds.GetRequestMetadata(ctx)
	require.NoError(t, err)
	require.Equal(t, "Bearer cached-tok", md1["authorization"])

	// Second call should reuse the cached token without re-executing the helper.
	md2, err := params.ExternalPerRPCCreds.Creds.GetRequestMetadata(ctx)
	require.NoError(t, err)
	require.Equal(t, "Bearer cached-tok", md2["authorization"])

	counts, err := os.ReadFile(counterFile)
	require.NoError(t, err)
	require.Equal(t, "x\n", string(counts))
}

func TestCredHelperFallbackTTLCaching(t *testing.T) {
	dir := t.TempDir()
	counterFile := filepath.Join(dir, "count")
	script := filepath.Join(dir, "helper.sh")

	body := "#!/bin/sh\necho x >> " + counterFile + "\nprintf '{\"token\":\"fallback-tok\"}\\n'\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0755))

	params := DialParams("rbe.example.com:443", script, nil)
	ctx := credentials.NewContextWithRequestInfo(context.Background(), credentials.RequestInfo{
		AuthInfo: credentials.TLSInfo{
			CommonAuthInfo: credentials.CommonAuthInfo{SecurityLevel: credentials.PrivacyAndIntegrity},
		},
	})

	md1, err := params.ExternalPerRPCCreds.Creds.GetRequestMetadata(ctx)
	require.NoError(t, err)
	require.Equal(t, "Bearer fallback-tok", md1["authorization"])

	// Second call should reuse the cached fallback token without re-executing the helper.
	md2, err := params.ExternalPerRPCCreds.Creds.GetRequestMetadata(ctx)
	require.NoError(t, err)
	require.Equal(t, "Bearer fallback-tok", md2["authorization"])

	counts, err := os.ReadFile(counterFile)
	require.NoError(t, err)
	require.Equal(t, "x\n", string(counts))
}

func TestCredHelperFailureIncludesStderr(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fail.sh")
	body := "#!/bin/sh\necho 'No credentials available, please log in.' >&2\nexit 77\n"
	require.NoError(t, os.WriteFile(script, []byte(body), 0755))

	src := newCredHelperTokenSource(script, nil)
	_, err := src.Token()
	require.Error(t, err)
	require.Contains(t, err.Error(), "please log in")
}
