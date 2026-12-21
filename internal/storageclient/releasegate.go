package storageclient

import (
	"context"

	"google.golang.org/grpc"

	deploypb "github.com/wandering-compiler/sdk/go/pb/consoleapi/deploy"
)

// ReleaseGateClient is the console's deploy compat gate
// (w17lock.console.rpc.ReleaseGate; decision
// environments-as-tiers-on-shared-servers §4): Check before a deploy, Record
// once it is live.
type ReleaseGateClient interface {
	Check(ctx context.Context, in *deploypb.ReleaseCheckReq, opts ...grpc.CallOption) (*deploypb.ReleaseCheckResp, error)
	Record(ctx context.Context, in *deploypb.ReleaseRecordReq, opts ...grpc.CallOption) (*deploypb.ReleaseRecordResp, error)
}

// The method names on the console's gRPC surface. Written here, not
// generated: the client stub comes from console-app's committed lock rpc
// proto, which carries the service from the console release that serves it.
const (
	releaseGateCheck  = "/w17lock.console.rpc.ReleaseGate/Check"
	releaseGateRecord = "/w17lock.console.rpc.ReleaseGate/Record"
)

type releaseGateClient struct{ cc grpc.ClientConnInterface }

// NewReleaseGateClient is the gate over a console connection.
func NewReleaseGateClient(cc grpc.ClientConnInterface) ReleaseGateClient {
	return releaseGateClient{cc}
}

func (c releaseGateClient) Check(ctx context.Context, in *deploypb.ReleaseCheckReq, opts ...grpc.CallOption) (*deploypb.ReleaseCheckResp, error) {
	out := new(deploypb.ReleaseCheckResp)
	if err := c.cc.Invoke(ctx, releaseGateCheck, in, out, opts...); err != nil {
		return nil, err
	}
	return out, nil
}

func (c releaseGateClient) Record(ctx context.Context, in *deploypb.ReleaseRecordReq, opts ...grpc.CallOption) (*deploypb.ReleaseRecordResp, error) {
	out := new(deploypb.ReleaseRecordResp)
	if err := c.cc.Invoke(ctx, releaseGateRecord, in, out, opts...); err != nil {
		return nil, err
	}
	return out, nil
}
