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

package grpc

import (
	"crypto/sha1"
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"

	"github.com/google/abfs/shared/remote"
)

func TestLinkValidationToStatusRoundTrip(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		st, err := LinkValidationToStatus(&remote.ErrObjectLinkValidation{})
		require.NoError(t, err)
		assert.Equal(t, codes.FailedPrecondition, st.Code())
		assert.Empty(t, st.Details())
	})

	t.Run("many_missing_links", func(t *testing.T) {
		links := make([]Hash, 2000)
		for i := range links {
			var b [4]byte
			binary.LittleEndian.PutUint32(b[:], uint32(i+1))
			links[i] = Hash(sha1.Sum(b[:]))
		}

		st, err := LinkValidationToStatus(&remote.ErrObjectLinkValidation{MissingLinks: links})
		require.NoError(t, err)
		assert.Equal(t, codes.FailedPrecondition, st.Code())
		require.Len(t, st.Details(), len(links))

		unwrapped := UnwrapMissingLinkError(st.Err())
		var linkErr *remote.ErrObjectLinkValidation
		require.ErrorAs(t, unwrapped, &linkErr)
		assert.Equal(t, links, linkErr.MissingLinks)
	})
}
