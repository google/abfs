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
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/health"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote/servers/auth"
)

type mockTokenSource struct{}

func (m mockTokenSource) Token() (*oauth2.Token, error) {
	return &oauth2.Token{
		AccessToken: "mock-token",
		TokenType:   "Bearer",
	}, nil
}

func TestGrpcDialHealthy_DisableTLS(t *testing.T) {
	// 1. Start a local non-TLS gRPC server with Health service
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer()
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)

	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	// 2. Try to connect with TokenSource and DisableTLS: true (should succeed)
	opts := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      mockTokenSource{},
		DisableTLS:       true,
	}

	conn, err := GrpcDialHealthy(opts)
	require.NoError(t, err)
	require.NotNil(t, conn)
	require.NoError(t, conn.Close())

	// 3. Try to connect with TokenSource and DisableTLS: false (should fail because server is non-TLS)
	optsFail := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      mockTokenSource{},
		DisableTLS:       false,
	}

	_, err = GrpcDialHealthy(optsFail)
	require.Error(t, err)
}

func TestGrpcDialHealthy_TLSWithoutTokenSource(t *testing.T) {
	// 1. Start a local non-TLS gRPC server with Health service
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer()
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)

	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	// 2. Try to connect with TokenSource: nil and DisableTLS: false
	// Since the server is non-TLS, the client SHOULD attempt TLS and fail.
	opts := &GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		TokenSource:      nil,
		DisableTLS:       false,
	}

	_, err = GrpcDialHealthy(opts)
	require.Error(t, err, "expected connection to fail because client uses TLS but server is non-TLS")
}

type mockBytesStatHandler struct{}

func (m mockBytesStatHandler) AddBytesSent(int64)     {}
func (m mockBytesStatHandler) AddBytesReceived(int64) {}

// buildPerRPCCredentials must pick the credentials purely from the configured auth type, never by
// inferring it from the environment.
func TestBuildPerRPCCredentials(t *testing.T) {
	tests := []struct {
		name        string
		authType    instance.AuthType
		tokenSource auth.TokenSource
		disableTLS  bool
		wantErr     bool
		wantNil     bool
	}{
		{
			name:     "no auth",
			authType: instance.AuthTypeNone,
			wantNil:  true,
		},
		{
			name:        "gcpuser uses a plain bearer token",
			authType:    instance.AuthTypeGCPUser,
			tokenSource: mockTokenSource{},
		},
		{
			name:        "gcpsa uses a plain bearer token",
			authType:    instance.AuthTypeGCPSA,
			tokenSource: mockTokenSource{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			creds, err := buildPerRPCCredentials(&GrpcDialOpts{
				Address:     "test-host.example.com:443",
				AuthType:    tc.authType,
				TokenSource: tc.tokenSource,
				DisableTLS:  tc.disableTLS,
			})
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			if tc.wantNil {
				require.Nil(t, creds)
				return
			}
			require.IsType(t, tokenSourceCreds{}, creds)
		})
	}
}

// The built-in auth types must not require a client certificate, so a local TLS server (e.g.
// reached through a tunnel) stays reachable.
func TestBuildTransportCredentials_BuiltinAuthTypesNeedNoClientCert(t *testing.T) {
	for _, authType := range []instance.AuthType{instance.AuthTypeNone, instance.AuthTypeGCPUser, instance.AuthTypeGCPSA} {
		t.Run(string(authType), func(t *testing.T) {
			creds, err := buildTransportCredentials(&GrpcDialOpts{
				Address:  "test-host.example.com:443",
				AuthType: authType,
			})
			require.NoError(t, err)
			require.Equal(t, "tls", creds.Info().SecurityProtocol)
		})
	}
}

func TestGrpcDialHealthy_AuthAndMetadataForwarding(t *testing.T) {
	var receivedMD metadata.MD
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		md, _ := metadata.FromIncomingContext(ctx)
		receivedMD = md
		return handler(ctx, req)
	}))
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)

	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	conn, err := GrpcDialHealthy(&GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		AuthType:         instance.AuthTypeGCPUser,
		TokenSource:      mockTokenSource{},
		DisableTLS:       true,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	cli := grpc_health_v1.NewHealthClient(conn)
	req := &grpc_health_v1.HealthCheckRequest{Service: serviceName}

	t.Run("default falls back to TokenSource", func(t *testing.T) {
		_, err := cli.Check(context.Background(), req)
		require.NoError(t, err)
		require.Equal(t, []string{"Bearer mock-token"}, receivedMD.Get("authorization"))
		require.Equal(t, []string{"0.1.2"}, receivedMD.Get("client-version"))
	})

	t.Run("preserves outgoing metadata and authorization without duplicating", func(t *testing.T) {
		ctx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs(
			"authorization", "Bearer outgoing-user-token",
			"x-custom-header", "custom-val",
		))
		_, err := cli.Check(ctx, req)
		require.NoError(t, err)
		require.Equal(t, []string{"Bearer outgoing-user-token"}, receivedMD.Get("authorization"))
		require.Equal(t, []string{"custom-val"}, receivedMD.Get("x-custom-header"))
		require.Equal(t, []string{"0.1.2"}, receivedMD.Get("client-version"))
	})
}

// fakeTransientErr is retried while stubTransientProxyError is in effect.
var fakeTransientErr = status.Error(codes.Internal, "fake transient proxy error")

// stubTransientProxyError makes isTransientProxyError match fakeTransientErr, also when wrapped or
// received over the wire, until the test ends.
func stubTransientProxyError(t *testing.T) {
	orig := isTransientProxyError
	t.Cleanup(func() { isTransientProxyError = orig })
	isTransientProxyError = func(err error) bool {
		st, ok := status.FromError(err)
		return err != nil && ok && st.Code() == codes.Internal && strings.Contains(st.Message(), "fake transient proxy error")
	}
}

func TestRetryInternalErrorInterceptor(t *testing.T) {
	stubTransientProxyError(t)

	tests := []struct {
		name      string
		errs      []error
		wantErr   error
		wantCalls int
	}{
		{name: "success", errs: nil, wantCalls: 1},
		{name: "transient error is retried", errs: []error{fakeTransientErr, fakeTransientErr}, wantCalls: 3},
		{name: "other internal error is not retried", errs: []error{status.Error(codes.Internal, "something is wrong on the server")}, wantErr: status.Error(codes.Internal, "something is wrong on the server"), wantCalls: 1},
		{name: "gives up", errs: []error{fakeTransientErr, fakeTransientErr, fakeTransientErr}, wantErr: fakeTransientErr, wantCalls: 3},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			invoker := func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, opts ...grpc.CallOption) error {
				calls++
				if calls <= len(tc.errs) {
					return tc.errs[calls-1]
				}
				return nil
			}
			err := retryInternalErrorInterceptor(3, time.Millisecond)(context.Background(), "/test/Method", nil, nil, nil, invoker)
			if tc.wantErr == nil {
				require.NoError(t, err)
			} else {
				require.Equal(t, tc.wantErr.Error(), err.Error())
			}
			require.Equal(t, tc.wantCalls, calls)
		})
	}
}

type fakePerRPCCreds struct{}

func (fakePerRPCCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"x-test-auth": "fake"}, nil
}

func (fakePerRPCCreds) RequireTransportSecurity() bool { return false }

// registerFakeAuthDialer registers an authDialer for a test-only auth type and removes it when the
// test ends.
func registerFakeAuthDialer(t *testing.T, d authDialer) instance.AuthType {
	const authType instance.AuthType = "test-auth-dialer"
	authDialers[authType] = d
	t.Cleanup(func() { delete(authDialers, authType) })
	return authType
}

func TestAuthDialer_RequireTLS(t *testing.T) {
	authType := registerFakeAuthDialer(t, authDialer{requireTLS: true})
	_, err := buildTransportCredentials(&GrpcDialOpts{
		Address:    "test-host.example.com:443",
		AuthType:   authType,
		DisableTLS: true,
	})
	require.EqualError(t, err, `auth type "test-auth-dialer" requires TLS, but TLS is disabled`)
}

func TestAuthDialer_ConfigureTLS(t *testing.T) {
	var gotOpts *GrpcDialOpts
	authType := registerFakeAuthDialer(t, authDialer{
		configureTLS: func(o *GrpcDialOpts, cfg *tls.Config) error {
			gotOpts = o
			cfg.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) {
				return &tls.Certificate{}, nil
			}
			return nil
		},
	})
	opts := &GrpcDialOpts{Address: "test-host.example.com:443", AuthType: authType}
	tlsConfig, err := buildTLSConfig(opts)
	require.NoError(t, err)
	require.Same(t, opts, gotOpts)
	require.NotNil(t, tlsConfig.GetClientCertificate)

	authType = registerFakeAuthDialer(t, authDialer{
		configureTLS: func(*GrpcDialOpts, *tls.Config) error { return fmt.Errorf("no client cert") },
	})
	_, err = buildTLSConfig(&GrpcDialOpts{Address: "test-host.example.com:443", AuthType: authType})
	require.EqualError(t, err, "no client cert")
}

// The per-RPC credentials and dial options of a registered authDialer are used by
// GrpcDialHealthy instead of the default bearer token.
func TestAuthDialer_GrpcDialHealthy(t *testing.T) {
	var receivedMD metadata.MD
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = lis.Close() }()

	s := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		receivedMD, _ = metadata.FromIncomingContext(ctx)
		return handler(ctx, req)
	}))
	hs := health.NewServer()
	serviceName := "test-service"
	hs.SetServingStatus(serviceName, grpc_health_v1.HealthCheckResponse_SERVING)
	grpc_health_v1.RegisterHealthServer(s, hs)
	go func() {
		_ = s.Serve(lis)
	}()
	defer s.GracefulStop()

	var intercepted int
	authType := registerFakeAuthDialer(t, authDialer{
		perRPCCredentials: func(o *GrpcDialOpts) (credentials.PerRPCCredentials, error) {
			return fakePerRPCCreds{}, nil
		},
		dialOptions: []grpc.DialOption{grpc.WithChainUnaryInterceptor(func(ctx context.Context, method string, req, reply interface{}, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			intercepted++
			return invoker(ctx, method, req, reply, cc, opts...)
		})},
	})

	conn, err := GrpcDialHealthy(&GrpcDialOpts{
		ServiceName:      serviceName,
		Address:          lis.Addr().String(),
		BytesStatHandler: mockBytesStatHandler{},
		ClientVersion:    "0.1.2",
		ServerMinVersion: "0.1.1",
		AuthType:         authType,
		TokenSource:      mockTokenSource{},
		DisableTLS:       true,
	})
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()

	require.Equal(t, 1, intercepted, "the health check should go through the authDialer's dial options")
	require.Equal(t, []string{"fake"}, receivedMD.Get("x-test-auth"))
	require.Empty(t, receivedMD.Get("authorization"), "the default bearer token should not be sent")
}
