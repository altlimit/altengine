// A ServiceRunner with no Docker behind it, for tests — this package's, and the ones that drive
// services from outside it (the function binding, the MCP tools).
//
// It starts nothing. Start reports the port of a server the test is already running, so the
// readiness check and the forwarder work against a real socket on a machine with no daemon:
// everything about a service except the container itself is the real code.

package container

import (
	"context"
	"fmt"
	"io"
	"sync"
)

// FakeServiceRunner records what was asked of it and pretends each container exists.
type FakeServiceRunner struct {
	mu sync.Mutex

	// Unavailable makes Available report false, as a machine without Docker does.
	Unavailable bool
	// Port is the host port every started "container" answers on.
	Port int
	// BuildErr, StartErr and RemoveErr fail the matching call.
	BuildErr  error
	StartErr  error
	RemoveErr error
	// Exited makes every container report that it is not running.
	Exited bool
	// BuildOutput is what a build prints; Output what a container does.
	BuildOutput []string
	Output      []string

	builds  []ServiceBuildSpec
	starts  []ServiceRunSpec
	removed []string
	live    map[string]map[string]string // name -> labels
}

func (f *FakeServiceRunner) Available() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return !f.Unavailable
}

func (f *FakeServiceRunner) Build(_ context.Context, spec ServiceBuildSpec) error {
	f.mu.Lock()
	f.builds = append(f.builds, spec)
	out, err := f.BuildOutput, f.BuildErr
	f.mu.Unlock()
	for _, line := range out {
		fmt.Fprintln(spec.Out, line)
	}
	return err
}

func (f *FakeServiceRunner) Start(_ context.Context, spec ServiceRunSpec) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.StartErr != nil {
		return 0, f.StartErr
	}
	f.starts = append(f.starts, spec)
	if f.live == nil {
		f.live = map[string]map[string]string{}
	}
	f.live[spec.Name] = spec.Labels
	return f.Port, nil
}

func (f *FakeServiceRunner) Running(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.live[name]
	return ok && !f.Exited, nil
}

func (f *FakeServiceRunner) Logs(_ context.Context, _ string, stdout, _ io.Writer) error {
	f.mu.Lock()
	out := f.Output
	f.mu.Unlock()
	for _, line := range out {
		fmt.Fprintln(stdout, line)
	}
	return nil
}

func (f *FakeServiceRunner) Remove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.RemoveErr != nil {
		return f.RemoveErr
	}
	if _, ok := f.live[name]; ok {
		delete(f.live, name)
		f.removed = append(f.removed, name)
	}
	return nil
}

func (f *FakeServiceRunner) RemoveScope(_ context.Context, scope string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for name, labels := range f.live {
		if labels[labelScope] == scope {
			delete(f.live, name)
			f.removed = append(f.removed, name)
		}
	}
	return nil
}

// Builds is every build asked for, in order.
func (f *FakeServiceRunner) Builds() []ServiceBuildSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ServiceBuildSpec(nil), f.builds...)
}

// Starts is every container started, in order.
func (f *FakeServiceRunner) Starts() []ServiceRunSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ServiceRunSpec(nil), f.starts...)
}

// Live is how many containers exist right now.
func (f *FakeServiceRunner) Live() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.live)
}

// Removed is how many containers have been removed.
func (f *FakeServiceRunner) Removed() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.removed)
}

// Set changes the fake's behaviour under its lock, for a test that changes it mid-run.
func (f *FakeServiceRunner) Set(fn func(f *FakeServiceRunner)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}
