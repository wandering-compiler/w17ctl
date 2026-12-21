package deploy

import (
	"fmt"

	"gopkg.in/yaml.v3"

	"github.com/wandering-compiler/w17ctl/internal/core"
)

// promotesFrom is environments.<env>.promotes_from in w17/infra.yaml beside
// the lock: the one environment a promotion into env may take its images from,
// "" when unset (any other environment). The console validates the file (the
// name is another environment, the chain has no cycle) on every describe and
// codegen; this reads the one value the lock view does not carry.
func promotesFrom(lockPath, env string) (string, error) {
	b, err := core.ReadInfra(lockPath)
	if err != nil || len(b) == 0 {
		return "", err
	}
	var f struct {
		Environments map[string]struct {
			PromotesFrom string `yaml:"promotes_from"`
		} `yaml:"environments"`
	}
	if err := yaml.Unmarshal(b, &f); err != nil {
		return "", fmt.Errorf("read %s: %w", core.InfraPath(lockPath), err)
	}
	return f.Environments[env].PromotesFrom, nil
}
