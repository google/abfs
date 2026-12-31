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

package instance

import (
	"errors"
	"strings"
)

// We only support GCP user or service account authentication.
// This can move to a plugin based solution in the future if required
// to enable users to extend.
type AuthType string
type AuthInfo struct {
	Type       AuthType
	Audience   string
	RootCAFile string
	DisableTLS bool
}

const (
	AuthTypeNone    AuthType = "none"
	AuthTypeGCPUser AuthType = "gcpuser"
	AuthTypeGCPSA   AuthType = "gcpsa"
)

type authTypeInfo struct {
	t    AuthType
	desc string
}

// authTypes lists the supported auth types in display order. RegisterAuthType appends to it.
var authTypes = []authTypeInfo{
	{AuthTypeNone, "No authentication"},
	{AuthTypeGCPUser, "GCP user authentication (gcloud)"},
	{AuthTypeGCPSA, "GCP service account authentication"},
}

// RegisterAuthType adds an extra auth type with a description for help output. Call it from
// init().
func RegisterAuthType(t AuthType, desc string) {
	authTypes = append(authTypes, authTypeInfo{t, desc})
}

func (t *AuthType) Set(value string) error {
	for _, a := range authTypes {
		if a.t == AuthType(value) {
			*t = a.t
			return nil
		}
	}
	return errors.New("invalid auth type")
}
func (t *AuthType) String() string {
	return string(*t)
}

func (t *AuthType) Type() string {
	return "AuthType"
}

func AuthTypes() string {
	names := make([]string, len(authTypes))
	for i, a := range authTypes {
		names[i] = string(a.t)
	}
	return strings.Join(names, ",")
}

func (AuthType) EnumValues() [][2]string {
	values := make([][2]string, len(authTypes))
	for i, a := range authTypes {
		values[i] = [2]string{string(a.t), a.desc}
	}
	return values
}

func CreateAuthInfo(authType AuthType, authAudience string, rootCAFile string, disableTLS bool) AuthInfo {
	return AuthInfo{
		Type:       authType,
		Audience:   authAudience,
		RootCAFile: rootCAFile,
		DisableTLS: disableTLS,
	}
}
