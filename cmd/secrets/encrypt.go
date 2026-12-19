package secrets

import (
	"fmt"
)

// EncryptCmd is `w17ctl secrets encrypt`, refused since w17 0.3
// (retiredAgePath). The argument and flags stay so a script that still passes
// them gets the reason, not a parse error.
type EncryptCmd struct {
	LockPath string `name:"lock" placeholder:"PATH" default:"w17/lock.yaml" hidden:"" help:"Ignored."`
	Console  string `name:"console" placeholder:"grpcs://HOST:PORT" hidden:"" help:"Ignored."`
	File     string `arg:"" optional:"" name:"file" help:"Ignored."`
}

func (c *EncryptCmd) Run() error {
	return fmt.Errorf("secrets encrypt: %s", retiredAgePath)
}
