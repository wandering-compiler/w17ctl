package stackship

import codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"

// StackDir is an environment's directory on its server(s): /opt/stack/<stack>,
// where the stack is the environment's own name unless infra.yaml renames it
// (environments.<env>.swarm.stack, 0.3 — the console sends the effective
// name; an older console sends none, which is the environment's name).
func StackDir(env *codegenpb.LockInfraEnvironment) string {
	name := env.GetStack()
	if name == "" {
		name = env.GetName()
	}
	return "/opt/stack/" + name
}
