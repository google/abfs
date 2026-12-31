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
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAuthTypeSet(t *testing.T) {
	for _, v := range []string{"none", "gcpuser", "gcpsa"} {
		var a AuthType
		require.NoError(t, a.Set(v))
		require.Equal(t, AuthType(v), a)
	}
	var a AuthType
	require.EqualError(t, a.Set("bogus"), "invalid auth type")
}

func TestRegisterAuthType(t *testing.T) {
	saved := authTypes
	t.Cleanup(func() { authTypes = saved })
	authTypes = append([]authTypeInfo(nil), saved...)

	RegisterAuthType("testauth", "Test authentication")

	var a AuthType
	require.NoError(t, a.Set("testauth"))
	require.Equal(t, AuthType("testauth"), a)
	require.True(t, strings.HasPrefix(AuthTypes(), "none,gcpuser,gcpsa,"))
	require.True(t, strings.HasSuffix(AuthTypes(), ",testauth"))
	values := a.EnumValues()
	require.Equal(t, [2]string{"none", "No authentication"}, values[0])
	require.Equal(t, [2]string{"testauth", "Test authentication"}, values[len(values)-1])
}
