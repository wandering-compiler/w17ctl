package target

// Cmd is the `w17ctl target <kind> …` parent — the editors for
// the lock's `generated_code` declarations. Every subcommand mutates a
// `generated_code.*` slot of the SIGNED lock (re-signing on save), so
// they share one section: client (clients[]), grpc-client
// (grpc_clients[]), business (business_bundles[]), binary (binaries[]),
// ci (e2e_ci[]), scale (scaled_bundles[]).
//
// These are code-AGNOSTIC project settings — WHAT codegen emits + HOW
// it deploys — not API surface (that's proto). They live in the lock
// because the lock is signed for codegen reproducibility (every dev
// shares the same one); the signature is why they need a command rather
// than a hand-edit.
type Cmd struct {
	Client     ClientCmd     `cmd:"" help:"Generated-client (clients[]) entries — wizard appends an FE client (framework + language + output_root + wire). Re-signs on save."`
	Frontend   FrontendCmd   `cmd:"" help:"A web frontend as a target: its client, its frontend: block in w17/infra.yaml and a minimal app (add). Re-signs on save."`
	GrpcClient GrpcClientCmd `cmd:"" name:"grpc-client" help:"grpc_clients[] entries — declare the Go gRPC clients package codegen renders (the seam a hand-written business binary builds its downstream clients from). Re-signs on save."`
	Business   BusinessCmd   `cmd:"" help:"business_bundles[] entries — declare the <domain>-business bundle codegen emits (the facade tier the project's RegisterBusiness plugs into; required for a gateway+storage+business -server). Re-signs on save."`
	Binary     BinaryCmd     `cmd:"" help:"Composed-binary (binaries[]) entries — fold a domain's generated components (gateway ± admin, or the full gateway+storage+business -server) into one binary. Re-signs on save."`
	Deploy     DeployCmd     `cmd:"" help:"Extra deploy manifests (extra_manifests[]; deploy_targets[] in a v1 lock) — opt kubernetes into generated deploy/prod/k8s.yaml. Docker is always emitted and is not listed here. Re-signs on save."`
	Ci         CiCmd         `cmd:"" help:"CI: the GitHub workflows that build and deploy the declared infrastructure (init / update / show / remove --workflows; .github/workflows/w17-*.yaml), and the e2e CI configs for other providers (add / list / remove <provider>; e2e_ci[], ci_configs[] in a v1 lock; w17/ci/<provider>/). Re-signs on save."`
	Scale      ScaleCmd      `cmd:"" help:"Per-service PROD replica counts (scaled_bundles[]; replicas[] in a v1 lock) — set/list/unset how many replicas a deployable bundle runs. A <domain>-storage bundle past 1 materializes the contract-blind storage gRPC proxy in prod. Re-signs on save."`
	Layout     LayoutCmd     `cmd:"" help:"Directory layout (proto_dir / stubs / languages_dir) — re-point where the project keeps its proto, stubs and language catalogues. Moves no files."`
	PbStubs    PbStubsCmd    `cmd:"" name:"pb-stubs" help:"pb_stubs[] entries — where the generated protobuf stubs land (output_root) and what import prefix they carry (package). Set package whenever the stubs root is not the conventional one; it is the module identity."`
}
