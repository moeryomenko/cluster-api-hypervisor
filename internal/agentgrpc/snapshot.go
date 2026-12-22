package agentgrpc

import (
	"context"
	"errors"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	agentv1 "github.com/moeryomenko/cluster-api-hypervisor/api/agent/v1"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/inventory"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/agent/snapshotfence"
	"github.com/moeryomenko/cluster-api-hypervisor/internal/hostagent"
)

const snapshotTimeout = 2 * time.Minute

type SnapshotService struct {
	Fence     *snapshotfence.Fence
	Inventory func(context.Context, string, string) (inventory.DiskInventory, error)
	Adopt     func(context.Context, string, string, []inventory.SnapshotDiskImport) error
	Resume    func(context.Context, snapshotfence.Request, []snapshotfence.Unit) error
}

// SnapshotWriterInterceptor defaults to writer admission, including methods
// added in the future. The four fence handlers acquire their own guard.
func SnapshotWriterInterceptor(fence *snapshotfence.Fence) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		switch info.FullMethod {
		case agentv1.HostAgent_Health_FullMethodName, agentv1.HostAgent_GetVM_FullMethodName,
			agentv1.HostAgent_Diagnostics_FullMethodName, agentv1.HostAgent_GetSnapshotFenceStatus_FullMethodName,
			agentv1.HostAgent_AcquireSnapshotFence_FullMethodName, agentv1.HostAgent_GetSnapshotInventory_FullMethodName,
			agentv1.HostAgent_ReleaseSnapshotFence_FullMethodName, agentv1.HostAgent_AdoptSnapshotDisks_FullMethodName,
			agentv1.HostAgent_ResumeSnapshotVMs_FullMethodName:
			return handler(ctx, req)
		}

		release, err := fence.EnterWriter(ctx)
		if err != nil {
			return nil, snapshotRPCError(err)
		}
		defer release()

		return handler(ctx, req)
	}
}

func (s *Server) GetSnapshotFenceStatus(
	ctx context.Context,
	in *agentv1.HealthRequest,
) (*agentv1.SnapshotFenceStatus, error) {
	if err := s.snapshotReady(in.GetProtocolMajor()); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()

	current, err := s.Snapshot.Fence.Status(ctx)
	if err != nil {
		return nil, snapshotRPCError(err)
	}

	return &agentv1.SnapshotFenceStatus{Generation: current.Generation, Phase: snapshotPhase(current.Phase)}, nil
}

func (s *Server) AcquireSnapshotFence(
	ctx context.Context,
	in *agentv1.SnapshotFenceRequest,
) (*agentv1.Empty, error) {
	if err := s.snapshotReady(in.GetProtocolMajor()); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()

	if err := s.Snapshot.Fence.Acquire(ctx, snapshotRequest(in)); err != nil {
		return nil, snapshotRPCError(err)
	}

	return &agentv1.Empty{}, nil
}

func (s *Server) GetSnapshotInventory(
	ctx context.Context,
	in *agentv1.SnapshotFenceRequest,
) (*agentv1.SnapshotInventory, error) {
	if err := s.snapshotReady(in.GetProtocolMajor()); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()

	var result inventory.DiskInventory

	err := s.Snapshot.Fence.WithHeld(ctx, snapshotRequest(in), func(ctx context.Context) error {
		var err error

		result, err = s.Snapshot.Inventory(ctx, in.GetInstallationId(), in.GetNodeId())

		return err
	})
	if err != nil {
		return nil, snapshotRPCError(err)
	}

	disks := make([]*agentv1.SnapshotDisk, 0, len(result.Disks))
	for _, d := range result.Disks {
		disks = append(disks, &agentv1.SnapshotDisk{
			Owner: &agentv1.Owner{InstallationId: d.InstallationID, NodeId: d.NodeID, Uid: d.OwnerUID},
			Path:  d.Path, Root: d.Kind == "root", Attached: d.Attached,
		})
	}

	return &agentv1.SnapshotInventory{Disks: disks}, nil
}

func (s *Server) ReleaseSnapshotFence(
	ctx context.Context,
	in *agentv1.SnapshotFenceRequest,
) (*agentv1.Empty, error) {
	if err := s.snapshotReady(in.GetProtocolMajor()); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()

	if err := s.Snapshot.Fence.Release(ctx, snapshotRequest(in)); err != nil {
		return nil, snapshotRPCError(err)
	}

	return &agentv1.Empty{}, nil
}

func (s *Server) AdoptSnapshotDisks(
	ctx context.Context,
	in *agentv1.AdoptSnapshotDisksRequest,
) (*agentv1.Empty, error) {
	fence := in.GetFence()
	if err := s.snapshotReady(fence.GetProtocolMajor()); err != nil {
		return nil, err
	}

	if s.Snapshot.Adopt == nil {
		return nil, status.Error(codes.Unavailable, "snapshot disk import is not configured")
	}

	request := snapshotRequest(fence)

	disks := make([]inventory.SnapshotDiskImport, 0, len(in.GetDisks()))
	for _, disk := range in.GetDisks() {
		disks = append(disks, inventory.SnapshotDiskImport{
			OwnerUID: disk.GetOwnerUid(), Path: disk.GetPath(), SHA256: disk.GetSha256(), Root: disk.GetRoot(),
		})
	}

	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()

	err := s.Snapshot.Fence.WithHeld(ctx, request, func(ctx context.Context) error {
		return s.Snapshot.Adopt(ctx, request.InstallationID, request.NodeID, disks)
	})
	if err != nil {
		return nil, snapshotRPCError(err)
	}

	return &agentv1.Empty{}, nil
}

func (s *Server) ResumeSnapshotVMs(
	ctx context.Context,
	in *agentv1.SnapshotFenceRequest,
) (*agentv1.Empty, error) {
	if err := s.snapshotReady(in.GetProtocolMajor()); err != nil {
		return nil, err
	}

	if s.Snapshot.Resume == nil {
		return nil, status.Error(codes.Unavailable, "snapshot resume is not configured")
	}

	ctx, cancel := context.WithTimeout(ctx, snapshotTimeout)
	defer cancel()

	if err := s.Snapshot.Fence.Resume(ctx, snapshotRequest(in), s.Snapshot.Resume); err != nil {
		return nil, snapshotRPCError(err)
	}

	return &agentv1.Empty{}, nil
}

func (s *Server) snapshotReady(protocol uint32) error {
	if protocol != hostagent.ProtocolMajor {
		return status.Error(codes.FailedPrecondition, hostagent.ErrProtocol.Error())
	}

	if s.Snapshot.Fence == nil || s.Snapshot.Inventory == nil {
		return status.Error(codes.Unavailable, "snapshot fence is not configured")
	}

	return nil
}

func snapshotRequest(req *agentv1.SnapshotFenceRequest) snapshotfence.Request {
	return snapshotfence.Request{
		Scope: snapshotfence.Scope{InstallationID: req.GetInstallationId(), NodeID: req.GetNodeId()},
		Token: req.GetToken(), Generation: req.GetGeneration(),
	}
}

func snapshotPhase(phase snapshotfence.Phase) agentv1.SnapshotFencePhase {
	switch phase {
	case snapshotfence.Acquiring:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_ACQUIRING
	case snapshotfence.Held:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_HELD
	case snapshotfence.Releasing:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_RELEASING
	case snapshotfence.Released:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_RELEASED
	case snapshotfence.Resuming:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_RESUMING
	default:
		return agentv1.SnapshotFencePhase_SNAPSHOT_FENCE_PHASE_UNSPECIFIED
	}
}

func snapshotRPCError(err error) error {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return status.FromContextError(err).Err()
	case errors.Is(err, snapshotfence.ErrInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, snapshotfence.ErrBusy):
		return status.Error(codes.Unavailable, err.Error())
	default:
		return status.Error(codes.FailedPrecondition, err.Error())
	}
}
