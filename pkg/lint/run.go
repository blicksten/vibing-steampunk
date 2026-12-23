package lint

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"time"
)

// cappedBuffer keeps up to max bytes. More than that sets overflow and calls
// stop, which ends the child.
type cappedBuffer struct {
	buf      bytes.Buffer
	max      int
	overflow bool
	stop     func()
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	if c.overflow || c.buf.Len()+len(p) > c.max {
		c.overflow = true
		c.stop()
		return len(p), nil
	}
	return c.buf.Write(p)
}

// run starts the program without a shell in dir and returns its output.
func (r runner) run(ctx context.Context, program, dir string, args ...string) (string, string, error) {
	ctx, cancelTimeout := context.WithTimeout(ctx, r.timeout)
	defer cancelTimeout()
	runCtx, stop := context.WithCancel(ctx)
	defer stop()

	stdout := &cappedBuffer{max: r.maxStdout, stop: stop}
	stderr := &cappedBuffer{max: maxStderr, stop: stop}
	cmd := exec.CommandContext(runCtx, program, args...)
	cmd.Dir = dir
	cmd.Env = childEnv(dir)
	cmd.Stdout = stdout
	cmd.Stderr = stderr
	cmd.WaitDelay = time.Second
	hideWindow(cmd)
	err := cmd.Run()

	switch {
	case stdout.overflow || stderr.overflow:
		return "", "", fmt.Errorf("lint: zabaplint-go wrote more than the output limit")
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", "", fmt.Errorf("lint: zabaplint-go did not finish in time: %w", ctx.Err())
	case ctx.Err() != nil:
		return "", "", fmt.Errorf("lint: %w", ctx.Err())
	case err != nil:
		return "", "", fmt.Errorf("lint: zabaplint-go failed: %w: %s", err, excerpt(stderr.buf.String()+stdout.buf.String()))
	}
	return stdout.buf.String(), stderr.buf.String(), nil
}

// childEnv is all the program gets: a temporary directory and, on Windows, the
// system root. Credentials and settings of the caller are not passed on.
func childEnv(dir string) []string {
	env := []string{"TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir}
	if runtime.GOOS == "windows" {
		env = append(env, "SystemRoot="+os.Getenv("SystemRoot"))
	}
	return env
}
