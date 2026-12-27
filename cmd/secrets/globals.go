package secrets

// Global values: a value set once for an environment, under the reserved
// service _global, that every service declaring its key gets unless it holds a
// value of its own; copied and promoted on the console without being read out.

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"golang.org/x/term"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/wandering-compiler/w17ctl/internal/core"
	"github.com/wandering-compiler/w17ctl/internal/storageclient"
	secretspb "github.com/wandering-compiler/sdk/go/pb/consoleapi/secrets"
)

// GlobalService is the reserved service a global value is stored under (no
// service name can be it: names start with a letter).
const GlobalService = "_global"

// withGlobals hands each service that declares a global value's key, and
// holds no value of that key itself, the global value: the service's own
// value wins. A global value no service declares reaches nobody (unused
// names it).
func withGlobals(services []*secretspb.ServiceSecrets, globals []*secretspb.SecretValue, expected map[string][]string) (out []*secretspb.ServiceSecrets, unused []string) {
	if len(globals) == 0 {
		return services, nil
	}
	by := map[string]*secretspb.ServiceSecrets{}
	for _, s := range services {
		by[s.GetService()] = s
	}
	held := func(s *secretspb.ServiceSecrets, k string) bool {
		for _, v := range s.GetValues() {
			if v.GetKey() == k {
				return true
			}
		}
		return false
	}
	used := map[string]bool{}
	svcs := make([]string, 0, len(expected))
	for s := range expected {
		svcs = append(svcs, s)
	}
	sort.Strings(svcs)
	for _, svc := range svcs {
		declared := map[string]bool{}
		for _, k := range expected[svc] {
			declared[k] = true
		}
		for _, g := range globals {
			if !declared[g.GetKey()] {
				continue
			}
			used[g.GetKey()] = true
			s := by[svc]
			if s == nil {
				s = &secretspb.ServiceSecrets{Service: svc}
				by[svc] = s
				services = append(services, s)
			}
			if !held(s, g.GetKey()) {
				s.Values = append(s.Values, &secretspb.SecretValue{Key: g.GetKey(), Value: g.GetValue()})
			}
		}
	}
	for _, g := range globals {
		if !used[g.GetKey()] {
			unused = append(unused, g.GetKey())
		}
	}
	sort.Slice(services, func(i, j int) bool { return services[i].GetService() < services[j].GetService() })
	return services, unused
}

// keysWithGlobals is withGlobals for a listing (no values): each global key
// counts as set for every service that declares it and lists no key of its
// own. The global rows themselves leave the list; unused names the global
// keys no service declares.
func keysWithGlobals(keys []*secretspb.SecretKey, expected map[string][]string) (out []*secretspb.SecretKey, unused []string) {
	own := map[string]bool{}
	var globals []*secretspb.SecretKey
	for _, k := range keys {
		if k.GetService() == GlobalService {
			globals = append(globals, k)
			continue
		}
		own[k.GetService()+"/"+k.GetKey()] = true
		out = append(out, k)
	}
	used := map[string]bool{}
	for svc, declared := range expected {
		for _, d := range declared {
			for _, g := range globals {
				if g.GetKey() != d {
					continue
				}
				used[d] = true
				if !own[svc+"/"+d] {
					out = append(out, &secretspb.SecretKey{Service: svc, Key: d, Plain: g.GetPlain(), Value: g.GetValue(), Empty: g.GetEmpty(), UpdatedAt: g.GetUpdatedAt(), UpdatedBy: g.GetUpdatedBy()})
				}
			}
		}
	}
	for _, g := range globals {
		if !used[g.GetKey()] {
			unused = append(unused, g.GetKey())
		}
	}
	sort.Strings(unused)
	return out, unused
}

// splitAddress reads SERVICE/KEY (or _global/KEY).
func splitAddress(a string) (svc, key string, err error) {
	svc, key, ok := strings.Cut(a, "/")
	if !ok || svc == "" || key == "" {
		return "", "", fmt.Errorf("%q is not SERVICE/KEY (or %s/KEY)", a, GlobalService)
	}
	return svc, key, nil
}

// CopyCmd is `w17ctl secrets copy --env E FROM TO`.
type CopyCmd struct {
	consoleFlags
	Replace bool   `name:"replace" help:"Overwrite a destination that holds another value."`
	Move    bool   `name:"move" help:"Remove the source in the same write (a rename)."`
	From    string `arg:"" help:"SERVICE/KEY to copy from (_global/KEY for a global value)."`
	To      string `arg:"" help:"SERVICE/KEY to copy to (_global/KEY for a global value)."`
}

func (c *CopyCmd) Run() error {
	fs, fk, err := splitAddress(c.From)
	if err != nil {
		return fmt.Errorf("secrets copy: %w", err)
	}
	ts, tk, err := splitAddress(c.To)
	if err != nil {
		return fmt.Errorf("secrets copy: %w", err)
	}
	n, err := c.copy([]*secretspb.SecretCopy{{FromService: fs, FromKey: fk, ToService: ts, ToKey: tk, Move: c.Move}}, c.Replace)
	if err != nil {
		return fmt.Errorf("secrets copy: %w", err)
	}
	fmt.Fprintf(core.Stdout, "copied %s to %s in %s (%d value(s), on the console: nothing was read out)\n", c.From, c.To, c.Env, n)
	return nil
}

// PromoteCmd is `w17ctl secrets promote --env E KEY [--as NEW] [--services a,b]`.
type PromoteCmd struct {
	consoleFlags
	As       string   `name:"as" placeholder:"NEW" help:"The global key (default KEY): what a renamed setting reads (a # renamed marker names the command)."`
	Services []string `name:"services" sep:"," help:"Only these services' values (default: every service that holds KEY)."`
	Key      string   `arg:"" help:"The key every service holds the same value of."`
}

func (c *PromoteCmd) Run() error {
	project, err := c.project()
	if err != nil {
		return fmt.Errorf("secrets promote: %w", err)
	}
	to := c.As
	if to == "" {
		to = c.Key
	}
	sc, err := storageclient.DialStorageFn(c.Console)
	if err != nil {
		return err
	}
	ctx, cancel := core.ClientCtx()
	resp, err := sc.ES.ListSecretKeys(ctx, &secretspb.ListSecretKeysReq{ProjectId: project, Environment: c.Env})
	cancel()
	sc.Close()
	if err != nil {
		return fmt.Errorf("secrets promote: %w", err)
	}
	only := map[string]bool{}
	for _, s := range c.Services {
		only[s] = true
	}
	var copies []*secretspb.SecretCopy
	for _, k := range resp.GetKeys() {
		if k.GetKey() != c.Key || k.GetService() == GlobalService || (len(only) > 0 && !only[k.GetService()]) {
			continue
		}
		copies = append(copies, &secretspb.SecretCopy{FromService: k.GetService(), FromKey: c.Key, ToService: GlobalService, ToKey: to, Move: true})
	}
	if len(copies) == 0 {
		return fmt.Errorf("secrets promote: no service of %s holds %s", c.Env, c.Key)
	}
	n, err := c.copy(copies, false)
	if err != nil {
		return fmt.Errorf("secrets promote: %w", err)
	}
	fmt.Fprintf(core.Stdout, "promoted %s of %d service(s) to %s/%s in %s (%d value(s) moved on the console)\n", c.Key, len(copies), GlobalService, to, c.Env, n)
	return nil
}

// copy sends the copies with no code first: a copy of variables needs none.
// One that writes a secret is refused for want of a write code, which is then
// asked for (as secrets set asks) and the copy sent again under its grant.
func (f consoleFlags) copy(copies []*secretspb.SecretCopy, replace bool) (int, error) {
	project, err := f.project()
	if err != nil {
		return 0, err
	}
	sc, err := storageclient.DialStorageFn(f.Console)
	if err != nil {
		return 0, err
	}
	defer sc.Close()
	req := &secretspb.CopySecretsReq{ProjectId: project, Environment: f.Env, Copies: copies, Replace: replace}
	ctx, cancel := core.ClientCtx()
	resp, err := sc.ES.CopySecrets(ctx, req)
	cancel()
	if status.Code(err) == codes.FailedPrecondition && strings.Contains(status.Convert(err).Message(), "write code") {
		code, cerr := writeCode(f.Env, term.IsTerminal(int(os.Stdin.Fd())))
		if cerr != nil {
			return 0, cerr
		}
		ctx, cancel := core.ClientCtx()
		defer cancel()
		grant, gerr := sc.ES.OpenSecretWriteGrant(ctx, &secretspb.OpenSecretWriteGrantReq{ProjectId: project, Environment: f.Env, Code: code})
		if gerr != nil {
			return 0, gerr
		}
		req.GrantId, req.Code = grant.GetGrantId(), code
		resp, err = sc.ES.CopySecrets(ctx, req)
	}
	if err != nil {
		return 0, err
	}
	return int(resp.GetCount()), nil
}
