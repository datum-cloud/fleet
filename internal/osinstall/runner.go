package osinstall

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
)

// maxCommandOutput bounds what one command may print. The installer reads
// lsblk, blkid and efibootmgr output, all far smaller.
const maxCommandOutput = 1 << 20

// Runner runs an executable with distinct arguments, never a shell command,
// and returns its standard output.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) ([]byte, error)
}

// ExitError is a command that ran and exited non-zero.
type ExitError struct {
	Name   string
	Code   int
	Stderr string
}

func (e *ExitError) Error() string {
	return fmt.Sprintf("%s exited %d: %s", e.Name, e.Code, e.Stderr)
}

// CommandRunner runs commands on the host with bounded output.
type CommandRunner struct{}

type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxCommandOutput {
		return 0, errors.New("command output exceeds bound")
	}
	return b.Buffer.Write(p)
}

// Run runs name with args and no standard input.
func (CommandRunner) Run(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	var out, diagnostics limitedBuffer
	cmd.Stdout = &out
	cmd.Stderr = &diagnostics
	if err := cmd.Run(); err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			stderr := diagnostics.String()
			if len(stderr) > 512 {
				stderr = stderr[:512]
			}
			return out.Bytes(), &ExitError{Name: name, Code: exit.ExitCode(), Stderr: stderr}
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out.Bytes(), nil
}
