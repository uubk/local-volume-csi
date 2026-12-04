// SPDX-License-Identifier: Apache-2.0

package csi

import (
	"context"

	csispec "github.com/container-storage-interface/spec/lib/go/csi"
	"github.com/go-logr/logr"
	"google.golang.org/grpc"
	"google.golang.org/grpc/status"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Server serves the CSI gRPC endpoint.
type Server struct {
	Endpoint   string
	Identity   csispec.IdentityServer
	Controller csispec.ControllerServer
	Node       csispec.NodeServer
}

// NeedLeaderElection reports false: every replica must serve its own
// socket.
func (s *Server) NeedLeaderElection() bool { return false }

// Start serves until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	logger := log.FromContext(ctx).WithName("csi-server")

	lis, err := Listen(s.Endpoint)
	if err != nil {
		return err
	}

	srv := grpc.NewServer(grpc.ChainUnaryInterceptor(logCalls(logger)))
	if s.Identity != nil {
		csispec.RegisterIdentityServer(srv, s.Identity)
	}
	if s.Controller != nil {
		csispec.RegisterControllerServer(srv, s.Controller)
	}
	if s.Node != nil {
		csispec.RegisterNodeServer(srv, s.Node)
	}

	// GracefulStop rather than Stop: an in-flight CreateVolume that is
	// waiting on the node agent should be allowed to finish or to return
	// DeadlineExceeded on its own terms, rather than having its
	// connection torn out from under the sidecar (in-flight
	// work is interrupted and resumed, never drained, but there is no
	// reason to interrupt it harder than necessary).
	stopped := make(chan struct{})
	go func() {
		<-ctx.Done()
		srv.GracefulStop()
		close(stopped)
	}()

	logger.Info("serving CSI", "endpoint", s.Endpoint)
	if err := srv.Serve(lis); err != nil {
		return err
	}
	<-stopped
	return nil
}

// logCalls records every RPC and its gRPC status.
func logCalls(logger logr.Logger) grpc.UnaryServerInterceptor {
	return func(
		ctx context.Context,
		req any,
		info *grpc.UnaryServerInfo,
		handler grpc.UnaryHandler,
	) (any, error) {
		resp, err := handler(ctx, req)
		if err != nil {
			logger.Info("CSI call failed",
				"method", info.FullMethod,
				"code", status.Code(err).String(),
				"error", err)
			return resp, err
		}
		logger.V(1).Info("CSI call served", "method", info.FullMethod)
		return resp, nil
	}
}
