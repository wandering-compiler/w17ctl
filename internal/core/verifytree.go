package core

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	consolerpcpb "github.com/wandering-compiler/sdk/go/pb/consoleapi/rpc"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// TreeVerifier is a client that has the streamed verify: the compiler's own
// CodegenServiceClient, and the console's re-hosted Codegen client from the
// console regeneration that adds VerifyTree to its facade.
type TreeVerifier interface {
	VerifyTree(ctx context.Context, opts ...grpc.CallOption) (grpc.ClientStreamingClient[codegenpb.VerifyTreeRequest, codegenpb.VerifyTreeResult], error)
}

// consoleVerifyTreeMethod is VerifyTree on the console's re-hosted Codegen
// service, named from the generated client's own VerifyAcl so the service
// name is never typed twice. It is used while the console client w17ctl
// builds against predates VerifyTree: the console it talks to may already
// serve it, and a console that does not answers Unimplemented, which
// [VerifyTreeFallback] turns into the unary pair.
var consoleVerifyTreeMethod = strings.TrimSuffix(consolerpcpb.Codegen_VerifyAcl_FullMethodName, "VerifyAcl") + "VerifyTree"

var verifyTreeDesc = grpc.StreamDesc{StreamName: "VerifyTree", ClientStreams: true}

// VerifyTree runs VerifyAcl and VerifyEventbus in one streamed call: the
// header (go_module, which locks to check) first and alone, then the proto
// tree in [SendProtoChunks] chunks — codegen's framing, so no message is
// larger than a chunk and the size of a project is not bounded by the
// message cap of any hop. conn is the connection cl was built on: a client
// without VerifyTree of its own ([TreeVerifier]) calls the console's method
// on it, with the same dial options (transport, credential, DPoP, call
// recorder) as every other console call.
//
// The answer carries a VerifyResult for each lock asked for. An error the
// console answers is returned as it came; [VerifyTreeFallback] says whether
// the caller should verify with the unary pair instead.
func VerifyTree(ctx context.Context, cl CodegenConsole, conn grpc.ClientConnInterface, header *codegenpb.VerifyTreeRequest, files []*codegenpb.ProtoFile) (*codegenpb.VerifyTreeResult, error) {
	if len(header.GetFiles()) > 0 {
		return nil, errors.New("verify tree: the header carries no files — they follow it in chunks")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var stream grpc.ClientStreamingClient[codegenpb.VerifyTreeRequest, codegenpb.VerifyTreeResult]
	var err error
	if tv, ok := cl.(TreeVerifier); ok {
		stream, err = tv.VerifyTree(ctx)
	} else {
		var cs grpc.ClientStream
		cs, err = conn.NewStream(ctx, &verifyTreeDesc, consoleVerifyTreeMethod)
		if err == nil {
			stream = &grpc.GenericClientStream[codegenpb.VerifyTreeRequest, codegenpb.VerifyTreeResult]{ClientStream: cs}
		}
	}
	if err != nil {
		return nil, err
	}
	// A server that ends the call early (Unimplemented, a refusal) makes Send
	// answer io.EOF; the reason is the stream's status, read by CloseAndRecv.
	send := func(m *codegenpb.VerifyTreeRequest) error {
		if serr := stream.Send(m); serr != nil {
			if errors.Is(serr, io.EOF) {
				if _, rerr := stream.CloseAndRecv(); rerr != nil {
					return rerr
				}
			}
			return serr
		}
		return nil
	}
	if err := send(header); err != nil {
		return nil, err
	}
	if err := SendProtoChunks(files, func(b []*codegenpb.ProtoFile) *codegenpb.VerifyTreeRequest {
		return &codegenpb.VerifyTreeRequest{Files: b}
	}, send); err != nil {
		return nil, err
	}
	res, err := stream.CloseAndRecv()
	if err != nil {
		return nil, err
	}
	if header.GetAcl() && res.GetAcl() == nil {
		return nil, fmt.Errorf("verify tree: the console answered no ACL result although it was asked for one")
	}
	if header.GetEventbus() && res.GetEventbus() == nil {
		return nil, fmt.Errorf("verify tree: the console answered no eventbus result although it was asked for one")
	}
	return res, nil
}

// VerifyTreeFallback reports whether err, from [VerifyTree], means this
// console cannot take the streamed verify and the caller verifies with
// VerifyAcl / VerifyEventbus instead:
//
//   - Unimplemented — a console from before VerifyTree (its facade does not
//     serve it);
//   - PermissionDenied — a role written before VerifyTree existed grants the
//     unary pair and not it.
//
// Neither weakens a check: the unary calls recompute the same locks with
// the same code server-side and are authorized on their own. Any other
// error (a drift is never one — it is ok=false) is the answer.
func VerifyTreeFallback(err error) bool {
	switch status.Code(err) {
	case codes.Unimplemented, codes.PermissionDenied:
		return true
	}
	return false
}
