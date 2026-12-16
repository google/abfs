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

package collector

import (
	"context"
	"strings"
	"sync/atomic"

	"google.golang.org/grpc"
)

// stallCalls makes the first n calls of method stall until their context
// ends, as a write that hangs on an overloaded tablet, and counts the calls.
type stallCalls struct {
	method string
	n      atomic.Int32
	calls  atomic.Int32
}

func (s *stallCalls) stall(ctx context.Context, method string) error {
	if !strings.HasSuffix(method, s.method) {
		return nil
	}
	s.calls.Add(1)
	if s.n.Add(-1) < 0 {
		return nil
	}
	<-ctx.Done()
	return ctx.Err()
}

func (s *stallCalls) options() []grpc.DialOption {
	return []grpc.DialOption{
		grpc.WithStreamInterceptor(func(ctx context.Context, desc *grpc.StreamDesc, cc *grpc.ClientConn, method string, streamer grpc.Streamer, opts ...grpc.CallOption) (grpc.ClientStream, error) {
			if err := s.stall(ctx, method); err != nil {
				return nil, err
			}
			return streamer(ctx, desc, cc, method, opts...)
		}),
		grpc.WithUnaryInterceptor(func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if err := s.stall(ctx, method); err != nil {
				return err
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}),
	}
}
