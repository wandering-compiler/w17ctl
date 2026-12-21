package storageclient

import (
	"context"

	secretspb "github.com/wandering-compiler/sdk/go/pb/consoleapi/secrets"
)

// RemoveEnvironment archives a project's environment on the console
// (EnvironmentSecrets.RemoveProjectEnvironment on its public gRPC surface):
// removed reports whether this call archived it. The environment is never
// deleted — the console lists it nowhere afterwards and its sealed values
// stay as they are.
func (c *StorageClients) RemoveEnvironment(ctx context.Context, projectID, environment string) (removed bool, err error) {
	resp, err := c.ES.RemoveProjectEnvironment(ctx, &secretspb.RemoveProjectEnvironmentReq{ProjectId: projectID, Environment: environment})
	if err != nil {
		return false, err
	}
	return resp.GetRemoved(), nil
}
