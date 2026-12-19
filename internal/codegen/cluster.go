package codegen

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"golang.org/x/mod/semver"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/scaffold"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// A codegen run on the cluster: the console PLACES the run and signs the lock, a codegen worker behind a
// relay RUNS it. Two connections, two phases:
//
//  1. PlaceGenerate{start} on the console → while `queued`, PlaceGenerate{poll}
//     every `retry_after_ms` → `granted{address, cert_fingerprint, ticket}`.
//  2. DialWorker(address, fingerprint, ticket) → the GenerateProject stream,
//     unchanged from when it ran on the console, carrying the console-signed
//     lock as `lock_yaml`.
//
// A failure is classified, never blindly retried: an answer about the INPUT or
// the CALLER is final; a refusal from the cluster (no worker, a ticket that
// cannot be redeemed, a draining relay, a full worker) is answered with a new
// placement; a connection lost mid-run is answered with ONE new placement by
// default (--retries). Nothing is retried after a clean end of the stream.

// ClusterErrorDomain is the google.rpc.ErrorInfo domain the relay and the
// worker put on a refusal that a new placement can cure.
const ClusterErrorDomain = "cluster.w17"

// placeAgainReasons are the ErrorInfo reasons (domain ClusterErrorDomain) that
// mean "this placement cannot run; another one may". Any other reason in the
// domain is final — an unknown reason is not evidence that retrying helps.
var placeAgainReasons = map[string]bool{
	"NO_WORKER":             true,
	"TICKET_NOT_REDEEMABLE": true,
	"RELAY_DRAINING":        true,
	"WORKER_LOST":           true,
	"ADMISSION_FULL":        true,
	"ADMISSION_TIMEOUT":     true,
	// The compiler's upload window passed before the upload finished (a
	// client that stalled — a laptop asleep mid-upload): the run never
	// started, and the refusal says to retry once the upload can be prompt.
	// Bounded like every placement (placeAttempts).
	"INPUT_TOO_SLOW": true,
	// The console's answer to a poll on a placement that lapsed (abandoned,
	// cancelled, the relay restarted) or that it holds for nobody else.
	"RESERVATION_UNKNOWN": true,
	// The pool had no relay that could take it — a relay restarting comes
	// back; one that does not is an operator's problem, reported after the
	// last attempt.
	"NO_RELAY": true,
	// The relay refused the call for naming another engine than its
	// reservation (the w17-cluster-engine header). The console's resolution
	// is binding; a fresh placement carries a fresh pair.
	"ENGINE_MISMATCH": true,
	// A queued reservation for an engine no attached worker carries any more
	// — the fleet rolled its window while the run waited. A fresh placement
	// binds an engine the fleet does carry. (The worker's own refusal of an
	// engine it does not carry travels in WorkerErrorDomain, below.)
	"ENGINE_NOT_CARRIED": true,
}

// WorkerErrorDomain is the google.rpc.ErrorInfo domain a codegen worker's
// shell puts on a run its engine lost. Not ClusterErrorDomain on purpose: a
// w17ctl released before it treats an unknown reason in that domain as
// final, while one in an unknown domain falls through to the status code
// (Unavailable: a lost run, run again) — the same answer this client gives.
const WorkerErrorDomain = "codegen-worker.w17"

// lostReasons are ErrorInfo reasons (domain WorkerErrorDomain) that mean the
// run was lost mid-stream for a cause a fresh run may not repeat: they are
// answered like a lost connection — run again --retries times — not placed
// again as often as a refusal.
var lostReasons = map[string]bool{
	// The worker's engine was killed for memory during the run. The same
	// input may be killed again, so once, not five times.
	"ENGINE_OUT_OF_MEMORY": true,
}

// oomBystanderLines is the upload, in proto lines, under which a run killed
// with its engine for memory is taken for a bystander rather than the cause.
//
// The shell names EVERY run on an engine the kernel killed
// ENGINE_OUT_OF_MEMORY: the engine is dead, and which of its runs grew is not
// known. A small run beside a large one then spent its single re-run, and if
// it landed beside the large one again it failed for good, told that IT had
// run out of memory. A run this small is placed again up to
// oomBystanderPlacements times; a larger one is still run again --retries
// times, since the same input may be killed again. 50k uploaded lines is about
// 300 MiB at the console's cost model — a fraction of any worker's budget,
// and nearly twice the largest example project this repository generates.
const oomBystanderLines = 50_000

// oomBystanderPlacements bounds the re-placements of a run taken for a
// bystander. Lines are the client's measure; the engine's cost is per line,
// so a tree of few, very long lines is small here and large there. If such a
// run IS what filled the engine, each re-placement kills the engine again,
// with every run beside it — so twice more (three runs in all), not as often
// as a refused placement.
const oomBystanderPlacements = 2

// isEngineOutOfMemory is whether err is a run lost with its engine to the
// kernel's OOM killer.
func isEngineOutOfMemory(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetDomain() == WorkerErrorDomain && info.GetReason() == "ENGINE_OUT_OF_MEMORY" {
			return true
		}
	}
	return false
}

// workerPlaceAgainReasons are ErrorInfo reasons (domain WorkerErrorDomain)
// that mean the worker reached cannot run this placement and another one can:
// answered with a new placement, like placeAgainReasons.
var workerPlaceAgainReasons = map[string]bool{
	// The shell does not carry the engine the placement was bound to (the
	// w17-cluster-engine header) — a relay before engines sent the run to it.
	"ENGINE_NOT_CARRIED": true,
}

// CodegenVersionErrorDomain is the ErrorInfo domain of the console refusing a
// project's codegen_version at placement. Every reason in it is final.
const CodegenVersionErrorDomain = "codegen-version.w17"

// SupportedStreamProtocols are the generating-stream protocols this client
// speaks, declared in the codegen handshake. A console whose engine for the
// project speaks none of them refuses before placing.
var SupportedStreamProtocols = []int32{1}

// EngineHeader names the codegen engine a run was placed for
// (CodegenEnvelope.engine_version). The relay holds the call to its
// reservation's engine, and the worker's shell routes on it.
const EngineHeader = "w17-cluster-engine"

// DefaultRetries is how many times a run that lost its connection mid-stream
// is placed and run again. One: a lost relay or worker is usually a deploy or
// a crash, and one fresh placement lands on a healthy one; a second loss in a
// row is a pattern worth reporting rather than hiding.
const DefaultRetries = 1

// The tunables of the cluster flow, package vars so tests can shrink the waits
// and observe them.
var (
	// placeAttempts bounds the placements a run may fail before it gives up
	// (refusals from the cluster, an unreachable console).
	placeAttempts = 5
	// placeBackoff is the wait before the 2nd, 3rd, ... placement; the last
	// entry repeats. Jittered by jitterFn.
	placeBackoff = []time.Duration{1 * time.Second, 2 * time.Second, 4 * time.Second}
	// placeCallTimeout is the deadline of ONE PlaceGenerate call (start or
	// poll). The queue wait itself is not bounded here: the relay abandons a
	// reservation nobody polls, and polling is what keeps it alive.
	placeCallTimeout = 30 * time.Second
	// streamAttemptTimeout is the deadline of ONE GenerateProject stream on a
	// worker — header, upload, the whole server-side pipeline, the download.
	// Per attempt: a re-run gets a fresh window rather than the remainder of
	// one the lost run spent.
	streamAttemptTimeout = 600 * time.Second
	// streamPerLine is added to streamAttemptTimeout per uploaded proto line:
	// a worker runs on ONE core, and a large project takes minutes there —
	// 744 s measured at 206 662 lines. 7 ms a line gives that run ~2.7x headroom; see attemptDeadline.
	streamPerLine = 7 * time.Millisecond
	// queueTimeout bounds how long a run waits in the queue for a worker.
	// Long enough for a busy pool and most deploys (a worker drains its run
	// before the new one starts; a run may last up to 45 min, most take
	// minutes); short enough that a pool with no worker at all fails a CI job
	// instead of hanging it.
	queueTimeout = 30 * time.Minute
	// maxPollBlips is how many bare Unavailable polls in a row keep the place.
	maxPollBlips = 3
	// defaultPollAfter is used when a `queued` answer names no retry_after_ms.
	defaultPollAfter = 1 * time.Second

	sleepFn  = time.Sleep
	jitterFn = func(d time.Duration) time.Duration {
		// ±25 %, so a fleet of pipelines refused together does not come back
		// together.
		if d <= 0 {
			return d
		}
		return d*3/4 + time.Duration(rand.Int64N(int64(d)/2+1)) //nolint:gosec // G404: backoff jitter, not a secret.
	}
)

// failClass is what a failure calls for.
type failClass int

const (
	// failFatal — report and stop: the input, the caller or the protocol.
	failFatal failClass = iota
	// failPlaceAgain — the cluster refused this placement; place again.
	failPlaceAgain
	// failLost — the connection was lost; run again on a new placement.
	failLost
)

// classifyFailure names what an error calls for and a cause the messages use.
func classifyFailure(err error) (failClass, string) {
	if errors.Is(err, context.DeadlineExceeded) {
		return failFatal, "deadline exceeded"
	}
	st, ok := status.FromError(err)
	if !ok {
		// Not a gRPC status: produced by this client (a placement missing its
		// address or fingerprint), so nothing a retry would change.
		return failFatal, "refused by the client"
	}
	if core.IsWorkerPinRefusal(err) {
		// A certificate other than the pinned one is an identity failure, not
		// a network one, however gRPC codes it. Never retried: the next
		// placement would name the same relay.
		return failFatal, "relay certificate does not match the console's pin"
	}
	for _, d := range st.Details() {
		switch dd := d.(type) {
		case *codegenpb.CodegenError:
			return failFatal, "rejected by the compiler"
		case *errdetails.ErrorInfo:
			if dd.GetDomain() == WorkerErrorDomain && lostReasons[dd.GetReason()] {
				return failLost, "the run was lost (" + dd.GetReason() + ")"
			}
			if dd.GetDomain() == WorkerErrorDomain && workerPlaceAgainReasons[dd.GetReason()] {
				return failPlaceAgain, "the worker refused the placement (" + dd.GetReason() + ")"
			}
			if dd.GetDomain() == CodegenVersionErrorDomain {
				// The console will not generate this project's codegen_version
				// (out of the window, ahead of it, an RC not opted in, a client
				// that cannot speak the engine). The message says what to do.
				return failFatal, "the console refused the codegen version (" + dd.GetReason() + ")"
			}
			if dd.GetDomain() == ClusterErrorDomain {
				if placeAgainReasons[dd.GetReason()] {
					return failPlaceAgain, "the cluster refused the placement (" + dd.GetReason() + ")"
				}
				return failFatal, "the cluster refused the run (" + dd.GetReason() + ")"
			}
		}
	}
	switch st.Code() {
	case codes.Unavailable:
		return failLost, "connection lost"
	case codes.DeadlineExceeded:
		return failFatal, "deadline exceeded"
	case codes.Unauthenticated, codes.PermissionDenied:
		return failFatal, "not authorised"
	case codes.InvalidArgument, codes.FailedPrecondition, codes.OutOfRange:
		return failFatal, "the input was refused"
	case codes.ResourceExhausted:
		// A bare ResourceExhausted is the size cap (max_lines): the same input
		// is refused by every worker. A full worker says ADMISSION_FULL above.
		return failFatal, "the input is larger than the cluster admits"
	}
	return failFatal, strings.ToLower(st.Code().String())
}

// clusterRun is one `w17ctl codegen` run's cluster half.
type clusterRun struct {
	placer core.Placer
	// lock is the lock as read from disk: PlaceGenerateStart.lock and
	// GenerateProjectRequest.lock.
	lock []byte
	// protoLines is the uploaded proto size the console admits against.
	protoLines int64
	// header is the stream's first message, minus the two lock fields each
	// attempt fills in.
	header          *codegenpb.GenerateProjectRequest
	files, genFiles []*codegenpb.ProtoFile
	// retries is how many times a run that lost its connection is run again.
	retries int
	out     io.Writer
	// root is the project root: a SignRequest's prior lock is read from it.
	root string
	// codegenVersion is the lock's codegen_version (DescribeLock), sent typed
	// in the handshake.
	codegenVersion string
	// sdkVersion is the sdk/go version the project builds against
	// (buildSdkVersion), sent in the handshake's metadata so the console's
	// SDK advisory reaches a lock that pins none.
	sdkVersion string
	// uploadPo forces the old catalog mode — header.existing_po uploaded, the
	// engine merges and bakes — whatever engine the run is bound to. Set when
	// an engine was asked for the client-merges mode and did not confirm it.
	uploadPo bool
	// priorIndex makes the run partial (index.go): the engine regenerates
	// only the areas the change touches.
	priorIndex *codegenpb.CodegenIndex
	// omit are the inputs sent by name and hash alone (omittable), keyed by
	// the index's names; nil sends every input whole.
	omit map[string][]byte
}

// clusterResult is a run's buffered output plus what the placement handed back.
type clusterResult struct {
	writes   []*codegenpb.GeneratedFile
	deletes  []string
	warnings []string
	sdkReqs  []*codegenpb.SdkRequirement
	// signs are files the worker could not sign; signAll turns each into a
	// write the console signed, or fails the run.
	signs []*codegenpb.SignRequest
	// signedLock is the console-signed lock of the placement that ran — the
	// bytes `w17/lock.yaml` gets.
	signedLock []byte
	// placementWarnings came back with the placement (an org stamp refreshed).
	placementWarnings []string
	// clientMergesPo: the engine confirmed the client-merges mode
	// (GeneratedOp.catalog_mode), so the writes carry `.po` scaffolds marked
	// po_merge and catalog placeholders marked catalog_bake, which
	// mergeAndBakeCatalogs resolves before anything is written.
	clientMergesPo bool
	// index is the run's dependency index (index.go), when the engine sent one.
	index *codegenpb.CodegenIndex
}

// lockPath is where the console-signed lock lands.
const lockPath = "w17/lock.yaml"

// deployGitignore is the ignore file the console writes into deploy/: every
// file it generated there.
const deployGitignore = "deploy/.gitignore"

// run places and runs until a clean stream end or a final failure. On failure
// the returned result (possibly nil) carries the warnings that arrived before
// it, so the caller can print them ahead of the error.
func (r *clusterRun) run() (*clusterResult, error) {
	res, err := r.runOnce()
	if len(r.omit) > 0 && missingInputs(err) {
		// The engine that ran it does not have every input left out: one on
		// another worker, or after a restart. It is run again with all of
		// them.
		r.omit = nil
		res, err = r.runOnce()
	}
	if errors.Is(err, errCatalogModeUnconfirmed) && !r.uploadPo {
		// The engine ignored client_merges_po: one from before it, behind a
		// console that named no version. It is run again the old way — the
		// catalogs uploaded — and nothing of the first run is kept.
		fmt.Fprintln(r.out, "codegen: the codegen engine merges the translation catalogs itself — running again with them uploaded")
		r.uploadPo = true
		return r.runOnce()
	}
	return res, err
}

func (r *clusterRun) runOnce() (*clusterResult, error) {
	var res *clusterResult
	start := &codegenpb.PlaceGenerateStart{Lock: r.lock, ProtoLines: r.protoLines, Op: codegenpb.PlacementOp_PLACEMENT_OP_GENERATE_PROJECT,
		CodegenVersion: r.codegenVersion}
	if r.sdkVersion != "" {
		start.Metadata = map[string]string{MetadataSdkVersion: r.sdkVersion}
	}
	err := placeAndRun(r.placer, start, true, r.retries, r.out, attemptDeadline(r.protoLines),
		func(g *codegenpb.PlaceGenerateGranted, signed []byte, placeWarnings []string, engine string) error {
			var err error
			res, err = r.stream(g, signed, engine)
			if err != nil {
				return err
			}
			if err := r.signAll(res); err != nil {
				return finalError{err}
			}
			res.signedLock = signed
			res.placementWarnings = placeWarnings
			return nil
		})
	return res, err
}

// finalError is an attempt's failure that is not the worker's: returned as is,
// never retried or re-classified (a refused ACL-lock signature, say).
type finalError struct{ error }

func (e finalError) Unwrap() error { return e.error }

// placeAndRun is the cluster half every generating command shares: place the
// run (polling the queue), run it on the granted worker, and on failure follow
// one set of rules — a placement the pool refused for a reason that may pass is
// placed again (up to placeAttempts, backing off); a worker lost mid-run is
// run again on a new placement (up to `retries`); anything else is final.
//
// `needSigned` is whether the placement must come back with a console-signed
// lock (a project run): a grant without one is refused rather than run.
// `attempt` runs once per placement; `deadline` only names the window in a
// timed-out run's error.
//
// Every placement carries the handshake: this client's version and the
// stream protocols it speaks. The console answers with the engine the run is bound to — `attempt`
// gets it, to name it on the stream — and with notices, printed once.
func placeAndRun(placer core.Placer, start *codegenpb.PlaceGenerateStart, needSigned bool, retries int, out io.Writer,
	deadline time.Duration, attempt func(g *codegenpb.PlaceGenerateGranted, signed []byte, placeWarnings []string, engine string) error) error {
	start.W17CtlVersion = core.VersionString()
	start.SupportedStreamProtocols = SupportedStreamProtocols
	placeFailures, reruns, oomPlacements := 0, 0, 0
	told := false
	for {
		granted, signed, placeWarnings, envelope, err := place(placer, start, needSigned, out)
		if err == nil && !told {
			printEnvelope(out, envelope)
			told = true
		}
		if err != nil {
			class, cause := classifyFailure(err)
			if class == failLost {
				// Losing the CONSOLE during placement runs nothing; it is a
				// placement that did not happen.
				class, cause = failPlaceAgain, "the console is unreachable"
			}
			if class == failFatal {
				return fatalPlacementError(cause, err)
			}
			placeFailures++
			if placeFailures >= placeAttempts {
				return fmt.Errorf("codegen: %s; gave up after %d placement attempt(s): %w", cause, placeFailures, err)
			}
			wait := jitterFn(backoffFor(placeFailures))
			fmt.Fprintf(out, "codegen: %s — placing the run again in %s (attempt %d of %d)\n",
				cause, wait.Round(100*time.Millisecond), placeFailures+1, placeAttempts)
			sleepFn(wait)
			continue
		}

		err = attempt(granted, signed, placeWarnings, boundEngine(envelope))
		if err == nil {
			return nil
		}
		var final finalError
		if errors.As(err, &final) {
			return withOlderEngineHint(envelope, final.error)
		}
		class, cause := classifyFailure(err)
		if class == failLost && start.GetProtoLines() < oomBystanderLines && isEngineOutOfMemory(err) {
			if oomPlacements >= oomBystanderPlacements {
				return fmt.Errorf("codegen: the worker's engine ran out of memory with this run on it %d times in a row; gave up: %w",
					oomPlacements+1, err)
			}
			oomPlacements++
			class, cause = failPlaceAgain, "the worker's engine ran out of memory with this run on it, and a run this small is not what filled it"
		}
		switch class {
		case failPlaceAgain:
			placeFailures++
			if placeFailures >= placeAttempts {
				return fmt.Errorf("codegen: %s; gave up after %d placement attempt(s): %w", cause, placeFailures, err)
			}
			wait := jitterFn(backoffFor(placeFailures))
			fmt.Fprintf(out, "codegen: %s — placing the run again in %s (attempt %d of %d)\n",
				cause, wait.Round(100*time.Millisecond), placeFailures+1, placeAttempts)
			sleepFn(wait)
		case failLost:
			if reruns >= retries {
				return fmt.Errorf("codegen: %s to the codegen worker mid-run; gave up after %d re-run(s) (--retries %d): %w",
					cause, reruns, retries, err)
			}
			reruns++
			fmt.Fprintf(out, "codegen: %s to the codegen worker mid-run — running again on a new placement (re-run %d of %d)\n",
				cause, reruns, retries)
		default:
			return withOlderEngineHint(envelope, fatalStreamError(cause, err, deadline))
		}
	}
}

// RunOnWorker runs one generating RPC other than GenerateProject on a codegen
// worker: GenerateClient (`target client generate`) and GeneratePluginPb
// (`plugin gen-pb`). The console serves neither — it only places them.
//
// It places `start` (polling the queue), dials the granted worker exactly as
// `codegen` does (the relay's certificate pinned, the one-time ticket), and
// calls `run` with that worker and the lock the console signed at placement
// (nil for a plugin-pb run, which has no project). The retry rules are
// GenerateProject's (placeAndRun), with one re-run after a lost worker.
//
// `run` streams and writes. An error it returns that is not a gRPC status —
// a file it could not write — is this machine's, reported as is and never
// retried.
func RunOnWorker(placer core.Placer, start *codegenpb.PlaceGenerateStart, out io.Writer,
	run func(ctx context.Context, worker codegenpb.CodegenServiceClient, signedLock []byte) error) error {
	needSigned := start.GetOp() != codegenpb.PlacementOp_PLACEMENT_OP_PLUGIN_PB
	deadline := attemptDeadline(start.GetProtoLines())
	warned := false
	return placeAndRun(placer, start, needSigned, 1, out, deadline,
		func(g *codegenpb.PlaceGenerateGranted, signed []byte, placeWarnings []string, engine string) error {
			// Once per command, not per placement: a re-run is placed again
			// and the console answers with the same warnings.
			if !warned {
				for _, w := range placeWarnings {
					fmt.Fprintf(out, "warning: %s\n", w)
				}
				warned = true
			}
			cl, conn, err := core.DialWorker(g.GetAddress(), g.GetCertFingerprint(), g.GetTicket())
			if err != nil {
				return err
			}
			defer func() { _ = conn.Close() }()
			ctx, cancel := context.WithTimeout(withEngine(context.WithValue(context.Background(), engineKey{}, engine), engine), deadline)
			defer cancel()
			err = run(ctx, cl, signed)
			if err == nil {
				return nil
			}
			if _, isStatus := status.FromError(err); !isStatus && !errors.Is(err, context.DeadlineExceeded) {
				return finalError{err}
			}
			if status.Code(err) == codes.Unimplemented {
				// A worker from before this RPC moved to the cluster serves
				// GenerateProject only. The client is newer than the pool —
				// the deploy that moves the RPC has not reached it yet.
				return finalError{fmt.Errorf("codegen: the codegen worker does not run this yet — the console and its pool are older than this w17ctl; "+
					"deploy the console first, or use the w17ctl release that matches it: %w", err)}
			}
			return err
		})
}

// errCatalogModeUnconfirmed is a run that asked the engine for the
// client-merges mode and was not answered with it. Nothing of the run is
// written; it runs again with the catalogs uploaded.
var errCatalogModeUnconfirmed = errors.New("the codegen engine did not confirm the client-merges catalog mode")

// clientMergesFrom is the first engine whose client merges and bakes the
// translation catalogs (GenerateProjectRequest.client_merges_po): its rc's
// included. The engines below it — the v0.1 and v0.2 lines the codegen window
// keeps — merge and bake on the console, from the catalogs uploaded.
const clientMergesFrom = "v0.3.0-0"

// clientMergesCatalogs decides, from the engine a run is bound to, whether
// the translation catalogs stay on this machine. An empty engine is a dev
// console that knows no version (boundEngine): it runs the branch's own
// engine, which knows the mode. A console from before the handshake names
// none either; its engine does not confirm, and the run is repeated the old
// way (errCatalogModeUnconfirmed).
func clientMergesCatalogs(engine string) bool {
	if engine == "" {
		return true
	}
	return semver.IsValid(engine) && semver.Compare(engine, clientMergesFrom) >= 0
}

type engineKey struct{}

// engineOf is the engine RunOnWorker bound the run to ("" when the console
// named none).
func engineOf(ctx context.Context) string {
	e, _ := ctx.Value(engineKey{}).(string)
	return e
}

// boundEngine is the engine a placement was bound to, or empty when the
// console named none (one from before the handshake) or is a dev console that
// knows no version.
func boundEngine(env *codegenpb.CodegenEnvelope) string {
	if e := env.GetEngineVersion(); e != "dev" {
		return e
	}
	return ""
}

// withEngine names the bound engine on the stream (EngineHeader): the relay
// holds the call to its reservation, and the worker routes on it.
func withEngine(ctx context.Context, engine string) context.Context {
	if engine == "" {
		return ctx
	}
	return metadata.AppendToOutgoingContext(ctx, EngineHeader, engine)
}

// withOlderEngineHint adds the way forward to a run that failed on an engine
// older than the newest the console carries: a project moved back to v0.1
// (or never pinned) that uses something only a newer minor knows is refused by
// the older engine's own diagnostics, which do not say that the engine is the
// cause.
func withOlderEngineHint(env *codegenpb.CodegenEnvelope, err error) error {
	if err == nil || !env.GetUpdateAvailable() || env.GetSupersededBy() == "" {
		return err
	}
	return fmt.Errorf("%w\n  note: this project generates with engine %s, older than the newest this console carries (%s). If it uses something only %s knows, that is the cause — `w17ctl codegen-version %s` moves it forward",
		err, env.GetEngineVersion(), env.GetSupersededBy(), env.GetSupersededBy(), env.GetSupersededBy())
}

// printEnvelope says what the console said about the engine: its notices,
// whatever their kind — a kind this client does not know is printed by its
// text, which is why the console writes every notice as a sentence.
func printEnvelope(out io.Writer, env *codegenpb.CodegenEnvelope) {
	for _, n := range env.GetNotices() {
		line := n.GetText()
		if u := n.GetUrl(); u != "" {
			line += " (" + u + ")"
		}
		if line != "" {
			fmt.Fprintf(out, "codegen: %s\n", line)
		}
	}
}

// ProtoLines is the size a placement is admitted against: the proto source
// lines the run will upload.
func ProtoLines(files []*codegenpb.ProtoFile) int64 { return countProtoLines(files) }

// backoffFor is the un-jittered wait after the n-th failed placement (n ≥ 1).
func backoffFor(n int) time.Duration {
	if n-1 < len(placeBackoff) {
		return placeBackoff[n-1]
	}
	return placeBackoff[len(placeBackoff)-1]
}

// fatalPlacementError names the cause of a final placement failure.
func fatalPlacementError(cause string, err error) error {
	if hasCodegenError(err) {
		return formatCodegenError(err)
	}
	return fmt.Errorf("codegen: the console did not place the run (%s): %w", cause, err)
}

// fatalStreamError names the cause of a final failure of the run itself.
func fatalStreamError(cause string, err error, deadline time.Duration) error {
	if hasCodegenError(err) {
		// The compiler's own diagnostics, exactly as when it ran on the console.
		return formatCodegenError(err)
	}
	if errors.Is(err, context.DeadlineExceeded) || status.Code(err) == codes.DeadlineExceeded {
		return fmt.Errorf("codegen: the run exceeded its %s deadline on the codegen worker: %w", deadline, err)
	}
	return fmt.Errorf("codegen: the run failed on the codegen worker (%s): %w", cause, err)
}

func hasCodegenError(err error) bool {
	st, ok := status.FromError(err)
	if !ok {
		return false
	}
	for _, d := range st.Details() {
		if _, ok := d.(*codegenpb.CodegenError); ok {
			return true
		}
	}
	return false
}

// place opens a placement and polls it until a worker is granted. The signed
// lock and its warnings come with the answer to `start` and are kept across
// polls.
func place(placer core.Placer, start *codegenpb.PlaceGenerateStart, needSigned bool, out io.Writer) (*codegenpb.PlaceGenerateGranted, []byte, []string, *codegenpb.CodegenEnvelope, error) {
	resp, err := placeCall(placer, &codegenpb.PlaceGenerateRequest{Step: &codegenpb.PlaceGenerateRequest_Start{Start: start}})
	if err != nil {
		return nil, nil, nil, nil, err
	}
	// The envelope, like the signed lock, comes with the answer to start
	// only; polls carry neither.
	signed, warnings, envelope := resp.GetSignedLockYaml(), resp.GetWarnings(), resp.GetEnvelope()
	lastPosition := int32(-1)
	var waited time.Duration
	blips := 0
	for {
		if g := resp.GetGranted(); g != nil {
			if needSigned && len(signed) == 0 {
				return nil, nil, nil, nil, errors.New("the console granted a placement without the signed lock — refusing to run on it")
			}
			return g, signed, warnings, envelope, nil
		}
		q := resp.GetQueued()
		if q == nil {
			return nil, nil, nil, nil, errors.New("the console answered the placement with neither queued nor granted")
		}
		if q.GetPosition() != lastPosition {
			fmt.Fprintf(out, "codegen: waiting for a codegen worker — position %d in the queue\n", q.GetPosition())
			lastPosition = q.GetPosition()
		}
		wait := time.Duration(q.GetRetryAfterMs()) * time.Millisecond
		if wait <= 0 {
			wait = defaultPollAfter
		}
		// A queue that never moves — a pool with no worker attached — must
		// not hold a run (or a CI job) forever.
		if waited >= queueTimeout {
			return nil, nil, nil, nil, fmt.Errorf("no codegen worker became free within %s (still position %d in the queue) — "+
				"the pool may have no worker attached; an operator can check the backoffice admin", queueTimeout, q.GetPosition())
		}
		sleepFn(wait)
		waited += wait
		resp, err = placeCall(placer, &codegenpb.PlaceGenerateRequest{Step: &codegenpb.PlaceGenerateRequest_Poll{
			Poll: &codegenpb.PlaceGeneratePoll{Reservation: q.GetReservation()},
		}})
		// A blip between the console and the relay keeps the place: the same
		// handle is polled again (the console keeps it on Unavailable), a few
		// times, before the run gives the place up and places afresh.
		for err != nil && blips < maxPollBlips && isBareUnavailable(err) {
			blips++
			sleepFn(wait)
			waited += wait
			resp, err = placeCall(placer, &codegenpb.PlaceGenerateRequest{Step: &codegenpb.PlaceGenerateRequest_Poll{
				Poll: &codegenpb.PlaceGeneratePoll{Reservation: q.GetReservation()},
			}})
		}
		if err != nil {
			return nil, nil, nil, nil, err
		}
		blips = 0
	}
}

// isBareUnavailable is a connection-level Unavailable with no cluster reason:
// a blip, as opposed to a refusal that names its cause.
func isBareUnavailable(err error) bool {
	st, ok := status.FromError(err)
	if !ok || st.Code() != codes.Unavailable {
		return false
	}
	for _, d := range st.Details() {
		if _, ok := d.(*errdetails.ErrorInfo); ok {
			return false
		}
	}
	return true
}

// attemptDeadline is the window of ONE GenerateProject attempt: the base, plus
// time per proto line, because the worker generates on one core and a large
// project takes minutes there.
func attemptDeadline(protoLines int64) time.Duration {
	if protoLines < 0 {
		protoLines = 0
	}
	return streamAttemptTimeout + time.Duration(protoLines)*streamPerLine
}

func placeCall(placer core.Placer, req *codegenpb.PlaceGenerateRequest) (*codegenpb.PlaceGenerateResponse, error) {
	ctx, cancel := context.WithTimeout(context.Background(), placeCallTimeout)
	defer cancel()
	return placer.PlaceGenerate(ctx, req)
}

// stream runs GenerateProject once on the granted worker and buffers the op
// stream. On failure the result carries the warnings received so far.
func (r *clusterRun) stream(g *codegenpb.PlaceGenerateGranted, signed []byte, engine string) (*clusterResult, error) {
	cl, conn, err := core.DialWorker(g.GetAddress(), g.GetCertFingerprint(), g.GetTicket())
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()

	ctx, cancel := context.WithTimeout(withEngine(context.Background(), engine), attemptDeadline(r.protoLines))
	defer cancel()
	stream, err := cl.GenerateProject(ctx)
	if err != nil {
		return nil, err
	}
	// The header goes first and ALONE carries the non-file fields; the tree
	// follows in chunks. One message cannot hold it: a project's protos reach
	// gRPC's default 4 MiB around 95k lines.
	header, _ := proto.Clone(r.header).(*codegenpb.GenerateProjectRequest)
	header.Lock = r.lock
	header.LockYaml = signed
	// From v0.3 the translator's catalogs stay on this machine: the engine
	// sends scaffolds and placeholders, and mergeAndBakeCatalogs finishes
	// them here. An older engine still merges and bakes, from the upload.
	clientMerges := !r.uploadPo && clientMergesCatalogs(engine)
	if clientMerges {
		header.ExistingPo = nil
		header.ClientMergesPo = true
	} else {
		header.ClientMergesPo = false
	}
	header.WantIndex = true
	header.PriorIndex = r.priorIndex
	files, genFiles := r.files, r.genFiles
	if len(r.omit) > 0 {
		files, genFiles, header.Omitted = omitInputs(r.files, r.genFiles, r.omit)
	}
	if err := stream.Send(header); err != nil {
		return nil, recvStatus(stream, err)
	}
	if err := sendProtoChunks(stream, files, genFiles); err != nil {
		return nil, recvStatus(stream, err)
	}
	if err := stream.CloseSend(); err != nil {
		return nil, recvStatus(stream, err)
	}

	// Buffer the whole op stream — the collision pre-scan needs
	// the full write set before touching disk.
	res := &clusterResult{}
	first := true
	for {
		op, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			if clientMerges && !res.clientMergesPo {
				return res, finalError{errCatalogModeUnconfirmed}
			}
			return res, nil
		}
		if recvErr != nil {
			return res, recvErr
		}
		// The engine confirms the client-merges mode with its FIRST op. One
		// that sends anything else first ignored the flag: it is merging
		// nothing and baking empty tables, so the run is abandoned before a
		// byte of it is written.
		if clientMerges && first && op.GetCatalogMode() == nil {
			return res, finalError{errCatalogModeUnconfirmed}
		}
		first = false
		switch o := op.GetOp().(type) {
		case *codegenpb.GeneratedOp_CatalogMode:
			res.clientMergesPo = clientMerges && o.CatalogMode.GetClientMergesPo()
		case *codegenpb.GeneratedOp_Write:
			// The lock is the CONSOLE's: it signed it at placement, and the
			// client writes those bytes. A worker holds no key and never
			// authors the lock; whatever one sends for it is dropped.
			rel := path.Clean(strings.TrimPrefix(o.Write.GetRelativePath(), "./"))
			if rel == lockPath {
				continue
			}
			// A checkout that commits its generated tree on purpose (this
			// repository's golden examples) must not have deploy/ ignored under it.
			if rel == deployGitignore && os.Getenv(scaffold.TrackGeneratedEnv) == "1" {
				continue
			}
			res.writes = append(res.writes, o.Write)
		case *codegenpb.GeneratedOp_Delete:
			res.deletes = append(res.deletes, o.Delete)
		case *codegenpb.GeneratedOp_Warning:
			res.warnings = append(res.warnings, o.Warning)
		case *codegenpb.GeneratedOp_SdkRequirement:
			res.sdkReqs = append(res.sdkReqs, o.SdkRequirement)
		case *codegenpb.GeneratedOp_Sign:
			res.signs = append(res.signs, o.Sign)
		case *codegenpb.GeneratedOp_Index:
			res.index = o.Index
		}
	}
}

// recvStatus is core.RecvStatus for the GenerateProject stream.
func recvStatus(stream interface {
	Recv() (*codegenpb.GeneratedOp, error)
}, sendErr error) error {
	return core.RecvStatus(stream, sendErr)
}

// countProtoLines is the upload size the console admits against: newline
// count, plus one for a file not ending in a newline.
func countProtoLines(files []*codegenpb.ProtoFile) int64 {
	var total int64
	for _, f := range files {
		c := f.GetContents()
		if len(c) == 0 {
			continue
		}
		total += int64(strings.Count(string(c), "\n"))
		if c[len(c)-1] != '\n' {
			total++
		}
	}
	return total
}

// signAll has the console sign every file the worker could not, and turns each
// into an ordinary write. A file that cannot be signed fails the run: it is
// never written unsigned, and nothing else of the run is written either.
func (r *clusterRun) signAll(res *clusterResult) error {
	for _, req := range res.signs {
		if req.GetKind() != codegenpb.SignRequest_ACL_LOCK {
			return fmt.Errorf("codegen: the worker asked to sign %s as %s, which this w17ctl cannot — update it", req.GetPath(), req.GetKind())
		}
		rel := path.Clean(strings.TrimPrefix(req.GetPath(), "./"))
		if rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
			return fmt.Errorf("codegen: the worker asked to sign %q, outside the project", req.GetPath())
		}
		prior, err := os.ReadFile(filepath.Join(r.root, filepath.FromSlash(rel)))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("codegen: read %s to have it extended: %w", rel, err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), placeCallTimeout)
		resp, err := r.placer.SignAclLock(ctx, &codegenpb.SignAclLockRequest{
			Lock: r.lock, Domain: req.GetDomain(), Prior: prior, Unsigned: req.GetUnsigned(),
		})
		cancel()
		if err != nil {
			return fmt.Errorf("codegen: the console did not sign %s: %w", rel, err)
		}
		res.writes = append(res.writes, &codegenpb.GeneratedFile{RelativePath: rel, Contents: resp.GetSigned()})
	}
	res.signs = nil
	return nil
}

// omitInputs is files and genFiles with each input of omit sent by its name
// alone, in its place, and the list of what was left out.
func omitInputs(files, genFiles []*codegenpb.ProtoFile, omit map[string][]byte) ([]*codegenpb.ProtoFile, []*codegenpb.ProtoFile, []*codegenpb.OmittedInput) {
	var omitted []*codegenpb.OmittedInput
	strip := func(in []*codegenpb.ProtoFile, prefix string) []*codegenpb.ProtoFile {
		out := make([]*codegenpb.ProtoFile, len(in))
		for i, f := range in {
			name := prefix + f.GetFilename()
			if h, ok := omit[name]; ok {
				out[i] = &codegenpb.ProtoFile{Filename: f.GetFilename()}
				omitted = append(omitted, &codegenpb.OmittedInput{Name: name, Hash: h})
				continue
			}
			out[i] = f
		}
		return out
	}
	files = strip(files, "")
	genFiles = strip(genFiles, "go:")
	return files, genFiles, omitted
}

// missingInputs says whether err is an engine's answer that it lacks inputs
// the request left out (codegenpb.MissingInputs).
func missingInputs(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		st, ok := status.FromError(e)
		if !ok {
			continue
		}
		for _, d := range st.Details() {
			if _, ok := d.(*codegenpb.MissingInputs); ok {
				return true
			}
		}
	}
	return false
}
