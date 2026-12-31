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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	rc "github.com/bazelbuild/remote-apis-sdks/go/pkg/client"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/credentials/oauth"
)

const (
	defaultCredHelperTimeout     = 30 * time.Second
	defaultCredHelperExpiryDelta = 5 * time.Minute
	defaultFallbackTokenTTL      = 5 * time.Minute
)

// DialParams returns remote-apis-sdks DialParams for connecting to remote.
// If credHelper is empty, Application Default Credentials are used.
// Otherwise, credHelper (with optional credHelperArgs) is executed on demand
// and its OAuth2 token is cached in memory until shortly before expiry.
func DialParams(remote, credHelper string, credHelperArgs []string) rc.DialParams {
	if credHelper == "" {
		return rc.DialParams{
			Service:               remote,
			NoSecurity:            false,
			UseApplicationDefault: true,
		}
	}

	ts := oauth2.ReuseTokenSourceWithExpiry(
		nil,
		newCredHelperTokenSource(credHelper, credHelperArgs),
		defaultCredHelperExpiryDelta,
	)
	return rc.DialParams{
		Service:              remote,
		NoSecurity:           false,
		UseExternalAuthToken: true,
		ExternalPerRPCCreds: &rc.PerRPCCreds{
			Creds: oauth.TokenSource{TokenSource: ts},
		},
	}
}

type credHelperTokenSource struct {
	helper  string
	args    []string
	timeout time.Duration
	now     func() time.Time
}

func newCredHelperTokenSource(helper string, args []string) *credHelperTokenSource {
	argsCopy := append([]string(nil), args...)
	return &credHelperTokenSource{
		helper:  helper,
		args:    argsCopy,
		timeout: defaultCredHelperTimeout,
		now:     time.Now,
	}
}

func (s *credHelperTokenSource) Token() (*oauth2.Token, error) {
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout)
	defer cancel()

	cmd := exec.CommandContext(ctx, s.helper, s.args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		errMsg := strings.TrimSpace(stderr.String())
		if errMsg != "" {
			return nil, fmt.Errorf("rbe credential helper %q failed: %w: %s", s.helper, err, errMsg)
		}
		return nil, fmt.Errorf("rbe credential helper %q failed: %w", s.helper, err)
	}

	return parseCredHelperOutput(stdout.Bytes(), s.now())
}

// credHelperOutput matches both the reclient / sso-cred-helper JSON format
// (token + expiry + headers: map[string]string) and the Bazel credential helper
// JSON format (headers: map[string][]string + expires).
type credHelperOutput struct {
	Token   string                     `json:"token"`
	Headers map[string]json.RawMessage `json:"headers"`
	Expiry  string                     `json:"expiry"`
	Expires string                     `json:"expires"`
}

func parseCredHelperOutput(data []byte, now time.Time) (*oauth2.Token, error) {
	var out credHelperOutput
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("failed to parse rbe credential helper JSON output: %w", err)
	}

	token := strings.TrimSpace(out.Token)
	if token == "" {
		token = extractBearerFromHeaders(out.Headers)
	}
	if token == "" {
		return nil, errors.New("rbe credential helper output did not contain a token or Authorization Bearer header")
	}

	expiryStr := strings.TrimSpace(out.Expiry)
	if expiryStr == "" {
		expiryStr = strings.TrimSpace(out.Expires)
	}

	var expiry time.Time
	if expiryStr != "" {
		parsed, err := parseCredHelperExpiry(expiryStr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse rbe credential helper expiry %q: %w", expiryStr, err)
		}
		expiry = parsed
	} else {
		// Pad by defaultCredHelperExpiryDelta so oauth2.ReuseTokenSourceWithExpiry
		// caches fallback tokens for defaultFallbackTokenTTL instead of treating
		// them as immediately expired.
		expiry = now.Add(defaultCredHelperExpiryDelta + defaultFallbackTokenTTL)
	}

	return &oauth2.Token{
		AccessToken: token,
		TokenType:   "Bearer",
		Expiry:      expiry,
	}, nil
}

func extractBearerFromHeaders(headers map[string]json.RawMessage) string {
	for k, raw := range headers {
		if !strings.EqualFold(k, "Authorization") {
			continue
		}
		var single string
		if err := json.Unmarshal(raw, &single); err == nil {
			if tok := stripBearerPrefix(single); tok != "" {
				return tok
			}
		}
		var multi []string
		if err := json.Unmarshal(raw, &multi); err == nil {
			for _, v := range multi {
				if tok := stripBearerPrefix(v); tok != "" {
					return tok
				}
			}
		}
	}
	return ""
}

func stripBearerPrefix(headerVal string) string {
	val := strings.TrimSpace(headerVal)
	if len(val) > len("Bearer ") && strings.EqualFold(val[:len("Bearer ")], "Bearer ") {
		return strings.TrimSpace(val[len("Bearer "):])
	}
	return ""
}

func parseCredHelperExpiry(s string) (time.Time, error) {
	layouts := []string{
		time.RFC3339Nano,
		time.UnixDate,
		time.RFC1123,
		time.RFC1123Z,
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("unsupported time format")
}
