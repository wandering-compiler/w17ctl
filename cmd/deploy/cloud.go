package deploy

import (
	"bytes"
	"crypto/sha1" // #nosec G505 -- a name suffix, not a security boundary
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/wandering-compiler/w17ctl/internal/core"
	codegenpb "github.com/wandering-compiler/sdk/go/pb/w17compiler"
)

// deployCloud deploys an aws-ecs / gcp-cloudrun / azure-containerapps environment the way its
// deploy workflow does, from this machine: the images built here and pushed
// to the environment's own registry, then deploy/<env>/ci/deploy.sh — the
// same script the workflow runs — in the generated deployer image
// (Terraform + the cloud's CLI), with the operator's own credentials and the
// values fetched from the console.
func (c *Cmd) deployCloud(root, envDir, kind string, env *codegenpb.LockInfraEnvironment, view *codegenpb.LockView, valuesDir string, sha string, dirty bool) error {
	ciDir := filepath.Join(envDir, "ci")
	if _, err := os.Stat(filepath.Join(ciDir, "deploy.sh")); err != nil {
		return fmt.Errorf("deploy: %s/deploy.sh is missing — run `w17ctl codegen`", ciDir)
	}
	region, account := env.GetCloud().GetRegion(), env.GetCloud().GetAccount()
	tag := "sha-" + sha
	if dirty {
		// The registries' tags are immutable: a second dirty deploy of one
		// commit needs a tag of its own.
		tag += "-dirty-" + strconv.FormatInt(time.Now().Unix(), 10)
	}

	step("the deployer image (Terraform + the cloud CLI)")
	deployer := "w17local/" + imageName(view.GetProject()) + "-deployer:" + c.Env
	if err := run(nil, core.Stdout, root, "docker", "build", "-q", "-t", deployer, "-f", filepath.Join(ciDir, "deployer.Dockerfile"), ciDir); err != nil {
		return fmt.Errorf("deploy: building the deployer: %w", err)
	}
	in := func(stdout io.Writer, script string) error {
		args := append([]string{"run", "--rm", "-e", "HOME=/tmp", "-e", "AWS_REGION=" + region}, core.CloudCredentialArgs(kind, "/creds")...)
		args = append(args, deployer, "bash", "-c", copyCLIConfig+script)
		return run(nil, stdout, root, "docker", args...)
	}

	if kind == "azure-containerapps" {
		// The registry is one of the environment's resources: the first
		// deploy creates the infrastructure before it logs in there (the
		// workflow's infra job, the same script).
		step("the infrastructure — created if " + c.Env + " has none")
		if err := run(nil, core.Stdout, root, "docker", c.deployScriptArgs(root, valuesDir, kind, region, deployer, "FIRST_APPLY_ONLY=1")...); err != nil {
			return fmt.Errorf("deploy: deploy.sh (FIRST_APPLY_ONLY): %w", err)
		}
	}

	step("log in to the environment's registry")
	var registry, prefix, user string
	var token bytes.Buffer
	switch kind {
	case "aws-ecs":
		if account == "" {
			var out bytes.Buffer
			if err := in(&out, "aws sts get-caller-identity --query Account --output text"); err != nil {
				return fmt.Errorf("deploy: which AWS account: %w", err)
			}
			account = strings.TrimSpace(out.String())
		}
		registry = account + ".dkr.ecr." + region + ".amazonaws.com"
		prefix = registry + "/w17/" + c.Env
		if err := in(&token, "aws ecr get-login-password --region "+region); err != nil {
			return fmt.Errorf("deploy: ECR login: %w", err)
		}
		user = "AWS"
	case "gcp-cloudrun":
		registry = region + "-docker.pkg.dev"
		prefix = registry + "/" + account + "/w17-" + c.Env
		if err := in(&token, "gcloud auth print-access-token"); err != nil {
			return fmt.Errorf("deploy: Artifact Registry token: %w", err)
		}
		registry, user = "https://"+registry, "oauth2accesstoken"
	case "azure-containerapps":
		// The registry's name is derived from the subscription and the
		// environment at render time (the Terraform names it the same way).
		acr := azureRegistry(account, view.GetProject(), c.Env)
		registry = acr + ".azurecr.io"
		prefix = registry
		if err := in(&token, "az acr login --name "+acr+" --expose-token --output tsv --query accessToken"); err != nil {
			return fmt.Errorf("deploy: Container Registry token (`az login` first): %w", err)
		}
		// An ACR access token signs in as this fixed user.
		user = "00000000-0000-0000-0000-000000000000"
	default:
		return fmt.Errorf("deploy: no registry for target kind %q", kind)
	}
	if err := run(&token, io.Discard, root, "docker", "login", "--username", user, "--password-stdin", registry); err != nil {
		return fmt.Errorf("deploy: docker login %s: %w", registry, err)
	}

	images, err := readImages(filepath.Join(ciDir, "images.txt"))
	if err != nil {
		return fmt.Errorf("deploy: %w", err)
	}
	// An image of deploy/images.custom.txt the environment runs (an adopter
	// plugin service's on azure-containerapps): named in images.txt, built
	// from your line.
	if images, err = withNamedCustomImages(images, filepath.Join(ciDir, "images.txt"), filepath.Join(root, "deploy", "images.custom.txt")); err != nil {
		return fmt.Errorf("deploy: %w", err)
	}
	platform := firstPlatform(view.GetInfra().GetCi().GetPlatforms())
	if kind == "azure-containerapps" {
		// Container Apps runs linux/amd64 alone (the renderer refuses a
		// ci.platforms without it).
		platform = "linux/amd64"
	}
	for _, im := range images {
		ref := prefix + "/" + im.name + ":" + tag
		step("image " + im.name + " → " + ref)
		args := append([]string{"build", "-q", "--platform", platform}, c.BuildFlags...)
		for _, a := range im.buildArgs {
			args = append(args, "--build-arg", a)
		}
		if im.target != "" {
			args = append(args, "--target", im.target)
		}
		built := ref
		if im.lock {
			built = "w17local/" + imageName(view.GetProject()) + "/" + im.name + ":" + tag
		}
		args = append(args, "-t", built, "-f", im.dockerfile, im.context)
		if err := run(nil, core.Stdout, root, "docker", args...); err != nil {
			return fmt.Errorf("deploy: build %s: %w", im.name, err)
		}
		if im.lock {
			// The one-off migrate job reads the lock and the fixtures from the
			// image — the same layer the workflow bakes on.
			layer := "FROM " + built + "\nCOPY w17/lock.yaml /w17/lock.yaml\n"
			if st, err := os.Stat(filepath.Join(root, "w17", "fixtures")); err == nil && st.IsDir() {
				layer += "COPY w17/fixtures /w17/fixtures\n"
			}
			if err := run(strings.NewReader(layer), core.Stdout, root, "docker", "build", "-q", "--platform", platform, "-t", ref, "-f", "-", "."); err != nil {
				return fmt.Errorf("deploy: the lock layer of %s: %w", im.name, err)
			}
		}
		if err := run(nil, core.Stdout, root, "docker", "push", "-q", ref); err != nil {
			return fmt.Errorf("deploy: push %s: %w", ref, err)
		}
	}

	step("deploy/" + c.Env + "/ci/deploy.sh — " + kind)
	if err := run(nil, core.Stdout, root, "docker", c.deployScriptArgs(root, valuesDir, kind, region, deployer, "TAG="+tag)...); err != nil {
		return fmt.Errorf("deploy: deploy.sh: %w", err)
	}
	c.record(sha)
	fmt.Fprint(core.Stdout, c.deployed(tag, kind))
	fmt.Fprint(core.Stdout, warning)
	return nil
}

// deployScriptArgs is the docker run of deploy/<env>/ci/deploy.sh in the
// deployer image, with mode (TAG=… for a deploy, FIRST_APPLY_ONLY=1 for the
// infrastructure alone) in its environment.
func (c *Cmd) deployScriptArgs(root, valuesDir, kind, region, deployer, mode string) []string {
	args := []string{"run", "--rm", "-v", root + ":/work", "-w", "/work", "-v", valuesDir + ":/values:ro",
		"-e", "HOME=/tmp", "-e", "VALUES_DIR=/values", "-e", mode, "-e", "TF_STATE_BUCKET=" + c.StateBucket, "-e", "AWS_REGION=" + region}
	if os.Getenv("DOMAINS_READY") != "" {
		// azure-containerapps: the public hosts' DNS records are in place.
		args = append(args, "-e", "DOMAINS_READY")
	}
	if u := os.Getuid(); u >= 0 {
		// The .terraform deploy.sh writes into deploy/<env>/terraform stays yours.
		args = append(args, "-u", fmt.Sprintf("%d:%d", u, os.Getgid()))
	}
	args = append(args, core.CloudCredentialArgs(kind, "/creds")...)
	return append(args, deployer, "bash", "-c", copyCLIConfig+"exec bash deploy/"+c.Env+"/ci/deploy.sh")
}

// copyCLIConfig copies the read-only mounted CLI configurations into the
// container's $HOME: the CLIs write caches and tokens beside them.
const copyCLIConfig = `for d in .aws .config/gcloud .azure; do [ ! -d "/creds/$d" ] || { mkdir -p "$HOME/$(dirname "$d")" && cp -r "/creds/$d" "$HOME/$d"; }; done; `

// firstPlatform is the platform a local build targets: the CI block's first
// (the clouds run linux/amd64 unless told otherwise).
func firstPlatform(platforms string) string {
	if p, _, _ := strings.Cut(platforms, ","); p != "" {
		return p
	}
	return "linux/amd64"
}

// azureRegistry is an azure-containerapps environment's Container Registry
// name, as the console's infra renderer derives it (a test holds the two
// together): w17<env, letters and digits only><the
// first 6 hex of sha1("<subscription>/<project>/<env>")>, project being the
// lock's project.
func azureRegistry(subscription, project, env string) string {
	h := sha1.Sum([]byte(subscription + "/" + project + "/" + env)) // #nosec G401 -- a name suffix, not a security boundary
	var b strings.Builder
	for _, r := range strings.ToLower(env) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return "w17" + b.String() + hex.EncodeToString(h[:])[:6]
}
