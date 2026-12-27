package secrets

// The checks an environment's values are held to live in the SDK
// (lib/envcheck), shared with the console, which refuses a bad value when it
// is written and lists each set value with its problem (secrets list
// --check). These names keep the package's own.

import "github.com/wandering-compiler/sdk/go/lib/envcheck"

const deviceKeyVar = envcheck.DeviceKeyVar

func fieldKeysProblem(v string) string   { return envcheck.FieldKeysProblem(v) }
func normalizeDeviceKey(v string) string { return envcheck.NormalizeDeviceKey(v) }
func deviceKeyProblem(v string) string   { return envcheck.DeviceKeyProblem(v) }
func valueProblem(v string) string       { return envcheck.QuotedValueProblem(v) }
func valuesProblems(values map[string]map[string]string) []string {
	return envcheck.Values(values)
}
func checkValue(k, v string) string   { return envcheck.Value(k, v) }
func rawValueProblem(v string) string { return envcheck.RawValueProblem(v) }
