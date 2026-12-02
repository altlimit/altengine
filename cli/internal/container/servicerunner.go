// How a service's container is built, started, watched and removed: the second interface beside
// Runner, with the same reason for existing — a fake swaps in for tests, which is the only way
// to exercise the lifecycle on a machine without a Docker daemon.
//
// Hosted, a service is a machine of its own at the hosted provider. Here it is `docker run -d` on the
// developer's daemon, with its port published on 127.0.0.1 only: the forwarder (serve.go) is
// what answers on the service's address, and nothing else on the network should be able to walk
// around it.

package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

const (
	// Labels on every container (and built image) a service makes, so what the emulator started
	// can be told from everything else on the daemon — and removed, by the emulator at shutdown
	// or by hand: `docker rm -f $(docker ps -aq --filter label=altengine.service)`.
	labelService  = "altengine.service"
	labelInstance = "altengine.instance"
	// labelScope names the emulator that owns the container (its listen address), so one
	// emulator clearing up after a crashed run never removes another's services.
	labelScope = "altengine.emulator"

	serviceContainerPrefix = "altengine-svc-"

	// A pull or a build is as slow as the network; everything else docker does here is quick.
	dockerBuildTimeout = 30 * time.Minute
	dockerStartTimeout = 15 * time.Minute
)

// ServiceBuildSpec is one image build.
type ServiceBuildSpec struct {
	// Tag is chosen by the store, never by a caller.
	Tag        string
	Dockerfile string
	// NoCache is a `rebuild`: build again although the text is unchanged.
	NoCache bool
	Labels  map[string]string
	// Out receives what the build printed. Never nil.
	Out io.Writer
}

// ServiceRunSpec is what a runner needs to start one service's container.
type ServiceRunSpec struct {
	// Name is the container's name, chosen by the store. It is also the handle every other
	// call takes, so a container whose `docker run` was interrupted can still be removed.
	Name     string
	Image    string
	Cmd      []string
	Env      map[string]string
	Port     int
	MemoryMB int
	CPUs     int
	Labels   map[string]string
}

// ServiceRunner builds, starts and removes service containers.
type ServiceRunner interface {
	// Available reports whether services can run at all. False => the store refuses honestly.
	Available() bool
	// Build builds an image from a Dockerfile's text alone — stdin, no build context.
	Build(ctx context.Context, spec ServiceBuildSpec) error
	// Start starts a detached container with spec.Port published on 127.0.0.1 at a port the
	// daemon picks, and returns that port — or 0 when the container had already exited by the
	// time its port could be read, which the caller learns from Running and whose output is
	// still there for Logs. On an error no container is left behind.
	Start(ctx context.Context, spec ServiceRunSpec) (hostPort int, err error)
	// Running reports whether the named container is running.
	Running(ctx context.Context, name string) (bool, error)
	// Logs copies the container's output into the writers until it exits or ctx ends.
	Logs(ctx context.Context, name string, stdout, stderr io.Writer) error
	// Remove stops and removes the container. One that is already gone is not an error.
	Remove(ctx context.Context, name string) error
	// RemoveScope removes every container labelled with this scope: what an emulator that
	// crashed left running, and the last thing a clean shutdown does.
	RemoveScope(ctx context.Context, scope string) error
}

// DockerServiceRunner runs services on the local Docker daemon.
//
// Every command is exec'd with an argument vector — nothing a caller sent is ever interpolated
// into a shell — and `--` ends docker's flag parsing before the image, for the reason
// DockerRunner.Run gives.
type DockerServiceRunner struct {
	avail DockerRunner
}

func (d *DockerServiceRunner) Available() bool { return d.avail.Available() }

func labelArgs(labels map[string]string) []string {
	var args []string
	for _, k := range sortedKeys(labels) {
		args = append(args, "--label", k+"="+labels[k])
	}
	return args
}

func (d *DockerServiceRunner) Build(ctx context.Context, spec ServiceBuildSpec) error {
	ctx, cancel := context.WithTimeout(ctx, dockerBuildTimeout)
	defer cancel()
	args := []string{"build", "--tag", spec.Tag}
	args = append(args, labelArgs(spec.Labels)...)
	if spec.NoCache {
		args = append(args, "--no-cache")
	}
	// "-" is the Dockerfile on stdin with NO context: there is nothing for COPY to copy, which
	// is exactly what a hosted Dockerfile-only build has.
	args = append(args, "-")
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdin = strings.NewReader(spec.Dockerfile)
	cmd.Stdout = spec.Out
	cmd.Stderr = spec.Out
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("docker build: %w", err)
	}
	return nil
}

func (d *DockerServiceRunner) Start(ctx context.Context, spec ServiceRunSpec) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerStartTimeout)
	defer cancel()
	args := []string{
		"run", "--detach",
		"--name", spec.Name,
		"--memory", fmt.Sprintf("%dm", spec.MemoryMB),
		"--cpus", fmt.Sprintf("%d", spec.CPUs),
		// Loopback only, and a port the daemon picks: the forwarder is the service's address.
		"--publish", fmt.Sprintf("127.0.0.1::%d", spec.Port),
		// So the service can reach this emulator (its blob URL, the /v1 API) the way a job is
		// told to. Docker Desktop resolves the name already; on Linux this is what makes it.
		"--add-host", dockerHostAlias + ":host-gateway",
	}
	args = append(args, labelArgs(spec.Labels)...)
	for _, k := range sortedKeys(spec.Env) {
		args = append(args, "--env", k+"="+spec.Env[k])
	}
	args = append(args, "--", spec.Image)
	args = append(args, spec.Cmd...)

	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// `docker run` can fail, or be interrupted, after the container was created. Whatever
		// exists under this name goes, and a failure to remove it is part of the error: a
		// container left running is the one thing this must not do quietly.
		cause := dockerError("docker run", err, stderr.String())
		if ctx.Err() != nil {
			cause = ctx.Err()
		}
		if rmErr := d.removeDetached(spec.Name); rmErr != nil {
			return 0, errors.Join(cause, rmErr)
		}
		return 0, cause
	}
	port, err := d.hostPort(ctx, spec.Name, spec.Port)
	if err != nil {
		// A container that exits at once has no published port to read. That is the image's
		// failure, not Docker's: it is left for the caller to find stopped, with its output.
		if running, rerr := d.Running(ctx, spec.Name); rerr == nil && !running {
			return 0, nil
		}
		if rmErr := d.removeDetached(spec.Name); rmErr != nil {
			return 0, errors.Join(err, rmErr)
		}
		return 0, err
	}
	return port, nil
}

// hostPort reads back the loopback port the daemon published the service's port on.
func (d *DockerServiceRunner) hostPort(ctx context.Context, name string, port int) (int, error) {
	pctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(pctx, "docker", "port", name, strconv.Itoa(port)+"/tcp")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return 0, dockerError("docker port", err, stderr.String())
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		i := strings.LastIndex(line, ":")
		if i == -1 || !strings.HasPrefix(line, "127.0.0.1:") {
			continue
		}
		if n, err := strconv.Atoi(line[i+1:]); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, fmt.Errorf("docker did not publish port %d of %s on 127.0.0.1 (got %q)", port, name, strings.TrimSpace(string(out)))
}

func (d *DockerServiceRunner) Running(ctx context.Context, name string) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.State.Running}}", name)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if noSuchContainer(stderr.String()) {
			return false, nil
		}
		return false, dockerError("docker inspect", err, stderr.String())
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (d *DockerServiceRunner) Logs(ctx context.Context, name string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", "logs", "--follow", name)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

func (d *DockerServiceRunner) Remove(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*dockerTimeout)
	defer cancel()
	var stderr bytes.Buffer
	// --force stops it first; --volumes takes the anonymous volumes an image declared with it,
	// since nothing written inside a service's container is meant to survive it.
	cmd := exec.CommandContext(ctx, "docker", "rm", "--force", "--volumes", name)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if noSuchContainer(stderr.String()) {
			return nil
		}
		return dockerError("docker rm", err, stderr.String())
	}
	return nil
}

// removeDetached removes a container on a context of its own: it is called when the caller's
// context is the thing that just ended.
func (d *DockerServiceRunner) removeDetached(name string) error {
	return d.Remove(context.Background(), name)
}

func (d *DockerServiceRunner) RemoveScope(ctx context.Context, scope string) error {
	lctx, cancel := context.WithTimeout(ctx, dockerTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(lctx, "docker", "ps", "--all", "--quiet", "--filter", "label="+labelScope+"="+scope)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return dockerError("docker ps", err, stderr.String())
	}
	var errs []error
	for _, id := range strings.Fields(string(out)) {
		if err := d.Remove(ctx, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func noSuchContainer(stderr string) bool {
	s := strings.ToLower(stderr)
	return strings.Contains(s, "no such container") || strings.Contains(s, "no such object")
}

// dockerError is a docker command's failure with what it printed, which is where the reason is:
// "exit status 125" alone says nothing about a pull that was denied.
func dockerError(what string, err error, stderr string) error {
	msg := strings.TrimSpace(stderr)
	if msg == "" {
		return fmt.Errorf("%s: %w", what, err)
	}
	// The last line is the daemon's own sentence; the ones before it are pull progress.
	if i := strings.LastIndex(msg, "\n"); i != -1 {
		msg = strings.TrimSpace(msg[i+1:])
	}
	return fmt.Errorf("%s: %s", what, msg)
}
