package codegen

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// otelEndpointKey is the telemetry export's endpoint. Before codegen 0.3
// every bundle exported OTLP/gRPC to it (w17-tracing:4317); from 0.3 only
// the bundle running the domain's system-events subscriber reads it (the
// storage bundle, or a composed -server folding it), as an OTLP/HTTP
// receiver (w17-tracing:4318) — and since exporters are plugins, only when
// the telemetry plugin is activated there (its fallback endpoint).
const otelEndpointKey = "W17_OTEL_ENDPOINT"

// staleTelemetryEnvWarnings reports an author-owned .env that kept the
// telemetry endpoint of an older contract: one naming the OTLP/gRPC port
// 4317 where the regenerated defaults name the OTLP/HTTP 4318 (the export
// would reach no receiver), and one setting it in a bundle whose defaults
// no longer do (nothing reads it; a cloud deploy would still run a
// collector beside the service). Keys missing from .env are envDriftWarnings'.
func staleTelemetryEnvWarnings(root string, writes []*codegenpb.GeneratedFile) []string {
	defaultsByDir := map[string][]byte{}
	var envs []string
	for _, f := range writes {
		rel := filepath.ToSlash(f.GetRelativePath())
		switch path.Base(rel) {
		case ".env.defaults":
			defaultsByDir[path.Dir(rel)] = f.GetContents()
		case ".env":
			envs = append(envs, rel)
		}
	}
	var out []string
	for _, rel := range envs {
		defaults, ok := defaultsByDir[path.Dir(rel)]
		if !ok {
			continue
		}
		target, err := containedJoin(root, rel)
		if err != nil {
			continue
		}
		live, err := os.ReadFile(target)
		if err != nil {
			continue
		}
		got, set := envValues(live)[otelEndpointKey]
		if !set || got == "" {
			continue
		}
		want, wanted := envValues(defaults)[otelEndpointKey]
		switch {
		case !wanted:
			out = append(out, fmt.Sprintf(
				"%s: %s=%s — nothing in this bundle reads it any more (codegen 0.3: the telemetry plugin, activated in the domain and run by the storage bundle's subscriber, exports); delete the line, or delete %s to regenerate it from defaults",
				rel, otelEndpointKey, got, rel))
		case strings.HasSuffix(got, ":4317") && strings.HasSuffix(want, ":4318"):
			out = append(out, fmt.Sprintf(
				"%s: %s=%s names the OTLP/gRPC port; the telemetry plugin exports OTLP/HTTP (the default is now %s) — update the line, or delete %s to regenerate it from defaults",
				rel, otelEndpointKey, got, want, rel))
		}
	}
	sort.Strings(out)
	return out
}
