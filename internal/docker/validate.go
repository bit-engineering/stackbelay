package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bit-engineering/stackbelay/internal/strutil"
)

// ErrInvalidCompose marks a compose file that "docker compose config"
// rejects; the error message is compose's own explanation.
var ErrInvalidCompose = errors.New("invalid compose file")

// ValidateCompose checks the stack's compose configuration in dir without
// changing the stack. content, if non-nil, is checked as the main compose
// file: it is written to a temporary file outside the stack directory and
// passed as --file; if nil, the stack's own main compose file (dir/name)
// is checked. env, if non-nil, is written to a temporary file and passed
// as --env-file, so variable interpolation uses it instead of the stack's
// .env; if nil, the stack's own .env applies. Relative paths resolve
// against dir (--project-directory) either way, as for the real files.
// name is the compose file's base name, used in error messages instead of
// the temporary path. A rejected configuration returns an error wrapping
// ErrInvalidCompose.
func (c *CLI) ValidateCompose(ctx context.Context, dir, name string, content, env []byte) error {
	file := filepath.Join(dir, name)
	var tmpName string
	if content != nil {
		tmp, err := os.CreateTemp("", "stackbelay-compose-*"+filepath.Ext(name))
		if err != nil {
			return fmt.Errorf("validating compose file: %w", err)
		}
		defer os.Remove(tmp.Name())
		if _, err := tmp.Write(content); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("validating compose file: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("validating compose file: %w", err)
		}
		tmpName = tmp.Name()
		file = tmpName
	}

	args := []string{"compose", "--project-directory", dir}
	var envName string
	if env != nil {
		tmp, err := os.CreateTemp("", "stackbelay-env-*")
		if err != nil {
			return fmt.Errorf("validating compose file: %w", err)
		}
		defer os.Remove(tmp.Name())
		if _, err := tmp.Write(env); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("validating compose file: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("validating compose file: %w", err)
		}
		envName = tmp.Name()
		args = append(args, "--env-file", envName)
	}
	args = append(args, "--file", file, "config", "--quiet")

	cmd := exec.CommandContext(ctx, c.binary(), args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	var exitErr *exec.ExitError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &exitErr) && ctx.Err() == nil:
		// Show the file names of the stack instead of the temporary
		// paths in compose's own explanation.
		msg := strings.TrimSpace(stderr.String())
		for _, r := range []struct{ from, to string }{
			{tmpName, name},
			{envName, ".env"},
			{filepath.Join(dir, name), name},
		} {
			if r.from != "" {
				msg = strings.ReplaceAll(msg, r.from, r.to)
			}
		}
		if msg == "" {
			msg = exitErr.Error()
		}
		return fmt.Errorf("%w: %s", ErrInvalidCompose, strutil.Tail(msg))
	default:
		return fmt.Errorf("validating compose file: %w", err)
	}
}
