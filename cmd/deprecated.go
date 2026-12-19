package cmd

import (
	"strings"

	"github.com/alecthomas/kong"

	"github.com/wandering-compiler/w17ctl/internal/core"
)

// The 0.3 → 0.4 deprecations that kong cannot see: a retired environment
// variable a flag still reads, a renamed verb kept as an alias, a short flag
// whose letter moves. Each still works in 0.3 and prints ONE line naming its
// replacement (to stderr); 0.4 removes it. Deprecated flags with their own
// field (e.g. `stack down --keep-volumes`, `migrate reset --force`) warn in
// their command's Run instead, where the meaning is translated.

// deprecatedVerb is a subcommand spelled the old way: `<parent> <old>` now
// `<parent> <new>`. Kong accepts the old spelling as an alias.
type deprecatedVerb struct{ parent, old, replacement string }

var deprecatedVerbs = []deprecatedVerb{
	{"env", "create", "`w17ctl env add`"},
	{"initiative", "create", "`w17ctl initiative add`"},
	{"snapshot", "delete", "`w17ctl db snapshot remove`"},
	{"plugin", "gen-pb", "`w17ctl plugin gen`"},
}

// deprecatedShort is a short flag whose letter is taken back: `-p` means
// `--proto` everywhere from 0.4.
type deprecatedShort struct{ command, short, replacement string }

var deprecatedShorts = []deprecatedShort{
	{"stack up", "-p", "--preset (-p becomes --proto in 0.4)"},
	{"stress", "-p", "--preset (-p becomes --proto in 0.4)"},
	{"migrate list", "-p", "--project, or nothing: it defaults to the lock's (-p becomes --proto in 0.4)"},
}

// warnDeprecated prints the deprecation lines for the parsed command.
func warnDeprecated(ctx *kong.Context) {
	path := commandPath(ctx)
	// Retired environment variables the selected command's flags still read.
	seen := map[string]bool{}
	for _, f := range ctx.Flags() {
		for _, env := range f.Envs {
			if _, ok := core.DeprecatedEnvs[env]; ok && !seen[env] {
				seen[env] = true
				core.WarnDeprecatedEnv(env)
			}
		}
	}
	// The top-level `ci` is `target ci` now.
	if strings.HasPrefix(path+" ", "ci ") {
		repl := "w17ctl target " + path
		if path == "ci remove" {
			repl += " --workflows"
		}
		core.Deprecated("`w17ctl "+path+"`", "`"+repl+"`")
	}
	for _, v := range deprecatedVerbs {
		if hasWordPair(ctx.Args, v.parent, v.old) {
			core.Deprecated("`"+v.parent+" "+v.old+"`", v.replacement)
		}
	}
	for _, s := range deprecatedShorts {
		if path != s.command {
			continue
		}
		for _, a := range ctx.Args {
			if a == "--" {
				break
			}
			if a == s.short || (strings.HasPrefix(a, s.short) && !strings.HasPrefix(a, "--")) {
				core.Deprecated("`"+s.short+"` on `"+s.command+"`", s.replacement)
				break
			}
		}
	}
}

// commandPath is the selected command without its positional placeholders:
// "migrate list", "plugin gen", "stack up".
func commandPath(ctx *kong.Context) string {
	var words []string
	for _, w := range strings.Fields(ctx.Command()) {
		if strings.HasPrefix(w, "<") {
			continue
		}
		words = append(words, w)
	}
	return strings.Join(words, " ")
}

// hasWordPair reports whether args holds parent immediately followed by
// word — how an aliased subcommand shows up in the raw arguments.
func hasWordPair(args []string, parent, word string) bool {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "--" {
			return false
		}
		if args[i] == parent && args[i+1] == word {
			return true
		}
	}
	return false
}
