package client

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"

	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// UpdateCmd is `w17ctl client update`.
type UpdateCmd struct {
	Name       string   `arg:"" help:"The client to regenerate."`
	Source     string   `name:"source" help:"Fetch the document from here instead of the recorded source (and record this one)."`
	Endpoint   []string `name:"endpoint" help:"Replace the recorded selection: an operation as its request line. Repeatable."`
	Operation  []string `name:"operation" help:"Replace the recorded selection: an operationId (a WSDL: an operation name). Repeatable."`
	Idempotent []string `name:"idempotent" help:"Replace the recorded idempotent SOAP operations. Repeatable."`
	Console    string   `name:"console" placeholder:"grpcs://HOST:PORT" env:"W17_CONSOLE_ADDR" help:"gRPC endpoint of the console."`
	// The recorded per-call settings are kept; these set one, the --no-
	// form clears it.
	PerCallCredential  *bool `name:"per-call-credential" negatable:"" help:"Set (or, as --no-per-call-credential, clear) that the credential comes with each call. Default: as recorded."`
	PerCallDestination *bool `name:"per-call-destination" negatable:"" help:"Set (or clear) that the destination comes with each call. Default: as recorded."`
	// PerCallCredentialInPath sets the path parameter; "" keeps the
	// recorded one, and --no-per-call-credential clears it with the rest.
	PerCallCredentialInPath string `name:"per-call-credential-in-path" placeholder:"PARAM" help:"Set the path parameter the per-call credential travels in (implies --per-call-credential). Default: as recorded."`
	// Check / CheckTimeout replace the recorded ones; "" keeps them, and
	// --check default returns to the default check.
	Check        string `name:"check" placeholder:"OPERATION|connect|config|default" help:"Replace the client's check (see client generate --check); default returns to the default check. Default: as recorded."`
	CheckTimeout string `name:"check-timeout" placeholder:"DURATION" help:"Replace the check's timeout. Default: as recorded."`
}

func (c *UpdateCmd) Run() error {
	if !nameRE.MatchString(c.Name) {
		return fmt.Errorf("client update: %q is not a client name", c.Name)
	}
	p, err := loadProject()
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	cfg, err := p.readConfig(c.Name)
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	check, checkTimeout := cfg.Check.Check, cfg.Check.Timeout
	switch c.Check {
	case "":
	case "default":
		check, checkTimeout = "", ""
	default:
		check = c.Check
	}
	if c.CheckTimeout != "" {
		checkTimeout = c.CheckTimeout
	}
	if err := requireCheckEngine(c.Console, p, check, checkTimeout); err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	if cfg.Mail {
		return c.updateMail(p, check, checkTimeout)
	}
	source := cfg.Source
	if c.Source != "" {
		source = c.Source
	}
	endpoints, operations := cfg.Endpoints, cfg.Operations
	if len(c.Endpoint)+len(c.Operation) > 0 {
		endpoints, operations = c.Endpoint, c.Operation
	}
	idempotent := cfg.Idempotent
	if len(c.Idempotent) > 0 {
		idempotent = c.Idempotent
	}
	perCallCred, perCallDest := cfg.PerCallCredential, cfg.PerCallDestination
	if c.PerCallCredential != nil {
		perCallCred = *c.PerCallCredential
	}
	if c.PerCallDestination != nil {
		perCallDest = *c.PerCallDestination
	}
	credPath := cfg.CredentialPathParam
	if c.PerCallCredentialInPath != "" {
		credPath, perCallCred = c.PerCallCredentialInPath, true
	} else if !perCallCred {
		credPath = ""
	}
	// A recorded source is relative to the project root; one passed with
	// --source to the directory it was typed in.
	base := p.root
	if c.Source != "" {
		if base, err = os.Getwd(); err != nil {
			return fmt.Errorf("client update: %w", err)
		}
	}
	doc, recorded, err := fetch(source, p.root, base)
	if err != nil && c.Source == "" {
		doc, recorded, err = vendoredFallback(p, c.Name, cfg.Document, source, err)
	}
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	cl, conn, err := dial(c.Console)
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	defer func() { _ = conn.Close() }()
	before := snapshot(p.clientDir(c.Name))
	resp, err := generate(cl, p, &codegenpb.GenerateEgressClientRequest{
		Lock: p.lock, Source: recorded, Name: c.Name, Endpoints: endpoints, Operations: operations, Idempotent: idempotent,
		PerCallCredential: perCallCred, PerCallDestination: perCallDest,
		CredentialPathParam: credPath,
		Check:               check, CheckTimeout: checkTimeout,
	}, doc, true)
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	report(resp, diffSnapshots(before, snapshot(p.clientDir(c.Name))))
	return nil
}

// updateMail regenerates a mail client: nothing to fetch, nothing to
// select — it re-signs against this project and this platform.
func (c *UpdateCmd) updateMail(p *project, check, checkTimeout string) error {
	if c.Source != "" || len(c.Endpoint)+len(c.Operation)+len(c.Idempotent) > 0 || c.PerCallCredential != nil || c.PerCallDestination != nil || c.PerCallCredentialInPath != "" {
		return fmt.Errorf("client update: %s is a mail client: it has no document to fetch and nothing to select", c.Name)
	}
	cl, conn, err := dial(c.Console)
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	defer func() { _ = conn.Close() }()
	before := snapshot(p.clientDir(c.Name))
	resp, err := generate(cl, p, &codegenpb.GenerateEgressClientRequest{Lock: p.lock, Name: c.Name, Mail: true,
		Check: check, CheckTimeout: checkTimeout}, nil, true)
	if err != nil {
		return fmt.Errorf("client update: %w", err)
	}
	report(resp, diffSnapshots(before, snapshot(p.clientDir(c.Name))))
	return nil
}

// vendoredFallback regenerates from the copy of the document the client
// vendors (client.yaml `document:`) when the recorded source is a local file
// that is gone — typically a temporary download the client was first
// generated from. The copy is what the client was generated from, so the
// result is the same client in today's form; the copy becomes the recorded
// source. Any other failure (a URL that does not answer, a file that exists
// but cannot be read) is returned as it was.
func vendoredFallback(p *project, name, document, source string, fetchErr error) ([]byte, string, error) {
	if document == "" || !errors.Is(fetchErr, fs.ErrNotExist) {
		return nil, "", fetchErr
	}
	if u, err := url.Parse(source); err == nil && (u.Scheme == "http" || u.Scheme == "https") {
		return nil, "", fetchErr
	}
	vendored := filepath.Join(p.clientDir(name), document)
	doc, recorded, err := fetch(vendored, p.root, p.root)
	if err != nil {
		return nil, "", fetchErr
	}
	fmt.Fprintf(os.Stderr, "  note: the recorded source %s is gone; regenerating from the vendored copy %s (pass --source to fetch a fresh document)\n", source, recorded)
	return doc, recorded, nil
}
