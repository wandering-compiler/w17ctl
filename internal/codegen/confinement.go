package codegen

import (
	"fmt"
	"path"
	"path/filepath"
	"strings"
)

// The console (and a codegen worker it hands work to) is a trust boundary:
// the paths it sends are written into the developer's project, where some
// files do more than sit there. An AI assistant reads its instructions and
// settings (hooks, commands, MCP servers) from .claude/, .cursor/, CLAUDE.md
// and the like; an editor runs tasks from .vscode/; a shell runs .envrc;
// git runs hooks. Generated output never belongs in any of them, so a path
// into one is refused by name, whatever a compromised server sends. And a
// file is made executable only where codegen's own scripts live.

// configDirs are directory names (any segment, case-insensitive) holding an
// agent's, an editor's or a tool's configuration.
var configDirs = map[string]bool{
	".claude": true, ".cursor": true, ".vscode": true, ".idea": true, ".zed": true,
	".windsurf": true, ".continue": true, ".codex": true, ".gemini": true, ".cline": true,
	".devcontainer": true, ".husky": true, ".githooks": true, ".direnv": true,
	".ssh": true, ".aws": true, ".kube": true, ".docker": true, ".config": true,
}

// configFiles are file names (anywhere, case-insensitive) that configure an
// agent, a shell or a tool.
var configFiles = map[string]bool{
	"claude.md": true, "gemini.md": true, ".cursorrules": true, ".windsurfrules": true,
	".clinerules": true, ".envrc": true, ".bashrc": true, ".zshrc": true, ".profile": true,
	".bash_profile": true, ".npmrc": true, ".pypirc": true, ".netrc": true, ".gitconfig": true,
	".mcp.json": true,
}

// refusedConfigPath reports why rel, a server-supplied path relative to
// the project root, must not be written or deleted; "" when it may.
func refusedConfigPath(rel string) string {
	rel = filepath.ToSlash(filepath.Clean(rel))
	segs := strings.Split(rel, "/")
	for i, seg := range segs {
		l := strings.ToLower(seg)
		if configDirs[l] || strings.HasPrefix(l, ".aider") {
			return fmt.Sprintf("%s/ holds an assistant's, editor's or tool's configuration", seg)
		}
		if l == ".github" {
			// The generated CI's workflows, and nothing else there
			// (copilot instructions, actions, other workflows' folders).
			ext := path.Ext(rel)
			if !(len(segs) == i+3 && strings.EqualFold(segs[i+1], "workflows") && (ext == ".yml" || ext == ".yaml")) {
				return ".github/ takes only generated workflows (.github/workflows/<name>.yaml)"
			}
		}
	}
	base := strings.ToLower(segs[len(segs)-1])
	if configFiles[base] || strings.HasPrefix(base, ".aider") {
		return fmt.Sprintf("%s configures an assistant, a shell or a tool", segs[len(segs)-1])
	}
	// The project map's AGENTS.md is w17/AGENTS.md; one at the root is the
	// assistants' own instructions.
	if strings.EqualFold(rel, "AGENTS.md") {
		return "a root AGENTS.md instructs every coding assistant"
	}
	return ""
}

// scriptDirs are the trees codegen's own shell scripts live in: the
// generated CI's (w17/ci/…) and a deployment's (deploy/<env>/…).
var scriptDirs = []string{"w17/", "deploy/"}

// fileMode is the mode a generated file is written with: 0755 for a shell
// script inside codegen's own trees, 0644 for everything else — a .sh the
// server places anywhere else is written, but not made executable.
func fileMode(rel string) uint32 {
	rel = filepath.ToSlash(filepath.Clean(rel))
	if filepath.Ext(rel) != ".sh" {
		return 0o644
	}
	for _, d := range scriptDirs {
		if strings.HasPrefix(rel, d) {
			return 0o755
		}
	}
	return 0o644
}
