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

package abfsrepo

import (
	"bytes"
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/google/abfs/manifest"
)

func TestMarshalXMLRPCRequest(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		args     []string
		expected string
	}{
		{
			name:     "no args",
			method:   "SomeMethod",
			args:     nil,
			expected: `<?xml version="1.0"?><methodCall><methodName>SomeMethod</methodName><params></params></methodCall>`,
		},
		{
			name:     "one arg",
			method:   "SomeMethod",
			args:     []string{"arg1"},
			expected: `<?xml version="1.0"?><methodCall><methodName>SomeMethod</methodName><params><param><value><string>arg1</string></value></param></params></methodCall>`,
		},
		{
			name:     "two args with escaping",
			method:   "SomeMethod",
			args:     []string{"arg1", "arg2 <>&\"'"},
			expected: `<?xml version="1.0"?><methodCall><methodName>SomeMethod</methodName><params><param><value><string>arg1</string></value></param><param><value><string>arg2 &lt;&gt;&amp;&#34;&#39;</string></value></param></params></methodCall>`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := marshalXMLRPCRequest(tt.method, tt.args...)
			if got != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, got)
			}
		})
	}
}

func TestExtractManifestResponse(t *testing.T) {
	tests := []struct {
		name            string
		xml             string
		expectedSuccess bool
		expectedXML     string
		expectError     bool
	}{
		{
			name: "success true",
			xml: `<?xml version="1.0"?>
<methodResponse>
  <params>
    <param>
      <value>
        <array>
          <data>
            <value><boolean>1</boolean></value>
            <value><string>&lt;manifest&gt;&lt;/manifest&gt;</string></value>
          </data>
        </array>
      </value>
    </param>
  </params>
</methodResponse>`,
			expectedSuccess: true,
			expectedXML:     "<manifest></manifest>",
			expectError:     false,
		},
		{
			name: "success false with error message",
			xml: `<?xml version="1.0"?>
<methodResponse>
  <params>
    <param>
      <value>
        <array>
          <data>
            <value><boolean>0</boolean></value>
            <value><string>build not found</string></value>
          </data>
        </array>
      </value>
    </param>
  </params>
</methodResponse>`,
			expectedSuccess: false,
			expectedXML:     "build not found",
			expectError:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var resp xmlrpcResponse
			err := xml.Unmarshal([]byte(tt.xml), &resp)
			require.NoError(t, err)

			success, manifestXML, err := extractManifestResponse(&resp)
			if (err != nil) != tt.expectError {
				t.Fatalf("expected error: %v, got: %v", tt.expectError, err)
			}
			if !tt.expectError {
				if success != tt.expectedSuccess {
					t.Errorf("expected success %v, got %v", tt.expectedSuccess, success)
				}
				if manifestXML != tt.expectedXML {
					t.Errorf("expected xml %q, got %q", tt.expectedXML, manifestXML)
				}
			}
		})
	}
}

func TestGetSyncTarget(t *testing.T) {
	// Helper to clear env
	clearEnv := func() {
		require.NoError(t, os.Unsetenv("SYNC_TARGET"))
		require.NoError(t, os.Unsetenv("TARGET_PRODUCT"))
		require.NoError(t, os.Unsetenv("TARGET_BUILD_VARIANT"))
		require.NoError(t, os.Unsetenv("TARGET_RELEASE"))
	}

	tests := []struct {
		name     string
		env      map[string]string
		expected string
	}{
		{
			name:     "nothing set",
			env:      nil,
			expected: "",
		},
		{
			name: "SYNC_TARGET takes precedence",
			env: map[string]string{
				"SYNC_TARGET":          "sync-target-value",
				"TARGET_PRODUCT":       "prod",
				"TARGET_BUILD_VARIANT": "var",
			},
			expected: "sync-target-value",
		},
		{
			name: "explicit empty SYNC_TARGET does not fall back to TARGET_PRODUCT",
			env: map[string]string{
				"SYNC_TARGET":          "",
				"TARGET_PRODUCT":       "prod",
				"TARGET_RELEASE":       "trunk_staging",
				"TARGET_BUILD_VARIANT": "userdebug",
			},
			expected: "",
		},
		{
			name: "product and variant and release",
			env: map[string]string{
				"TARGET_PRODUCT":       "prod",
				"TARGET_BUILD_VARIANT": "var",
				"TARGET_RELEASE":       "rel",
			},
			expected: "prod-rel-var",
		},
		{
			name: "product and variant only",
			env: map[string]string{
				"TARGET_PRODUCT":       "prod",
				"TARGET_BUILD_VARIANT": "var",
			},
			expected: "prod-var",
		},
		{
			name: "incomplete product/variant",
			env: map[string]string{
				"TARGET_PRODUCT": "prod",
			},
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv()
			for k, v := range tt.env {
				require.NoError(t, os.Setenv(k, v))
			}
			defer clearEnv()

			got := getSyncTarget()
			if got != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, got)
			}
		})
	}
}

func TestFetchSmartSyncManifest(t *testing.T) {
	t.Setenv("PATH", "")
	clearEnv := func() {
		require.NoError(t, os.Unsetenv("SYNC_BRANCH"))
		require.NoError(t, os.Unsetenv("SYNC_TARGET"))
		require.NoError(t, os.Unsetenv("TARGET_PRODUCT"))
		require.NoError(t, os.Unsetenv("TARGET_RELEASE"))
		require.NoError(t, os.Unsetenv("TARGET_BUILD_VARIANT"))
	}

	tests := []struct {
		name           string
		manifestBranch string
		syncBranchOpt  map[string]string
		env            map[string]string
		expectedArgs   []string
	}{
		{
			name:           "manifest branch and SYNC_TARGET",
			manifestBranch: "refs/heads/master",
			env: map[string]string{
				"SYNC_TARGET": "target-value",
			},
			expectedArgs: []string{"master", "target-value"},
		},
		{
			name:           "SYNC_BRANCH overrides manifestBranch with lunch target",
			manifestBranch: "refs/heads/main",
			env: map[string]string{
				"SYNC_BRANCH":          "main-warmup",
				"TARGET_PRODUCT":       "prod",
				"TARGET_RELEASE":       "trunk_staging",
				"TARGET_BUILD_VARIANT": "userdebug",
			},
			expectedArgs: []string{"main-warmup", "prod-trunk_staging-userdebug"},
		},
		{
			name:           "empty SYNC_BRANCH falls back to manifestBranch",
			manifestBranch: "refs/heads/main",
			env: map[string]string{
				"SYNC_BRANCH":          "",
				"TARGET_PRODUCT":       "prod",
				"TARGET_RELEASE":       "trunk_staging",
				"TARGET_BUILD_VARIANT": "userdebug",
			},
			expectedArgs: []string{"main", "prod-trunk_staging-userdebug"},
		},
		{
			name:           "unset SYNC_BRANCH and target sends branch only",
			manifestBranch: "refs/heads/main",
			env:            nil,
			expectedArgs:   []string{"main"},
		},
		{
			name:           "explicit empty SYNC_TARGET omits target argument",
			manifestBranch: "refs/heads/main",
			env: map[string]string{
				"SYNC_BRANCH":          "main-warmup",
				"SYNC_TARGET":          "",
				"TARGET_PRODUCT":       "prod",
				"TARGET_RELEASE":       "trunk_staging",
				"TARGET_BUILD_VARIANT": "userdebug",
			},
			expectedArgs: []string{"main-warmup"},
		},
		{
			name:           "SyncOpts.SyncBranch overrides matching manifestBranch",
			manifestBranch: "refs/heads/main",
			syncBranchOpt: map[string]string{
				"main": "main-warmup",
			},
			expectedArgs: []string{"main-warmup"},
		},
		{
			name:           "SyncOpts.SyncBranch does not override non-matching manifestBranch",
			manifestBranch: "refs/heads/other",
			syncBranchOpt: map[string]string{
				"main": "main-warmup",
			},
			expectedArgs: []string{"other"},
		},
		{
			name:           "SYNC_BRANCH env overrides SyncOpts.SyncBranch",
			manifestBranch: "refs/heads/main",
			syncBranchOpt: map[string]string{
				"main": "main-warmup",
			},
			env: map[string]string{
				"SYNC_BRANCH": "custom-env-branch",
			},
			expectedArgs: []string{"custom-env-branch"},
		},
		{
			name:           "explicit empty SYNC_BRANCH env overrides SyncOpts.SyncBranch and falls back to manifestBranch",
			manifestBranch: "refs/heads/main",
			syncBranchOpt: map[string]string{
				"main": "main-warmup",
			},
			env: map[string]string{
				"SYNC_BRANCH": "",
			},
			expectedArgs: []string{"main"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv()
			for k, v := range tt.env {
				require.NoError(t, os.Setenv(k, v))
			}
			defer clearEnv()

			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Content-Type") != "text/xml" {
					t.Errorf("expected Content-Type text/xml, got %s", r.Header.Get("Content-Type"))
				}

				body, _ := io.ReadAll(r.Body)
				expectedReq := marshalXMLRPCRequest("GetApprovedManifest", tt.expectedArgs...)
				if string(body) != expectedReq {
					t.Errorf("expected request %q, got %q", expectedReq, string(body))
				}

				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(http.StatusOK)
				_, err := fmt.Fprint(w, `<?xml version="1.0"?>
<methodResponse>
  <params>
    <param>
      <value>
        <array>
          <data>
            <value><boolean>1</boolean></value>
            <value><string>&lt;manifest&gt;&lt;/manifest&gt;</string></value>
          </data>
        </array>
      </value>
    </param>
  </params>
</methodResponse>`)
				require.NoError(t, err)
			}))
			defer server.Close()

			r := &Repo{manifestBranch: tt.manifestBranch}
			manifestXML, err := r.fetchSmartSyncManifest(t.Context(), server.URL, "", SyncOpts{
				SyncBranch: tt.syncBranchOpt,
			})
			require.NoError(t, err)
			require.Equal(t, "<manifest></manifest>", manifestXML)
		})
	}
}

func TestCallManifestRPC_Auth(t *testing.T) {
	t.Setenv("PATH", "")
	username := "testuser"
	password := "testpass"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, p, ok := r.BasicAuth()
		if !ok || u != username || p != password {
			t.Errorf("expected basic auth %s:%s, got %s:%s (ok=%v)", username, password, u, p, ok)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/xml")
		w.WriteHeader(http.StatusOK)
		_, err := fmt.Fprint(w, `<?xml version="1.0"?>
<methodResponse>
  <params>
    <param>
      <value>
        <array>
          <data>
            <value><boolean>1</boolean></value>
            <value><string>ok</string></value>
          </data>
        </array>
      </value>
    </param>
  </params>
</methodResponse>`)
		require.NoError(t, err)
	}))
	defer server.Close()

	// Test auth via opts
	opts := SyncOpts{
		ManifestServerUsername: username,
		ManifestServerPassword: password,
	}
	_, err := callManifestRPC(t.Context(), server.URL, "", "req", opts)
	if err != nil {
		t.Errorf("unexpected error with opts auth: %v", err)
	}

	// Test auth via URL
	parsedURL, _ := url.Parse(server.URL)
	parsedURL.User = url.UserPassword(username, password)

	_, err = callManifestRPC(t.Context(), parsedURL.String(), "", "req", SyncOpts{})
	if err != nil {
		t.Errorf("unexpected error with URL auth: %v", err)
	}
}

func TestManifestNotice(t *testing.T) {
	r := &Repo{}
	if r.ManifestNotice() != "" {
		t.Errorf("expected empty notice for nil flatMan")
	}
	r.flatMan = &manifest.Manifest{}
	if r.ManifestNotice() != "" {
		t.Errorf("expected empty notice for nil Notice")
	}
	notice := manifest.Notice("test notice")
	r.flatMan.Notice = &notice
	if r.ManifestNotice() != "test notice" {
		t.Errorf("expected 'test notice', got %q", r.ManifestNotice())
	}
}

func TestCallManifestRPC_Errors(t *testing.T) {
	t.Setenv("PATH", "")
	tests := []struct {
		name        string
		statusCode  int
		contentType string
		response    string
		expectedErr string
	}{
		{
			name:        "http error",
			statusCode:  http.StatusInternalServerError,
			contentType: "text/xml",
			response:    "internal server error",
			expectedErr: "failed with status: 500 Internal Server Error",
		},
		{
			name:        "invalid xml",
			statusCode:  http.StatusOK,
			contentType: "text/xml",
			response:    "invalid xml",
			expectedErr: "failed to unmarshal XML-RPC response",
		},
		{
			name:        "fault response",
			statusCode:  http.StatusOK,
			contentType: "text/xml",
			response: `<?xml version="1.0"?>
<methodResponse>
  <fault>
    <value>
      <struct>
        <member>
          <name>faultCode</name>
          <value><int>4</int></value>
        </member>
        <member>
          <name>faultString</name>
          <value><string>Too many parameters.</string></value>
        </member>
      </struct>
    </value>
  </fault>
</methodResponse>`,
			expectedErr: "XML-RPC fault: Too many parameters.",
		},
		{
			name:        "missing params",
			statusCode:  http.StatusOK,
			contentType: "text/xml",
			response: `<?xml version="1.0"?>
<methodResponse>
</methodResponse>`,
			expectedErr: "invalid XML-RPC response: missing params",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.statusCode)
				_, _ = fmt.Fprint(w, tt.response)
			}))
			defer server.Close()

			_, err := callManifestRPC(t.Context(), server.URL, "", "req", SyncOpts{})
			require.Error(t, err)
			require.Contains(t, err.Error(), tt.expectedErr)
			if tt.statusCode != http.StatusOK {
				require.Contains(t, err.Error(), fmt.Sprintf("XML-RPC request to %s failed with status:", server.URL))
			}
		})
	}
}

type logWriterFunc func([]byte) (int, error)

func (f logWriterFunc) Write(p []byte) (int, error) { return f(p) }

func TestCallManifestRPC_Retry(t *testing.T) {
	t.Setenv("PATH", "")

	setBackoff := func(t *testing.T, d time.Duration) {
		t.Helper()
		orig := smartSyncRetryInitialBackoff
		smartSyncRetryInitialBackoff = d
		t.Cleanup(func() {
			smartSyncRetryInitialBackoff = orig
		})
	}
	captureLogs := func(t *testing.T, w io.Writer) {
		t.Helper()
		orig := log.Writer()
		log.SetOutput(w)
		t.Cleanup(func() {
			log.SetOutput(orig)
		})
	}

	const okXML = `<?xml version="1.0"?><methodResponse><params><param><value><array><data><value><boolean>1</boolean></value><value><string>ok</string></value></data></array></value></param></params></methodResponse>`

	for _, status := range []int{http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout} {
		t.Run(fmt.Sprintf("retries %d then succeeds", status), func(t *testing.T) {
			setBackoff(t, 0)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := attempts.Add(1)
				if ct := r.Header.Get("Content-Type"); ct != "text/xml" {
					t.Errorf("attempt %d: expected Content-Type text/xml, got %q", n, ct)
				}
				body, err := io.ReadAll(r.Body)
				if err != nil {
					t.Errorf("attempt %d: failed to read body: %v", n, err)
				} else if string(body) != "req-body" {
					t.Errorf("attempt %d: expected body %q, got %q", n, "req-body", string(body))
				}

				if n < 3 {
					w.WriteHeader(status)
					return
				}
				w.Header().Set("Content-Type", "text/xml")
				w.WriteHeader(http.StatusOK)
				if _, err := fmt.Fprint(w, okXML); err != nil {
					t.Errorf("attempt %d: failed to write response: %v", n, err)
				}
			}))
			defer server.Close()

			got, err := callManifestRPC(t.Context(), server.URL, "", "req-body", SyncOpts{})
			require.NoError(t, err)
			require.Equal(t, "ok", got)
			require.Equal(t, int32(3), attempts.Load())
		})
	}

	t.Run("exhausts retries on persistent 502", func(t *testing.T) {
		setBackoff(t, time.Millisecond)
		var logs bytes.Buffer
		captureLogs(t, &logs)
		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		_, err := callManifestRPC(t.Context(), server.URL, "", "req", SyncOpts{})
		require.Error(t, err)
		require.Equal(t, int32(smartSyncRetryMaxAttempts), attempts.Load())
		require.Contains(t, err.Error(), server.URL)
		require.Contains(t, err.Error(), "502 Bad Gateway")
		require.Contains(t, err.Error(), fmt.Sprintf("after %d attempts", smartSyncRetryMaxAttempts))
		require.Contains(t, logs.String(), "retrying in 1ms")
		require.Contains(t, logs.String(), "retrying in 2ms")
	})

	for _, status := range []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(fmt.Sprintf("does not retry %d", status), func(t *testing.T) {
			setBackoff(t, 0)
			var attempts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(status)
			}))
			defer server.Close()

			_, err := callManifestRPC(t.Context(), server.URL, "", "req", SyncOpts{})
			require.Error(t, err)
			require.Equal(t, int32(1), attempts.Load())
			require.Contains(t, err.Error(), server.URL)
			require.NotContains(t, err.Error(), "after ")
		})
	}

	t.Run("stops waiting on context cancellation", func(t *testing.T) {
		setBackoff(t, time.Hour)
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		captureLogs(t, logWriterFunc(func(p []byte) (int, error) {
			if bytes.Contains(p, []byte("retrying in")) {
				cancel()
			}
			return len(p), nil
		}))

		var attempts atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		_, err := callManifestRPC(ctx, server.URL, "", "req", SyncOpts{})
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, int32(1), attempts.Load())
		require.Contains(t, err.Error(), server.URL)
		require.Contains(t, err.Error(), "retry canceled")
	})

	t.Run("redacts password from URL in error", func(t *testing.T) {
		setBackoff(t, 0)
		var logs bytes.Buffer
		captureLogs(t, &logs)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer server.Close()

		parsedURL, err := url.Parse(server.URL)
		require.NoError(t, err)
		parsedURL.User = url.UserPassword("testuser", "secretpass")

		_, err = callManifestRPC(t.Context(), parsedURL.String(), "", "req", SyncOpts{})
		require.Error(t, err)
		require.Contains(t, err.Error(), parsedURL.Host)
		require.NotContains(t, err.Error(), "secretpass")
		require.Contains(t, logs.String(), parsedURL.Host)
		require.NotContains(t, logs.String(), "secretpass")
	})
}

func TestSmartSyncProxy(t *testing.T) {
	ctx := t.Context()

	t.Run("no helper", func(t *testing.T) {
		t.Setenv("PATH", "")
		proxy, err := smartSyncProxy(ctx, "https://example.com/manifest", "")
		require.NoError(t, err)
		require.Nil(t, proxy)
	})

	t.Run("helper returns proxy URL", func(t *testing.T) {
		t.Setenv("PATH", "")
		tmpDir := t.TempDir()
		helperPath := filepath.Join(tmpDir, "helper.sh")
		script := "#!/bin/sh\necho '{\"status\":\"ok\",\"message\":\"http://proxy.example.com:8080\"}'\n"
		require.NoError(t, os.WriteFile(helperPath, []byte(script), 0755))

		proxy, err := smartSyncProxy(ctx, "https://example.com/manifest", helperPath)
		require.NoError(t, err)
		require.NotNil(t, proxy)
		require.Equal(t, "http://proxy.example.com:8080", proxy.String())
	})

	t.Run("helper returns empty message", func(t *testing.T) {
		t.Setenv("PATH", "")
		tmpDir := t.TempDir()
		helperPath := filepath.Join(tmpDir, "helper.sh")
		script := "#!/bin/sh\necho '{\"status\":\"ok\",\"message\":\"\"}'\n"
		require.NoError(t, os.WriteFile(helperPath, []byte(script), 0755))

		proxy, err := smartSyncProxy(ctx, "https://example.com/manifest", helperPath)
		require.NoError(t, err)
		require.Nil(t, proxy)
	})

	t.Run("helper returns error status", func(t *testing.T) {
		t.Setenv("PATH", "")
		tmpDir := t.TempDir()
		helperPath := filepath.Join(tmpDir, "helper.sh")
		script := "#!/bin/sh\necho '{\"status\":\"error\",\"message\":\"auth failed\"}'\n"
		require.NoError(t, os.WriteFile(helperPath, []byte(script), 0755))

		_, err := smartSyncProxy(ctx, "https://example.com/manifest", helperPath)
		require.Error(t, err)
		require.Contains(t, err.Error(), "helper returned error error: auth failed")
	})

}
