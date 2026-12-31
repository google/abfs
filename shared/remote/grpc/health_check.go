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
	"crypto/x509"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"time"

	"golang.org/x/mod/semver"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"

	"github.com/google/abfs/shared/instance"
	"github.com/google/abfs/shared/remote/servers/auth"
)

func validateServerVersion(header metadata.MD, serverMinVersion string) error {
	serverVersion := "0.0.0"
	if len(header["server-version"]) > 0 {
		serverVersion = header["server-version"][0]
	}
	if semver.Compare("v"+serverVersion, "v"+serverMinVersion) < 0 {
		return fmt.Errorf("server version (%s) is less than minimum supported version (%s)", serverVersion, serverMinVersion)
	}
	return nil
}

func withClientVersionMetadata(ctx context.Context, clientVersion string) context.Context {
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		md = metadata.New(nil)
	} else {
		md = md.Copy()
	}
	md.Set("client-version", clientVersion)
	return metadata.NewOutgoingContext(ctx, md)
}

func outgoingAuthHeaderFromContext(ctx context.Context) string {
	if md, ok := metadata.FromOutgoingContext(ctx); ok {
		if vals := md.Get("authorization"); len(vals) > 0 && vals[0] != "" {
			return vals[0]
		}
	}
	return ""
}

func clientMetaInterceptor(serviceName, clientVersion, serverMinVersion string) grpc.UnaryClientInterceptor {
	servicePrefix := "/" + serviceName
	return func(
		ctx context.Context,
		method string,
		req interface{},
		reply interface{},
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		ctx = withClientVersionMetadata(ctx, clientVersion)

		var serverMeta metadata.MD
		opts = append(opts, grpc.Header(&serverMeta))
		err := invoker(ctx, method, req, reply, cc, opts...)
		if err != nil {
			return err
		}
		// Skip version checking the server on health check.
		// Once new server versions are deployed that don't check client version, we can stop sending the client-version (above) on health-checks also.
		if !strings.HasPrefix(method, servicePrefix) {
			return nil
		}
		if err := validateServerVersion(serverMeta, serverMinVersion); err != nil {
			return err
		}
		return nil
	}
}

func clientMetaStreamInterceptor(serviceName, clientVersion, serverMinVersion string) grpc.StreamClientInterceptor {
	return func(
		ctx context.Context,
		desc *grpc.StreamDesc,
		cc *grpc.ClientConn,
		method string,
		streamer grpc.Streamer,
		opts ...grpc.CallOption,
	) (grpc.ClientStream, error) {
		ctx = withClientVersionMetadata(ctx, clientVersion)

		cs, err := streamer(ctx, desc, cc, method, opts...)
		if err != nil {
			return nil, err
		}

		// TODO: after all servers are upgraded and sending their version with stream responses, we can enable this version check.
		//
		// // Skip version checking the server on health check.
		// // Once new server versions are deployed that don't check client version, we can stop sending the client-version (above) on health-checks also.
		// servicePrefix := "/" + serviceName
		// if !strings.HasPrefix(method, servicePrefix) {
		// 	return cs, nil
		// }

		// // Wait for header to get server version
		// header, err := cs.Header()
		// if err != nil {
		// 	// If we can't get header, it might be an error or just closed.
		// 	// Usually Header() returns error if the stream fails before headers are received.
		// 	return nil, err
		// }

		// if err := validateServerVersion(header, serverMinVersion); err != nil {
		// 	return nil, err
		// }

		return cs, nil
	}
}

const (
	transientRetryMaxAttempts    = 5
	transientRetryInitialBackoff = 100 * time.Millisecond
)

// isTransientProxyError reports whether err is a transient error from a proxy in front of the
// server that is safe to retry. By default no error is.
var isTransientProxyError = func(error) bool { return false }

// retryInternalErrorInterceptor retries errors that isTransientProxyError reports as transient.
// We don't want to retry all codes.Internal errors because it could be the server telling us
// something is wrong and then we would be multiplying the load.
func retryInternalErrorInterceptor(maxAttempts int, backoff time.Duration) grpc.UnaryClientInterceptor {
	return func(
		ctx context.Context,
		method string,
		req interface{},
		reply interface{},
		cc *grpc.ClientConn,
		invoker grpc.UnaryInvoker,
		opts ...grpc.CallOption,
	) error {
		var err error
		for i := 0; i < maxAttempts; i++ {
			err = invoker(ctx, method, req, reply, cc, opts...)
			if err == nil {
				return nil
			}

			if isTransientProxyError(err) {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(backoff):
					backoff *= 2
				}
				continue
			}
			return err
		}
		return err
	}
}

// GrpcDialOpts contains the options for GrpcDialHealthy.
type GrpcDialOpts struct {
	ServiceName      string
	Address          string
	BytesStatHandler BytesStatHandler
	ClientVersion    string
	ServerMinVersion string
	// AuthType explicitly selects how the client authenticates. It determines whether the
	// credentials of a registered authDialer are used instead of a plain bearer token.
	AuthType        instance.AuthType
	TokenSource     auth.TokenSource
	RootCAFile      string
	RetryPolicy     string
	DisableTLS      bool
	SkipHealthCheck bool
}

// authDialer customizes GrpcDialHealthy for an auth type that needs more than a bearer token.
type authDialer struct {
	// requireTLS rejects connections with TLS disabled.
	requireTLS bool
	// configureTLS adjusts the client TLS config, e.g. to add a client certificate.
	configureTLS func(o *GrpcDialOpts, cfg *tls.Config) error
	// perRPCCredentials replaces the default bearer token credentials.
	perRPCCredentials func(o *GrpcDialOpts) (credentials.PerRPCCredentials, error)
	// dialOptions are appended to the default dial options.
	dialOptions []grpc.DialOption
}

// authDialers holds the authDialer of each auth type that needs one. Set entries from init().
var authDialers = map[instance.AuthType]authDialer{}

type tokenSourceCreds struct {
	ts         auth.TokenSource
	requireTLS bool
}

func (t tokenSourceCreds) GetRequestMetadata(ctx context.Context, uri ...string) (map[string]string, error) {
	if outgoingAuthHeaderFromContext(ctx) != "" {
		return nil, nil
	}
	token, err := t.ts.Token()
	if err != nil {
		return nil, err
	}
	return map[string]string{
		"authorization": token.Type() + " " + token.AccessToken,
	}, nil
}

func (t tokenSourceCreds) RequireTransportSecurity() bool {
	return t.requireTLS
}

func buildTransportCredentials(o *GrpcDialOpts) (credentials.TransportCredentials, error) {
	if o.DisableTLS {
		if authDialers[o.AuthType].requireTLS {
			return nil, fmt.Errorf("auth type %q requires TLS, but TLS is disabled", o.AuthType)
		}
		return insecure.NewCredentials(), nil
	}

	tlsConfig, err := buildTLSConfig(o)
	if err != nil {
		return nil, err
	}
	return credentials.NewTLS(tlsConfig), nil
}

// buildTLSConfig builds the client TLS config. The root of trust is either the system trust store
// or the provided RootCAFile (useful for testing, internal CAs, or connecting directly to a
// specific server through a tunnel). The authDialer of the auth type, if any, can then adjust it,
// e.g. to add a client certificate for mTLS.
func buildTLSConfig(o *GrpcDialOpts) (*tls.Config, error) {
	// A zero value tls.Config verifies the server against the system trust store.
	tlsConfig := &tls.Config{}

	if o.RootCAFile != "" {
		// Use provided CA (useful for testing or internal CAs)
		certBytes, err := os.ReadFile(o.RootCAFile)
		if err != nil {
			return nil, fmt.Errorf("failed to read root CA file: %v", err)
		}
		certPool := x509.NewCertPool()
		if !certPool.AppendCertsFromPEM(certBytes) {
			return nil, fmt.Errorf("failed to add root CA to pool")
		}
		host, _, err := net.SplitHostPort(o.Address)
		if err != nil {
			return nil, fmt.Errorf("failed to split address %q into host and port: %w", o.Address, err)
		}
		tlsConfig.ServerName = host
		tlsConfig.RootCAs = certPool
	}

	if d := authDialers[o.AuthType]; d.configureTLS != nil {
		if err := d.configureTLS(o, tlsConfig); err != nil {
			return nil, err
		}
	}

	return tlsConfig, nil
}

// buildPerRPCCredentials returns the per-RPC credentials for the connection, or nil if the
// connection is unauthenticated.
func buildPerRPCCredentials(o *GrpcDialOpts) (credentials.PerRPCCredentials, error) {
	if d := authDialers[o.AuthType]; d.perRPCCredentials != nil {
		return d.perRPCCredentials(o)
	}

	if o.TokenSource == nil {
		return nil, nil
	}

	return tokenSourceCreds{
		ts:         o.TokenSource,
		requireTLS: !o.DisableTLS,
	}, nil
}

// GrpcDialHealthy is like grpc.Dial but returns error on an unhealthy connection
func GrpcDialHealthy(o *GrpcDialOpts) (*grpc.ClientConn, error) {
	byteCounter := &ByteCounter{o.BytesStatHandler}

	opts := []grpc.DialOption{
		grpc.WithChainUnaryInterceptor(
			clientMetaInterceptor(o.ServiceName, o.ClientVersion, o.ServerMinVersion),
			retryInternalErrorInterceptor(transientRetryMaxAttempts, transientRetryInitialBackoff),
		),
		grpc.WithStreamInterceptor(clientMetaStreamInterceptor(o.ServiceName, o.ClientVersion, o.ServerMinVersion)),
		grpc.WithStatsHandler(byteCounter),
		grpc.WithInitialWindowSize(4 * 1024 * 1024),
		grpc.WithInitialConnWindowSize(4 * 1024 * 1024),
		grpc.WithWriteBufferSize(64 * 1024),
		grpc.WithReadBufferSize(64 * 1024),
	}

	opts = append(opts, authDialers[o.AuthType].dialOptions...)

	if o.RetryPolicy != "" {
		opts = append(opts, grpc.WithDefaultServiceConfig(o.RetryPolicy))
	}

	creds, err := buildTransportCredentials(o)
	if err != nil {
		return nil, err
	}
	opts = append(opts, grpc.WithTransportCredentials(creds))

	perRPCCreds, err := buildPerRPCCredentials(o)
	if err != nil {
		return nil, err
	}
	if perRPCCreds != nil {
		opts = append(opts, grpc.WithPerRPCCredentials(perRPCCreds))
	}

	conn, err := grpc.NewClient(o.Address, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to dial address %s: %v", o.Address, err)
	}

	if !o.SkipHealthCheck {
		if err := HealthCheck(conn, o.ServiceName); err != nil {
			if err := conn.Close(); err != nil {
				log.Printf("Failed to close connection manager: %v", err)
			}
			return nil, fmt.Errorf("error during health check: %w", err)
		}
	}

	return conn, nil
}

func HealthCheck(conn *grpc.ClientConn, service string) error {
	cli := grpc_health_v1.NewHealthClient(conn)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := &grpc_health_v1.HealthCheckRequest{Service: service}
	result, err := cli.Check(ctx, req)

	if err != nil {
		return err
	}
	if result.Status != grpc_health_v1.HealthCheckResponse_SERVING {
		return fmt.Errorf("not healthy, status was %s", result.Status)
	}
	return nil
}

type BytesStatHandler interface {
	AddBytesSent(int64)
	AddBytesReceived(int64)
}

type ByteCounter struct {
	bs BytesStatHandler
}

func (b *ByteCounter) TagRPC(ctx context.Context, info *stats.RPCTagInfo) context.Context {
	return ctx
}

func (b *ByteCounter) HandleRPC(ctx context.Context, s stats.RPCStats) {
	switch st := s.(type) {
	case *stats.OutPayload:
		b.bs.AddBytesSent(int64(st.Length))
	case *stats.InPayload:
		b.bs.AddBytesReceived(int64(st.Length))
	}
}

func (b *ByteCounter) TagConn(ctx context.Context, info *stats.ConnTagInfo) context.Context {
	return ctx
}

func (b *ByteCounter) HandleConn(ctx context.Context, s stats.ConnStats) {}
